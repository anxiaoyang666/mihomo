package panel

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

func latestDelay(proxy any) any {
	p := asMap(proxy)
	hist := asList(p["history"])
	if len(hist) == 0 {
		return nil
	}
	last := asMap(hist[len(hist)-1])
	if d, ok := last["delay"].(float64); ok && d >= 0 {
		if d == float64(int64(d)) {
			return int64(d)
		}
		return d
	}
	return nil
}

func resolveGroupLeaf(items map[string]any, name string, limit int) string {
	seen := map[string]bool{}
	current := name
	for limit > 0 {
		proxy, ok := items[current].(map[string]any)
		if !ok {
			return current
		}
		if _, has := proxy["all"]; !has || !pyTruthy(proxy["now"]) || seen[current] {
			return current
		}
		seen[current] = true
		current = str(proxy["now"])
		limit--
	}
	return current
}

// ProxyGroupSummary turns /proxies into the overview list.
func ProxyGroupSummary(proxies map[string]any) []M {
	items, ok := proxies["proxies"].(map[string]any)
	if !ok {
		return []M{}
	}
	global := asMap(items["GLOBAL"])
	order := map[string]int{}
	for i, n := range asList(global["all"]) {
		order[str(n)] = i
	}
	var names []string
	for n, p := range items {
		pm, ok := p.(map[string]any)
		if n == "GLOBAL" || !ok {
			continue
		}
		if _, has := pm["all"]; has {
			names = append(names, n)
		}
	}
	sort.Strings(names) // Python keeps /proxies key order for ties; JSON objects are unordered here.
	pos := func(n string) int {
		if i, ok := order[n]; ok {
			return i
		}
		return len(order)
	}
	sort.SliceStable(names, func(i, j int) bool { return pos(names[i]) < pos(names[j]) })
	groups := []M{}
	for _, name := range names {
		proxy := items[name].(map[string]any)
		leaf := resolveGroupLeaf(items, name, 10)
		shownLeaf := leaf
		if leaf == name || leaf == strOr(proxy["now"]) {
			shownLeaf = ""
		}
		typ := any("Group")
		if t, ok := proxy["type"]; ok {
			typ = t
		}
		nowVal := any("")
		if v, ok := proxy["now"]; ok {
			nowVal = v
		}
		groups = append(groups, M{
			"name": name, "type": typ, "now": nowVal, "leaf": shownLeaf,
			"count": len(asList(proxy["all"])), "delay": latestDelay(items[leaf]),
		})
	}
	return groups
}

// ---------------------------------------------------------------- log summary

const (
	logSummaryWindow    = 3600
	logSummaryTailBytes = 4 * 1024 * 1024
	logSummaryCacheSecs = 30
	logSummaryRecent    = 5
)

var logLineRE = regexp.MustCompile(`^time="(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})[^"]*Z?" level=([a-zA-Z]+) msg="(.*)"\s*$`)

func parseLogEpoch(stamp string) (int64, bool) {
	t, err := time.Parse("2006-01-02T15:04:05", stamp)
	if err != nil {
		return 0, false
	}
	return t.Unix(), true
}

func (pn *Panel) logLevelSummary(now float64) M {
	st, err := os.Stat(pn.P.LogFile)
	if err != nil {
		return M{"error": 0, "warn": 0, "info": 0, "debug": 0, "window": logSummaryWindow, "recent": []M{}}
	}
	key := [2]int64{st.Size(), st.ModTime().UnixNano()}
	pn.logSummaryMu.Lock()
	if pn.logSummaryValue != nil && pn.logSummaryKey == key && now-pn.logSummaryAt < logSummaryCacheSecs {
		v := pn.logSummaryValue
		pn.logSummaryMu.Unlock()
		return v
	}
	pn.logSummaryMu.Unlock()
	levels := map[string]int{"error": 0, "warn": 0, "info": 0, "debug": 0}
	var recent []M
	since := now - logSummaryWindow
	text := readRecentLogLines(pn.P.LogFile, 100000, logSummaryTailBytes)
	for _, line := range splitLines(text) {
		m := logLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		at, ok := parseLogEpoch(m[1])
		if !ok || float64(at) < since {
			continue
		}
		level := strings.ToLower(m[2])
		if level == "warning" {
			level = "warn"
		}
		if _, ok := levels[level]; !ok {
			continue
		}
		levels[level]++
		if level == "warn" || level == "error" {
			recent = append(recent, M{"at": at, "level": level, "message": truncRunes(strings.ReplaceAll(m[3], `\"`, `"`), 300)})
		}
	}
	if len(recent) > logSummaryRecent {
		recent = recent[len(recent)-logSummaryRecent:]
	}
	rev := make([]M, len(recent))
	for i, r := range recent {
		rev[len(recent)-1-i] = r
	}
	value := M{"error": levels["error"], "warn": levels["warn"], "info": levels["info"], "debug": levels["debug"], "window": logSummaryWindow, "recent": rev}
	pn.logSummaryMu.Lock()
	pn.logSummaryKey, pn.logSummaryAt, pn.logSummaryValue = key, now, value
	pn.logSummaryMu.Unlock()
	return value
}

func subscriptionCount(env map[string]string) int {
	items := []string{env["SUB_URL_RAW"]}
	items = append(items, splitLines(strings.ReplaceAll(env["SUB_URL_AIRPORT"], `\n`, "\n"))...)
	n := 0
	for _, it := range items {
		if strings.TrimSpace(it) != "" {
			n++
		}
	}
	return n
}

func (pn *Panel) lastSubscriptionState() any {
	data, err := os.ReadFile(pn.P.SubscriptionFile)
	if err != nil {
		return nil
	}
	line := strings.ToValidUTF8(string(data), "�")
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i+1]
	}
	line = strings.TrimSuffix(line, "\n")
	parts := strings.SplitN(line, "\t", 3)
	if len(parts) < 2 {
		return nil
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
	if err != nil {
		return nil
	}
	msg := ""
	if len(parts) > 2 {
		msg = parts[2]
	}
	return M{"at": int64(f), "ok": parts[1] == "ok", "message": msg}
}

// ServerTimezoneInfo mirrors app.server_timezone_info.
func ServerTimezoneInfo(t time.Time) M {
	local := t.Local()
	abbr, offset := local.Zone()
	offsetMinutes := offset / 60
	name := ""
	if real, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if i := strings.Index(real, "zoneinfo/"); i >= 0 {
			name = real[i+len("zoneinfo/"):]
		}
	}
	if name == "" {
		name = abbr
	}
	if name == "" {
		name = "UTC"
	}
	sign := "+"
	if offsetMinutes < 0 {
		sign = "-"
	}
	abs := offsetMinutes
	if abs < 0 {
		abs = -abs
	}
	return M{
		"name": name, "abbr": abbr, "offset_minutes": offsetMinutes,
		"offset_text": fmt.Sprintf("UTC%s%02d:%02d", sign, abs/60, abs%60),
		"now":         local.Format("2006-01-02 15:04"),
	}
}

func (pn *Panel) collectOverview() M {
	env := pn.ReadEnv()
	running := pn.isServiceActive("mihomo")
	controller := pn.controllerSettings()
	connOK, conns := pn.MihomoAPIGet("/connections", 2*time.Second)
	verOK, ver := pn.MihomoAPIGet("/version", 2*time.Second)
	proxOK, prox := pn.MihomoAPIGet("/proxies", 2*time.Second)
	connList := asList(conns["connections"])
	groups := []M{}
	if proxOK {
		groups = ProxyGroupSummary(prox)
	}
	localEff, localAuto, _ := pn.effectiveLocalNetworks(env["LOCAL_CIDR"])
	reachable := connOK || verOK || proxOK
	errMsg := ""
	if !reachable {
		errMsg = strOr(conns["error"])
		if _, has := conns["error"]; !has {
			errMsg = "controller unreachable"
		}
	}
	coreVersion := any("")
	if verOK {
		if v, ok := ver["version"]; ok {
			coreVersion = v
		}
	}
	configMode := "airport"
	if v, ok := env["CONFIG_MODE"]; ok {
		configMode = v
	}
	now := pn.Now()
	return M{
		"running":           running,
		"controller":        M{"base_url": controller.BaseURL, "reachable": reachable, "error": errMsg},
		"panel_version":     PanelVersion,
		"site_name":         env["SITE_NAME"],
		"core_version":      coreVersion,
		"connections_count": len(connList),
		"download_total":    firstNumber(conns["downloadTotal"]),
		"upload_total":      firstNumber(conns["uploadTotal"]),
		"memory":            firstNumber(conns["memory"]),
		"proxy_groups":      groups,
		"traffic_series":    pn.trafficSeries(),
		"traffic_daily":     pn.trafficDailySummary(now),
		"traffic_breakdown": pn.trafficBreakdown(12),
		"devices":           pn.devicesSummary(int64(now)),
		"log_levels":        pn.logLevelSummary(now),
		"settings": M{
			"config_mode":              configMode,
			"subscription_count":       subscriptionCount(env),
			"cron_sub_enabled":         env["CRON_SUB_ENABLED"] == "true",
			"cron_sub_sched":           env["CRON_SUB_SCHED"],
			"cron_sub_schedule":        CronToMode(env["CRON_SUB_SCHED"], ""),
			"cron_geo_enabled":         env["CRON_GEO_ENABLED"] == "true",
			"cron_geo_schedule":        CronToMode(env["CRON_GEO_SCHED"], ""),
			"auto_update":              AutoUpdateSettingsFromEnv(env),
			"timezone":                 ServerTimezoneInfo(time.Now()),
			"notify_api":               env["NOTIFY_API"] == "true",
			"local_cidr":               env["LOCAL_CIDR"],
			"local_networks_effective": localEff,
			"local_networks_auto":      localAuto,
			"last_subscription":        pn.lastSubscriptionState(),
		},
		"updated_at": unixNow(),
	}
}

func (pn *Panel) isServiceActive(service string) bool {
	return pn.Run([]string{"systemctl", "is-active", service}, "", 30*time.Second).OK
}

// ---------------------------------------------------------------- notify log

var notifyLogLineRE = regexp.MustCompile(`^\[(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2})\] (Webhook|Telegram) (sent|failed) title=(.*?) (?:exit=(\d+) )?http=(\d+)(.*)$`)
var notifyErrRE = regexp.MustCompile(`error=(.*?)(?: response=|$)`)

func (pn *Panel) recentNotifications(limit int) []M {
	text := ""
	if fileExists(pn.P.NotifyLog) {
		text = readRecentLogLines(pn.P.NotifyLog, 400, 64*1024)
	}
	var items []M
	for _, line := range splitLines(text) {
		m := notifyLogLineRE.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		stamp, channel, state, title, exitCode, httpCode, rest := m[1], m[2], m[3], m[4], m[5], m[6], m[7]
		errMsg := ""
		if state == "failed" {
			if d := notifyErrRE.FindStringSubmatch(rest); d != nil {
				errMsg = strings.TrimSpace(d[1])
			}
			if errMsg == "" {
				code := exitCode
				if code == "" {
					code = "?"
				}
				errMsg = fmt.Sprintf("exit=%s http=%s", code, httpCode)
			}
		}
		items = append(items, M{"at": stamp, "channel": channel, "ok": state == "sent", "title": truncRunes(title, 200), "http": httpCode, "error": truncRunes(errMsg, 200)})
	}
	if len(items) > limit {
		items = items[len(items)-limit:]
	}
	out := make([]M, len(items))
	for i, it := range items {
		out[len(items)-1-i] = it
	}
	return out
}

// ---------------------------------------------------------------- log view

const (
	logViewLines       = 300
	logSearchTailBytes = 4 * 1024 * 1024
)

func (pn *Panel) logSources() map[string]string {
	dir := filepath.Dir(pn.P.LogFile)
	return map[string]string{
		"core":         pn.P.LogFile,
		"subscription": filepath.Join(dir, "mihomo-subscription.log"),
		"geo":          filepath.Join(dir, "mihomo-geo.log"),
		"auto_update":  filepath.Join(dir, "mihomo-auto-update.log"),
		"notify":       filepath.Join(dir, "mihomo-notify.log"),
	}
}

var levelRE = regexp.MustCompile(`level=([a-zA-Z]+)`)

func coreLogLevel(line string) string {
	m := levelRE.FindStringSubmatch(line)
	level := ""
	if m != nil {
		level = strings.ToLower(m[1])
	}
	switch level {
	case "warning":
		return "warn"
	case "fatal":
		return "error"
	}
	return level
}

func (pn *Panel) readLogView(source, level, query string, limit int) (string, string) {
	path, ok := pn.logSources()[source]
	if !ok {
		return "", "未知日志"
	}
	if !fileExists(path) {
		return "", "日志还没有生成"
	}
	filtering := level != "" || query != ""
	n, tail := limit, int64(LogTailBytes)
	if filtering {
		n, tail = 200000, logSearchTailBytes
	}
	lines := splitLines(readRecentLogLines(path, n, tail))
	if level != "" && source == "core" {
		var f []string
		for _, l := range lines {
			if coreLogLevel(l) == level {
				f = append(f, l)
			}
		}
		lines = f
	}
	if query != "" {
		needle := strings.ToLower(query)
		var f []string
		for _, l := range lines {
			if strings.Contains(strings.ToLower(l), needle) {
				f = append(f, l)
			}
		}
		lines = f
	}
	total := len(lines)
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	note := ""
	if filtering && total > len(lines) {
		note = fmt.Sprintf("共找到 %d 行，显示最新 %d 行", total, len(lines))
	}
	return strings.Join(lines, "\n"), note
}

// ---------------------------------------------------------------- security

func (pn *Panel) securityStatus() M {
	user, password := pn.webCredentials()
	controller := strings.Trim(strings.Trim(strings.TrimSpace(pn.ConfigValue("external-controller")), `"`), "'")
	secret := pn.ConfigValue("secret")
	host := controller
	if i := strings.LastIndex(controller, ":"); i >= 0 {
		host = controller[:i]
	}
	return M{
		"web_user":                 user,
		"password_strong":          pn.passwordStrengthReported(password),
		"controller":               controller,
		"controller_exposed":       controller != "" && host != "127.0.0.1" && host != "localhost" && host != "[::1]",
		"controller_secret_set":    secret != "",
		"controller_secret_strong": runeLen(secret) >= 12,
		"login_max_failures":       LoginMaxFailures,
		"login_lockout_seconds":    LoginLockoutSeconds,
		"session_days":             SessionDays,
	}
}
