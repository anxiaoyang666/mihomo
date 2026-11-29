package panel

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	IkuaiPollInterval  = 10
	ikuaiSlowInterval  = 300
	ikuaiTimeout       = 5 * time.Second
	ikuaiPageLimit     = 100
	ikuaiMaxPages      = 10
	ikuaiAppsCacheSecs = 30
	ikuaiAppsTop       = 8
	ikuaiTokenMaxLen   = 1024
	ikuaiTodayMaxStep  = 2 * 1024 * 1024 * 1024
	IkuaiOnlinePath    = "/api/v4.0/monitoring/clients-online"
	IkuaiOfflinePath   = "/api/v4.0/monitoring/clients-offline"
	IkuaiStaticPath    = "/api/v4.0/network/dhcp/static"
	IkuaiAppsPath      = "/api/v4.0/monitoring/clients/app-protocols/load"
)

type appsCacheEntry struct {
	at   int64
	apps []M
}

type ikuaiState struct {
	Online, Offline, Static  []map[string]any
	FetchedAt, SlowFetchedAt int64
	PolledAt, SlowPolledAt   int64
	Error, SlowError         string
	ErrorAt                  int64
	AppsCache                map[string]appsCacheEntry
}

type ikuaiTodayState struct {
	Date        string
	Last, Today map[string]int64
}

type ikuaiConf struct{ URL, Token string }

func (pn *Panel) ikuaiSettings() ikuaiConf {
	env := pn.ReadEnv()
	return ikuaiConf{strings.TrimSpace(env["IKUAI_URL"]), strings.TrimSpace(env["IKUAI_TOKEN"])}
}

func ikuaiConfigured(s ikuaiConf) bool { return s.URL != "" && s.Token != "" }

var ikuaiHostRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// ValidateIkuaiURL returns (ok, normalised URL or error).
func ValidateIkuaiURL(raw string) (bool, string) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false, "请填写爱快地址"
	}
	if runeLen(u) > 300 || strings.IndexFunc(u, unicode.IsSpace) >= 0 {
		return false, "爱快地址不能包含空格"
	}
	parts, err := url.Parse(u)
	if err != nil {
		return false, "爱快地址格式不正确"
	}
	port := 0
	if p := parts.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 65535 {
			return false, "爱快地址格式不正确"
		}
		port = n
	}
	if parts.Scheme != "http" && parts.Scheme != "https" {
		return false, "爱快地址必须以 http:// 或 https:// 开头"
	}
	if parts.User != nil || parts.RawQuery != "" || parts.ForceQuery || parts.Fragment != "" || (parts.Path != "" && parts.Path != "/") {
		return false, "爱快地址只填协议、主机和端口，例如 https://10.10.10.253"
	}
	host := strings.ToLower(parts.Hostname())
	if host == "" {
		return false, "爱快地址缺少主机"
	}
	addr, isIP := parseIP(host)
	if isIP {
		if !(ipIsPrivate(addr) || ipIsLoopback(addr) || ipIsLinkLocal(addr)) {
			return false, "爱快地址必须是内网 IP"
		}
	} else if !ikuaiHostRE.MatchString(host) {
		return false, "爱快主机名不合法"
	}
	netloc := host
	if isIP && addr.Is6() {
		netloc = "[" + host + "]"
	}
	if port != 0 {
		netloc += ":" + strconv.Itoa(port)
	}
	return true, parts.Scheme + "://" + netloc
}

func validateIkuaiToken(token string) bool {
	if !isSafeText(token, ikuaiTokenMaxLen) || strings.IndexFunc(token, unicode.IsSpace) >= 0 {
		return false
	}
	for _, r := range token {
		if r <= 32 || r >= 127 {
			return false
		}
	}
	return true
}

func ikuaiUnwrap(envelope any) (bool, any) {
	env, ok := envelope.(map[string]any)
	if !ok {
		return false, "爱快返回的不是 JSON 对象"
	}
	code, okCode := pyInt(env["code"])
	if !okCode || (code != 0 && code != 20000) {
		msg := strings.TrimSpace(strOr(env["message"]))
		if msg == "" {
			msg = "错误码 " + pyRepr(env["code"])
		}
		return false, "爱快返回错误：" + msg
	}
	payload, has := env["data"]
	if !has || payload == nil {
		payload = env["results"]
	}
	return true, payload
}

// pyInt is int(x) for JSON values (int / whole float / numeric string).
func pyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func pyRepr(v any) string {
	if v == nil {
		return "None"
	}
	return str(v)
}

func (pn *Panel) ikuaiHTTPGet(baseURL, token, path string, params [][2]string) (any, error) {
	u := strings.TrimRight(baseURL, "/") + path
	if len(params) > 0 {
		q := url.Values{}
		var parts []string
		for _, p := range params {
			q.Set(p[0], p[1])
			parts = append(parts, url.QueryEscape(p[0])+"="+url.QueryEscape(p[1]))
		}
		u += "?" + strings.Join(parts, "&")
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "mihomo-web-manager")
	client := &http.Client{Timeout: ikuaiTimeout}
	if strings.HasPrefix(u, "https://") {
		// iKuai uses a self-signed cert; only this user-configured address skips verification.
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		detail := ""
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		var data map[string]any
		if json.Unmarshal(body, &data) == nil {
			detail = strOr(data["message"])
		}
		msg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if detail != "" {
			msg += "：" + detail
		}
		return nil, errors.New(msg)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, errors.New("爱快返回的不是 JSON")
	}
	return v, nil
}

func (pn *Panel) ikuaiCall(baseURL, token, path string, params [][2]string) (bool, any) {
	env, err := pn.IkuaiGet(baseURL, token, path, params)
	if err != nil {
		return false, "请求爱快失败：" + err.Error()
	}
	return ikuaiUnwrap(env)
}

func (pn *Panel) ikuaiFetchPages(baseURL, token, path, listKey, totalKey string) (bool, any) {
	items := []map[string]any{}
	for page := 1; page <= ikuaiMaxPages; page++ {
		ok, payload := pn.ikuaiCall(baseURL, token, path, [][2]string{{"limit", strconv.Itoa(ikuaiPageLimit)}, {"page", strconv.Itoa(page)}})
		if !ok {
			return false, payload
		}
		pm, isMap := payload.(map[string]any)
		if !isMap {
			return false, "爱快返回的数据格式不对"
		}
		var batch []map[string]any
		for _, it := range asList(pm[listKey]) {
			if m, ok := it.(map[string]any); ok {
				batch = append(batch, m)
			}
		}
		items = append(items, batch...)
		total := firstNumber(pm[totalKey])
		if len(batch) == 0 || len(batch) < ikuaiPageLimit || int64(len(items)) >= total {
			break
		}
	}
	return true, items
}

func (pn *Panel) ikuaiRecordError(fast bool, message any, now int64) {
	pn.ikuaiMu.Lock()
	defer pn.ikuaiMu.Unlock()
	msg := truncRunes(str(message), 300)
	if fast {
		pn.ikuai.Error = msg
	} else {
		pn.ikuai.SlowError = msg
	}
	pn.ikuai.ErrorAt = now
}

func ikuaiClientKey(c map[string]any) string {
	if k := strings.ToLower(strings.TrimSpace(strOr(c["mac"]))); k != "" {
		return k
	}
	return strings.TrimSpace(strOr(c["ip_addr"]))
}

func ikuaiClientTotal(c map[string]any) int64 {
	return maxI(0, firstNumber(c["total_up"])) + maxI(0, firstNumber(c["total_down"]))
}

// updateIkuaiToday: caller holds ikuaiMu.
func (pn *Panel) updateIkuaiToday(clients []map[string]any, now int64) {
	day := TrafficDay(float64(now))
	t := &pn.ikuaiToday
	if t.Date != day {
		t.Date = day
		t.Today = map[string]int64{}
	}
	for _, c := range clients {
		key := ikuaiClientKey(c)
		if key == "" {
			continue
		}
		total := ikuaiClientTotal(c)
		prev, had := t.Last[key]
		if had && total >= prev && total-prev <= ikuaiTodayMaxStep {
			t.Today[key] += total - prev
		}
		t.Last[key] = total
	}
	pn.trafficMu.Lock()
	pn.traffic.Dirty = true
	pn.trafficMu.Unlock()
}

// ikuaiTodayTotal: caller holds ikuaiMu.
func (pn *Panel) ikuaiTodayTotal(c map[string]any, now int64) int64 {
	reported := maxI(0, firstNumber(c["today_total"]))
	if pn.ikuaiToday.Date != TrafficDay(float64(now)) {
		return reported
	}
	return maxI(reported, pn.ikuaiToday.Today[ikuaiClientKey(c)])
}

func toClients(v any) []map[string]any {
	l, _ := v.([]map[string]any)
	return l
}

func (pn *Panel) pollIkuai(now int64, forceSlow bool, settings *ikuaiConf) error {
	if now == 0 {
		now = pn.nowInt()
	}
	s := pn.ikuaiSettings()
	if settings != nil {
		s = *settings
	}
	if !ikuaiConfigured(s) {
		return nil
	}
	pn.ikuaiMu.Lock()
	dueFast := now-pn.ikuai.PolledAt >= IkuaiPollInterval
	dueSlow := forceSlow || pn.ikuai.SlowPolledAt == 0 || now-pn.ikuai.SlowPolledAt >= ikuaiSlowInterval
	if dueFast {
		pn.ikuai.PolledAt = now
	}
	if dueSlow {
		pn.ikuai.SlowPolledAt = now
	}
	pn.ikuaiMu.Unlock()
	if dueFast {
		ok, result := pn.ikuaiFetchPages(s.URL, s.Token, IkuaiOnlinePath, "data", "total")
		if ok {
			pn.ikuaiMu.Lock()
			pn.ikuai.Online = toClients(result)
			pn.ikuai.FetchedAt = now
			pn.ikuai.Error = ""
			pn.updateIkuaiToday(pn.ikuai.Online, now)
			pn.ikuaiMu.Unlock()
		} else {
			pn.ikuaiRecordError(true, result, now)
		}
	}
	if dueSlow {
		okS, statics := pn.ikuaiFetchPages(s.URL, s.Token, IkuaiStaticPath, "static_data", "static_total")
		okO, offline := pn.ikuaiFetchPages(s.URL, s.Token, IkuaiOfflinePath, "offline_data", "offline_total")
		pn.ikuaiMu.Lock()
		if okS {
			pn.ikuai.Static = toClients(statics)
		}
		if okO {
			pn.ikuai.Offline = toClients(offline)
		}
		if okS && okO {
			pn.ikuai.SlowFetchedAt = now
			pn.ikuai.SlowError = ""
		}
		pn.ikuaiMu.Unlock()
		if !(okS && okO) {
			msg := statics
			if okS {
				msg = offline
			}
			pn.ikuaiRecordError(false, msg, now)
		}
	}
	return nil
}

func (pn *Panel) resetIkuaiState() {
	pn.ikuaiMu.Lock()
	pn.ikuai = ikuaiState{AppsCache: map[string]appsCacheEntry{}}
	pn.ikuaiMu.Unlock()
}

func (pn *Panel) ikuaiStatus(s ikuaiConf) M {
	pn.ikuaiMu.Lock()
	fetched, fastErr, errAt := pn.ikuai.FetchedAt, pn.ikuai.Error, pn.ikuai.ErrorAt
	errMsg := pn.ikuai.Error
	if errMsg == "" {
		errMsg = pn.ikuai.SlowError
	}
	pn.ikuaiMu.Unlock()
	configured := ikuaiConfigured(s)
	if !configured {
		errMsg, errAt, fetched = "", 0, 0
	}
	return M{"configured": configured, "ok": configured && fetched != 0 && fastErr == "", "error": errMsg, "error_at": errAt, "fetched_at": fetched}
}

func (pn *Panel) ikuaiSettingsPayload() M {
	s := pn.ikuaiSettings()
	st := pn.ikuaiStatus(s)
	return M{"url": s.URL, "token_set": s.Token != "", "configured": st["configured"], "last_ok_at": st["fetched_at"], "last_error": st["error"], "last_error_at": st["error_at"]}
}

func (pn *Panel) saveIkuaiSettings(data M) (bool, string) {
	current := pn.ikuaiSettings()
	u := strings.TrimSpace(strOr(data["url"]))
	if u != "" {
		ok, res := ValidateIkuaiURL(u)
		if !ok {
			return false, res
		}
		u = res
	}
	token := ""
	if s, ok := data["token"].(string); ok {
		token = strings.TrimSpace(s)
	}
	clear := data["clear_token"] == true || isTrue(data["clear_token"])
	switch {
	case clear:
		token = ""
	case token == "":
		token = current.Token
	case !validateIkuaiToken(token):
		return false, "Token 不合法（不能包含空格或特殊字符）"
	}
	if err := pn.WriteEnv(map[string]string{"IKUAI_URL": u, "IKUAI_TOKEN": token}, "IKUAI_URL", "IKUAI_TOKEN"); err != nil {
		return false, "保存失败：" + err.Error()
	}
	if u != current.URL || token != current.Token {
		pn.resetIkuaiState()
	}
	if u == "" {
		return true, "已停用爱快数据源"
	}
	if clear {
		return true, "Token 已清除，设备列表改回使用 mihomo 连接数据"
	}
	if token == "" {
		return true, "爱快设置已保存，但还没有填写 Token"
	}
	return true, "爱快设置已保存"
}

func (pn *Panel) testIkuaiConnection(data M) (bool, string) {
	saved := pn.ikuaiSettings()
	u := strings.TrimSpace(strOr(data["url"]))
	if u == "" {
		u = saved.URL
	}
	token := ""
	if s, ok := data["token"].(string); ok {
		token = strings.TrimSpace(s)
	}
	if token == "" {
		token = saved.Token
	}
	ok, res := ValidateIkuaiURL(u)
	if !ok {
		return false, res
	}
	if token == "" {
		return false, "请填写 API Token"
	}
	if !validateIkuaiToken(token) {
		return false, "Token 不合法（不能包含空格或特殊字符）"
	}
	ok, payload := pn.ikuaiCall(res, token, IkuaiOnlinePath, [][2]string{{"limit", strconv.Itoa(ikuaiPageLimit)}, {"page", "1"}})
	if !ok {
		return false, str(payload)
	}
	pm, isMap := payload.(map[string]any)
	if !isMap {
		return false, "爱快返回的数据格式不对"
	}
	rows := asList(pm["data"])
	total := firstNumber(pm["total"])
	if total == 0 {
		total = int64(len(rows))
	}
	return true, fmt.Sprintf("连接正常，在线终端 %d 台", total)
}

func isFakeIP(ip string) bool {
	a, ok := parseIP(ip)
	return ok && fakeIPNetwork.Contains(a)
}

func ikuaiText(v any) string {
	text := strings.TrimSpace(strOr(v))
	if strings.Contains(text, "%") {
		text = strings.TrimSpace(pyUnquote(text))
	}
	switch strings.ToLower(text) {
	case "unknown", "--", "null", "none":
		return ""
	}
	return truncRunes(text, 120)
}

// pyUnquote is urllib.parse.unquote: invalid % sequences are left as-is.
func pyUnquote(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if h, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b = append(b, byte(h))
				i += 2
				continue
			}
		}
		b = append(b, s[i])
	}
	return strings.ToValidUTF8(string(b), "�")
}

var rateNumRE = regexp.MustCompile(`^\d+(?:\.\d+)?$`)

func ikuaiRate(c map[string]any, numberKey, textKey string) int64 {
	if f, ok := c[numberKey].(float64); ok {
		return maxI(0, int64(f))
	}
	for _, raw := range []any{c[numberKey], c[textKey]} {
		text := strings.TrimSpace(strOr(raw))
		if rateNumRE.MatchString(text) {
			f, _ := strconv.ParseFloat(text, 64)
			return int64(f)
		}
	}
	return 0
}

func ikuaiStaticIndex(statics []map[string]any) (map[string]map[string]any, map[string]map[string]any) {
	byMAC, byIP := map[string]map[string]any{}, map[string]map[string]any{}
	for _, it := range statics {
		mac := strings.ToLower(strOr(it["mac"]))
		ip := strOr(it["ip_addr"])
		if _, ok := byMAC[mac]; mac != "" && !ok {
			byMAC[mac] = it
		}
		if _, ok := byIP[ip]; ip != "" && !ok {
			byIP[ip] = it
		}
	}
	return byMAC, byIP
}

func ikuaiDeviceName(ip string, client, static map[string]any, notes map[string]string) (string, string) {
	if n := notes[ip]; n != "" {
		return n, "note"
	}
	if c := ikuaiText(client["comment"]); c != "" {
		return c, "comment"
	}
	if tag := ikuaiText(static["tagname"]); tag != "" && !isAllDigits(tag) {
		return tag, "dhcp_tag"
	}
	term := ikuaiText(client["termname"])
	if term == "" {
		term = ikuaiText(static["termname"])
	}
	if term != "" {
		return term, "termname"
	}
	host := ikuaiText(client["hostname"])
	if host == "" {
		host = ikuaiText(static["hostname"])
	}
	if host != "" {
		return host, "hostname"
	}
	return "", ""
}

func proxyDetail(d *device, notes map[string]string, now int64) M {
	p := devicePayload(d.IP, d, notes, now, nil, "")
	return M{
		"upload": p["upload_total"], "download": p["download_total"], "rate_up": p["rate_up"], "rate_down": p["rate_down"],
		"active_connections": p["active_connections"], "top_domains": p["top_domains"], "chains": p["chains"],
	}
}

func ikuaiDeviceRows(online, offline, statics []map[string]any, notes map[string]string, mihomo map[string]*device,
	localIPs, routerIPs map[string]bool, now int64, todayByIdx []int64) []M {
	byMAC, byIP := ikuaiStaticIndex(statics)
	rows := []M{}
	seenMAC, seenIP := map[string]bool{}, map[string]bool{}
	idx := -1
	for _, group := range []struct {
		online  bool
		clients []map[string]any
	}{{true, online}, {false, offline}} {
		for _, client := range group.clients {
			idx++
			ip := strings.TrimSpace(strOr(client["ip_addr"]))
			mac := strings.ToLower(strings.TrimSpace(strOr(client["mac"])))
			if ip == "" || isFakeIP(ip) {
				continue
			}
			a, ok := parseIP(ip)
			if !ok || ipIsLoopback(a) {
				continue
			}
			if (mac != "" && seenMAC[mac]) || seenIP[ip] {
				continue
			}
			if mac != "" {
				seenMAC[mac] = true
			}
			seenIP[ip] = true
			static := byMAC[mac]
			if static == nil {
				static = byIP[ip]
			}
			if static == nil {
				static = map[string]any{}
			}
			name, source := ikuaiDeviceName(ip, client, static, notes)
			role := ""
			if localIPs[ip] {
				role = "proxy_gateway"
			} else if routerIPs[ip] {
				role = "router"
			}
			ssid := ikuaiText(client["ssid"])
			signal := firstNumber(client["signal"])
			var rateUp, rateDown, conns int64
			if group.online {
				rateUp = ikuaiRate(client, "upload", "uprate")
				rateDown = ikuaiRate(client, "download", "downrate")
				conns = maxI(0, firstNumber(client["connect_num"]))
			}
			totalUp := maxI(0, firstNumber(client["total_up"]))
			totalDown := maxI(0, firstNumber(client["total_down"]))
			since := ""
			var offlineAt, lastSeen int64
			if group.online {
				since = truncRunes(strOr(client["uptime"]), 32)
				lastSeen = now
			} else {
				offlineAt = firstNumber(client["logout_time"])
				lastSeen = offlineAt
			}
			typ := ikuaiText(client["device_type"])
			if typ == "" {
				typ = ikuaiText(client["client_type"])
			}
			row := M{
				"ip": ip, "mac": mac, "name": name, "name_source": source, "note": notes[ip],
				"vendor": ikuaiText(client["client_vendor"]), "model": ikuaiText(client["client_model"]), "type": typ,
				"online": group.online, "rate_up": rateUp, "rate_down": rateDown, "total_up": totalUp, "total_down": totalDown,
				"today_total": todayByIdx[idx], "connections": conns, "since": since, "offline_at": offlineAt,
				"interface": truncRunes(strOr(client["interface"]), 32), "source": "ikuai", "role": role, "kind": "lan",
				"seen_via": "ikuai", "is_gateway": false, "is_upstream_router": false,
				"upload_total": totalUp, "download_total": totalDown, "active_connections": conns, "last_seen": lastSeen,
			}
			if ssid != "" || signal != 0 {
				row["wireless"] = M{"ssid": ssid, "signal": signal}
			}
			if d := mihomo[ip]; d != nil && deviceKind(d) == "lan" && !routerIPs[ip] {
				row["proxy"] = proxyDetail(d, notes, now)
			}
			rows = append(rows, row)
		}
	}
	return rows
}

func ikuaiRouterIPs(upstream string, s ikuaiConf) map[string]bool {
	ips := map[string]bool{}
	if upstream != "" {
		ips[upstream] = true
	}
	if u, err := url.Parse(s.URL); err == nil {
		if host := strings.ToLower(u.Hostname()); host != "" {
			if _, ok := parseIP(host); ok {
				ips[host] = true
			}
		}
	}
	return ips
}

func (pn *Panel) ikuaiDevicesSnapshot(now int64, s ikuaiConf) M {
	pn.ikuaiMu.Lock()
	if pn.ikuai.FetchedAt == 0 {
		pn.ikuaiMu.Unlock()
		return nil
	}
	online := append([]map[string]any(nil), pn.ikuai.Online...)
	offline := append([]map[string]any(nil), pn.ikuai.Offline...)
	statics := append([]map[string]any(nil), pn.ikuai.Static...)
	todayByIdx := make([]int64, 0, len(online)+len(offline))
	for _, c := range append(append([]map[string]any{}, online...), offline...) {
		todayByIdx = append(todayByIdx, pn.ikuaiTodayTotal(c, now))
	}
	pn.ikuaiMu.Unlock()
	controller := pn.controllerSettings()
	pn.devMu.Lock()
	st := &pn.dev
	notes := map[string]string{}
	for k, v := range st.notes {
		notes[k] = v
	}
	upstream := st.upstream
	local := map[string]bool{}
	for k, v := range st.localIPs {
		local[k] = v
	}
	routerIPs := ikuaiRouterIPs(upstream, s)
	rows := ikuaiDeviceRows(online, offline, statics, notes, st.devices, local, routerIPs, now, todayByIdx)
	matched := map[string]bool{}
	for _, r := range rows {
		matched[r["ip"].(string)] = true
	}
	extra := []M{}
	for _, key := range sortedDeviceKeys(st.devices) {
		d := st.devices[key]
		kind := deviceKind(d)
		if kind == "remote" || kind == "gateway" {
			extra = append(extra, devicePayload(key, d, notes, now, nil, upstream))
		} else if !matched[key] && key != upstream && now-d.LastSeen <= DeviceOnlineSeconds {
			extra = append(extra, devicePayload(key, d, notes, now, nil, upstream))
		}
	}
	for _, it := range extra {
		it["source"] = "mihomo"
	}
	var via any
	if d := st.devices[upstream]; upstream != "" && d != nil {
		det := proxyDetail(d, notes, now)
		via = M{
			"ip": upstream, "upload_total": det["upload"], "download_total": det["download"], "rate_up": det["rate_up"],
			"rate_down": det["rate_down"], "active_connections": det["active_connections"], "top_domains": det["top_domains"], "chains": det["chains"],
		}
	}
	sampledAt, errMsg, errAt := st.sampledAt, st.controllerError, st.controllerErrorAt
	running := pn.samplerStarted
	pn.devMu.Unlock()
	rate := func(m M) int64 { return m["rate_up"].(int64) + m["rate_down"].(int64) }
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a["online"] != b["online"] {
			return a["online"] == true
		}
		if rate(a) != rate(b) {
			return rate(a) > rate(b)
		}
		return a["today_total"].(int64) > b["today_total"].(int64)
	})
	var activeExtra []M
	for _, it := range extra {
		if pseudoDeviceActive(it) {
			activeExtra = append(activeExtra, it)
		}
	}
	sort.SliceStable(activeExtra, func(i, j int) bool {
		a, b := activeExtra[i], activeExtra[j]
		if a["online"] != b["online"] {
			return a["online"] == true
		}
		return rate(a) > rate(b)
	})
	onlineCount := 0
	var up, down, today, ru, rd int64
	for _, r := range rows {
		if r["online"] == true {
			onlineCount++
		}
		up += r["total_up"].(int64)
		down += r["total_down"].(int64)
		today += r["today_total"].(int64)
		ru += r["rate_up"].(int64)
		rd += r["rate_down"].(int64)
	}
	return M{
		"devices":          append(rows, activeExtra...),
		"data_source":      "ikuai",
		"ikuai":            pn.ikuaiStatus(s),
		"ikuai_url":        s.URL,
		"proxy_via_router": via,
		"controller":       M{"reachable": sampledAt != 0 && errMsg == "", "error": errMsg, "error_at": errAt, "base_url": controller.BaseURL},
		"sampled_at":       sampledAt,
		"sample_interval":  DeviceSampleInterval,
		"ikuai_interval":   IkuaiPollInterval,
		"online_seconds":   DeviceOnlineSeconds,
		"sampler_running":  running,
		"upstream_router":  upstream,
		"totals": M{
			"devices": len(rows), "online": onlineCount, "lan_total": len(rows), "lan_online": onlineCount, "neighbour_only": 0,
			"upload": up, "download": down, "today": today, "rate_up": ru, "rate_down": rd,
		},
	}
}

func (pn *Panel) ikuaiLookupMAC(ip string) string {
	pn.ikuaiMu.Lock()
	defer pn.ikuaiMu.Unlock()
	for _, c := range append(append([]map[string]any{}, pn.ikuai.Online...), pn.ikuai.Offline...) {
		if strings.TrimSpace(strOr(c["ip_addr"])) == ip && pyTruthy(c["mac"]) {
			return strings.ToLower(strings.TrimSpace(str(c["mac"])))
		}
	}
	return ""
}

func (pn *Panel) deviceApps(ip string, now int64) (M, int) {
	ip = NormalizeSourceIP(ip)
	if _, ok := parseIP(ip); !ok {
		return M{"success": false, "message": "IP 地址不合法"}, 400
	}
	s := pn.ikuaiSettings()
	if !ikuaiConfigured(s) {
		return M{"success": false, "message": "还没有配置爱快数据源"}, 400
	}
	pn.ikuaiMu.Lock()
	cached, has := pn.ikuai.AppsCache[ip]
	pn.ikuaiMu.Unlock()
	if has && now-cached.at < ikuaiAppsCacheSecs {
		return M{"success": true, "ip": ip, "apps": cached.apps, "cached": true}, 200
	}
	mac := pn.ikuaiLookupMAC(ip)
	if mac == "" {
		return M{"success": false, "message": "爱快里没有这台设备"}, 404
	}
	ok, payload := pn.ikuaiCall(s.URL, s.Token, IkuaiAppsPath, [][2]string{{"ip", ip}, {"mac", mac}, {"limit", "20"}})
	if !ok {
		return M{"success": false, "message": payload}, 502
	}
	var raw any = payload
	if pm, isMap := payload.(map[string]any); isMap {
		raw = pm["data"]
	}
	var rows []map[string]any
	for _, it := range asList(raw) {
		if m, ok := it.(map[string]any); ok {
			rows = append(rows, m)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return firstNumber(rows[i]["total"]) > firstNumber(rows[j]["total"]) })
	if len(rows) > ikuaiAppsTop {
		rows = rows[:ikuaiAppsTop]
	}
	apps := []M{}
	for _, it := range rows {
		name := strOr(it["appname"])
		if name == "" {
			name = "未知应用"
		}
		apps = append(apps, M{
			"appname": truncRunes(name, 80), "total": maxI(0, firstNumber(it["total"])),
			"total_up": maxI(0, firstNumber(it["total_up"])), "total_down": maxI(0, firstNumber(it["total_down"])),
			"rate_up": maxI(0, firstNumber(it["upload"])), "rate_down": maxI(0, firstNumber(it["download"])),
			"connections": maxI(0, firstNumber(it["conn_cnt"])),
		})
	}
	pn.ikuaiMu.Lock()
	for k, v := range pn.ikuai.AppsCache {
		if now-v.at >= ikuaiAppsCacheSecs {
			delete(pn.ikuai.AppsCache, k)
		}
	}
	pn.ikuai.AppsCache[ip] = appsCacheEntry{now, apps}
	pn.ikuaiMu.Unlock()
	return M{"success": true, "ip": ip, "apps": apps, "cached": false}, 200
}
