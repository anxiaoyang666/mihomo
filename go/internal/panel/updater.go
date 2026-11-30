package panel

// Port of manager/auto_update.py: ui → core → panel, run daily by cron.
// The core update verifies, backs up, swaps atomically, restarts and health
// checks; any failure swaps the old binary back.

import (
	"compress/gzip"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	CoreRepo            = "MetaCubeX/mihomo"
	coreReleasesAPI     = "https://api.github.com/repos/" + CoreRepo + "/releases?per_page=30"
	coreBackupKeep      = 3
	coreMaxBytes        = 256 * 1024 * 1024
	healthTimeout       = 30 * time.Second
	healthInterval      = 2 * time.Second
	dnsTestName         = "www.google.com"
	intervalSlack       = 3600
	day                 = 86400
	ExitAutoUpdateBusy  = 3
	autoUpdateFetchSize = 8 * 1024 * 1024
)

var corePlatforms = map[string]string{
	"x86_64": "linux-amd64-compatible", "amd64": "linux-amd64-compatible",
	"aarch64": "linux-arm64", "arm64": "linux-arm64",
}

var stableTagRE = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
var notifyResults = map[string]bool{"updated": true, "failed": true, "rolled_back": true}
var notifyItemNames = map[string]string{"core": "mihomo 内核", "ui": "Dashboard", "panel": "管理面板"}

func versionText(v string) string {
	t, ok := VersionTuple(v)
	if !ok {
		return ""
	}
	return fmt.Sprintf("v%d.%d.%d", t[0], t[1], t[2])
}

func parseGithubTime(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, false
	}
	return float64(t.UnixNano()) / 1e9, true
}

func formatDays(seconds float64) string { return fmt.Sprintf("%.1f", seconds/day) }

// ---------------------------------------------------------------- runtime

// UpdateRuntime holds the paths and side effects of one run (Runtime in
// auto_update.py); tests replace the function fields.
type UpdateRuntime struct {
	Panel          *Panel
	CoreBin        string
	MihomoDir      string
	ConfigFile     string
	BackupDir      string
	StateFile      string
	LogFile        string
	LockPath       string
	Now            func() float64
	Sleep          func(time.Duration)
	Machine        func() string
	Run            func(args []string, timeout time.Duration) (int, string)
	FetchText      func(urls []string, timeout time.Duration) (bool, string, string)
	Download       func(urls []string, output string) (bool, string)
	ServiceActive  func(name string) bool
	ControllerVer  func() string
	ControllerReq  func(method, path string, timeout time.Duration) (int, string)
	DNSProbe       func(host string, port int, name string) (bool, string)
	ListeningPorts func() map[int]bool
	Notify         func(title, content string) bool
	UpgradePanel   func() (bool, string, bool)
	GoRelease      func() (*GoRelease, string, string)
	HealthTimeout  time.Duration
	HealthInterval time.Duration
	Echo           func(string)
}

func machine() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	}
	return runtime.GOARCH
}

func NewUpdateRuntime(pn *Panel) *UpdateRuntime {
	rt := &UpdateRuntime{
		Panel: pn, CoreBin: pn.P.CoreBin, MihomoDir: pn.P.MihomoDir, ConfigFile: pn.P.ConfigFile,
		BackupDir: pn.P.BackupDir, StateFile: pn.P.AutoUpdateState, LogFile: pn.P.AutoUpdateLog,
		LockPath: AutoUpdateLockPath(), Now: now, Sleep: time.Sleep, Machine: machine,
		HealthTimeout: healthTimeout, HealthInterval: healthInterval,
		Echo: func(s string) { fmt.Println(s) },
	}
	rt.Run = func(args []string, timeout time.Duration) (int, string) {
		r := DefaultRunner(args, "", timeout)
		return r.Code, r.Output()
	}
	rt.FetchText = func(urls []string, timeout time.Duration) (bool, string, string) {
		return pn.ReadURLText(urls, timeout, autoUpdateFetchSize)
	}
	rt.Download = func(urls []string, output string) (bool, string) {
		return pn.DownloadFile(urls, output, 120*time.Second, 0)
	}
	rt.ServiceActive = pn.isServiceActive
	rt.ControllerVer = func() string {
		ok, data := pn.MihomoAPIGet("/version", 3*time.Second)
		if !ok || !pyTruthy(data["version"]) {
			return ""
		}
		return str(data["version"])
	}
	rt.ControllerReq = func(method, path string, timeout time.Duration) (int, string) {
		s := pn.controllerSettings()
		status, body, err := pn.controllerDo(method, s.BaseURL+path, s.Secret, nil, "", timeout)
		if err != nil {
			return 0, err.Error()
		}
		if status >= 400 {
			return status, truncRunes(strings.TrimSpace(strings.ToValidUTF8(string(body), "�")), 200)
		}
		return status, ""
	}
	rt.DNSProbe = defaultDNSProbe
	rt.ListeningPorts = func() map[int]bool { return defaultListeningPorts(rt.Run) }
	rt.Notify = func(title, content string) bool {
		script := filepath.Join(pn.P.ScriptDir, "notify.sh")
		if fileExists(script) {
			rt.Run([]string{"bash", script, title, content}, 60*time.Second)
		}
		return true
	}
	// auto-update sends its own failure notice
	rt.UpgradePanel = func() (bool, string, bool) { return pn.upgradePanel(false) }
	rt.GoRelease = pn.GoUpgradeCandidate
	return rt
}

// ---------------------------------------------------------------- DNS / ports

func BuildDNSQuery(name string, qid uint16) []byte {
	b := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(b[0:], qid)
	binary.BigEndian.PutUint16(b[2:], 0x0100)
	binary.BigEndian.PutUint16(b[4:], 1)
	for _, part := range strings.Split(strings.Trim(name, "."), ".") {
		b = append(b, byte(len(part)))
		b = append(b, part...)
	}
	return append(b, 0, 0, 1, 0, 1)
}

func ParseDNSAnswerCount(data []byte, qid uint16) (int, string) {
	if len(data) < 12 {
		return 0, "应答太短"
	}
	rid := binary.BigEndian.Uint16(data[0:])
	flags := binary.BigEndian.Uint16(data[2:])
	an := int(binary.BigEndian.Uint16(data[6:]))
	if rid != qid || flags&0x8000 == 0 {
		return 0, "应答 ID 不匹配"
	}
	if rc := flags & 0x000F; rc != 0 {
		return 0, fmt.Sprintf("RCODE=%d", rc)
	}
	if an == 0 {
		return 0, "没有应答记录"
	}
	return an, ""
}

func defaultDNSProbe(host string, port int, name string) (bool, string) {
	var idb [2]byte
	rand.Read(idb[:])
	qid := binary.BigEndian.Uint16(idb[:])
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	fail := func(err error) (bool, string) {
		return false, fmt.Sprintf("DNS %s:%d 查询 %s 失败：%v", host, port, name, err)
	}
	conn, err := net.DialTimeout("udp", addr, 3*time.Second)
	if err != nil {
		return fail(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(BuildDNSQuery(name, qid)); err != nil {
		return fail(err)
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return fail(err)
	}
	if count, detail := ParseDNSAnswerCount(buf[:n], qid); count <= 0 {
		return false, fmt.Sprintf("DNS %s:%d 查询 %s 无结果：%s", host, port, name, detail)
	}
	return true, fmt.Sprintf("DNS %s:%d 解析 %s 成功", host, port, name)
}

func ParseProcNetTCP(text string) map[int]bool {
	ports := map[int]bool{}
	lines := splitLines(text)
	for i, line := range lines {
		if i == 0 {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) > 3 && parts[3] == "0A" {
			if j := strings.LastIndexByte(parts[1], ':'); j >= 0 {
				if p, err := strconv.ParseInt(parts[1][j+1:], 16, 64); err == nil {
					ports[int(p)] = true
				}
			}
		}
	}
	return ports
}

var ssPortRE = regexp.MustCompile(`:(\d+)$`)

func defaultListeningPorts(run func([]string, time.Duration) (int, string)) map[int]bool {
	ports := map[int]bool{}
	found := false
	for _, p := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		if data, err := os.ReadFile(p); err == nil {
			for k := range ParseProcNetTCP(string(data)) {
				ports[k] = true
			}
			found = true
		}
	}
	if found {
		return ports
	}
	rc, out := run([]string{"ss", "-ltnH"}, 10*time.Second)
	if rc != 0 {
		return ports
	}
	for _, line := range splitLines(out) {
		parts := strings.Fields(line)
		if len(parts) >= 4 {
			if m := ssPortRE.FindStringSubmatch(parts[3]); m != nil {
				n, _ := strconv.Atoi(m[1])
				ports[n] = true
			}
		}
	}
	return ports
}

// ---------------------------------------------------------------- state & log

func (rt *UpdateRuntime) writeLog(item, message string) string {
	line := fmt.Sprintf("[%s] [%s] %s", time.Unix(int64(rt.Now()), 0).Format("2006-01-02 15:04:05"), item, message)
	_ = os.MkdirAll(filepath.Dir(rt.LogFile), 0o755)
	if f, err := os.OpenFile(rt.LogFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		f.WriteString(line + "\n")
		f.Close()
	}
	return line
}

type resultOpt struct {
	current, latest, from, to, reason string
	details                           []string
}

func makeResult(item, result, message string, o resultOpt) M {
	r := M{"item": item, "result": result, "message": message, "current": o.current, "latest": o.latest,
		"from": o.from, "to": o.to}
	if o.reason != "" {
		r["reason"] = o.reason
	}
	if len(o.details) > 0 {
		r["detail_lines"] = o.details
	}
	return r
}

func (rt *UpdateRuntime) record(state, report M, dryRun bool) {
	items := state["items"].(M)
	key := str(report["item"])
	item, ok := items[key].(map[string]any)
	if !ok {
		item = M{}
		items[key] = item
	}
	nowI := int64(rt.Now())
	item["last_check"] = nowI
	for _, k := range []string{"current", "latest"} {
		if pyTruthy(report[k]) {
			item[k] = report[k]
		}
	}
	if v, has := report["latest_eligible"]; has {
		item["latest_eligible"] = strOr(v)
		if pyTruthy(report["latest_published_at"]) {
			item["latest_published_at"] = firstNumber(report["latest_published_at"])
		} else {
			delete(item, "latest_published_at")
		}
	}
	if dryRun {
		item["last_dry_run"] = M{"time": nowI, "result": report["result"], "message": report["message"]}
		return
	}
	if report["result"] == "not_due" {
		item["next_due"] = report["next_due"]
		return
	}
	item["last_result"], item["from"], item["to"] = report["result"], strOr(report["from"]), strOr(report["to"])
	item["message"], item["last_run"] = report["message"], nowI
	for _, k := range []string{"started_at", "last_success"} {
		if pyTruthy(report[k]) {
			item[k] = report[k]
		}
	}
}

func vlabel(v any) string {
	s := strings.TrimSpace(strOr(v))
	if s == "" {
		return ""
	}
	return "v" + strings.TrimLeft(s, "v")
}

func shortText(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return truncRunes(text, limit-1) + "…"
}

func subjectOf(name, suffix string) string {
	r, _ := utf8.DecodeLastRuneInString(name)
	if name != "" && r < 128 {
		return name + " " + suffix
	}
	return name + suffix
}

func toStrings(v any) []string {
	switch x := v.(type) {
	case []string:
		return append([]string(nil), x...)
	case []any:
		out := make([]string, len(x))
		for i, it := range x {
			out[i] = str(it)
		}
		return out
	}
	return nil
}

// NoticeFor maps a result to (level, subject, lines); ok=false means no notice.
func NoticeFor(report M) (string, string, []string, bool) {
	result := str(report["result"])
	if !notifyResults[result] {
		return "", "", nil, false
	}
	name := notifyItemNames[str(report["item"])]
	if name == "" {
		name = str(report["item"])
	}
	old, nw := vlabel(report["from"]), vlabel(report["to"])
	var change []string
	if old != "" && nw != "" {
		change = []string{old + " → " + nw}
	}
	details := toStrings(report["detail_lines"])
	reason := strOr(report["reason"])
	if reason == "" {
		reason = shortText(strOr(report["message"]), 60)
	}
	switch result {
	case "updated":
		return "ok", subjectOf(name, "已更新"), append(change, details...), true
	case "rolled_back":
		return "fail", subjectOf(name, "更新失败，已回滚"), append(append(change, reason), details...), true
	}
	tail := details
	if len(tail) == 0 && old != "" {
		tail = []string{"未做任何改动，继续运行 " + old}
	}
	return "warn", subjectOf(name, "更新失败"), append(append(change, reason), tail...), true
}

func (rt *UpdateRuntime) notifyResult(report M) {
	level, subject, lines, ok := NoticeFor(report)
	if !ok {
		return
	}
	rt.Panel.NotifyEvent(level, subject, lines, "", rt.Notify)
}

// ---------------------------------------------------------------- GitHub

func (rt *UpdateRuntime) fetchJSON(u string) (bool, any, string) {
	urls := []string{u}
	if p := rt.Panel.GithubProxyPrefix(); p != "" {
		urls = append(urls, p+u)
	}
	ok, text, _ := rt.FetchText(urls, 20*time.Second)
	if !ok {
		return false, nil, "请求失败：" + text
	}
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return false, nil, "返回的不是 JSON"
	}
	return true, v, ""
}

type stableRelease struct {
	v         [3]int
	tag       string
	published float64
}

// PickCoreRelease returns (installable tag, newest stable tag, note).
func PickCoreRelease(releases any, minAgeDays int, nowT float64) (string, string, string) {
	var stable []stableRelease
	list, _ := releases.([]any)
	for _, r := range list {
		m, ok := r.(map[string]any)
		if !ok || pyTruthy(m["draft"]) || pyTruthy(m["prerelease"]) {
			continue
		}
		tag := strOr(m["tag_name"])
		pub, okP := parseGithubTime(m["published_at"])
		if !stableTagRE.MatchString(tag) || !okP {
			continue
		}
		v, _ := VersionTuple(tag)
		stable = append(stable, stableRelease{v, tag, pub})
	}
	if len(stable) == 0 {
		return "", "", "没有找到稳定版 release"
	}
	sort.SliceStable(stable, func(i, j int) bool {
		if c := CompareVersion(stable[i].v, stable[j].v); c != 0 {
			return c > 0
		}
		if stable[i].tag != stable[j].tag {
			return stable[i].tag > stable[j].tag
		}
		return stable[i].published > stable[j].published
	})
	newest := stable[0]
	tooNew := fmt.Sprintf("最新稳定版 %s 发布 %s 天，不足 %d 天", newest.tag, formatDays(nowT-newest.published), minAgeDays)
	for _, s := range stable {
		if nowT-s.published >= float64(minAgeDays*day) {
			if s.tag == newest.tag {
				return s.tag, newest.tag, ""
			}
			return s.tag, newest.tag, tooNew
		}
	}
	return "", newest.tag, tooNew
}

func releasePublishedAt(releases any, tag string) any {
	list, _ := releases.([]any)
	for _, r := range list {
		if m, ok := r.(map[string]any); ok && m["tag_name"] == tag {
			if t, ok := parseGithubTime(m["published_at"]); ok {
				return t
			}
			return nil
		}
	}
	return nil
}

func CoreAsset(tag, mach string) (string, string) {
	p := corePlatforms[strings.ToLower(mach)]
	if p == "" {
		return "", ""
	}
	name := fmt.Sprintf("mihomo-%s-%s.gz", p, tag)
	return name, fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", CoreRepo, tag, name)
}

func (rt *UpdateRuntime) panelLatestCommitTime(repo, branch string) (float64, string) {
	owner, name, ok := GithubRepoParts(repo)
	if !ok {
		return 0, "只支持 GitHub 仓库"
	}
	u := fmt.Sprintf("https://api.github.com/repos/%s/%s/commits?path=remote-root&sha=%s&per_page=1", owner, name, pyQuote(branch))
	okJ, data, msg := rt.fetchJSON(u)
	if !okJ {
		return 0, fmt.Sprintf("GitHub 提交记录不可用（%s）", msg)
	}
	if list, ok := data.([]any); ok && len(list) > 0 {
		c := asMap(asMap(asMap(list[0])["commit"])["committer"])
		if t, ok := parseGithubTime(c["date"]); ok {
			return t, ""
		}
	}
	return 0, "GitHub 提交记录格式无法识别"
}

// ---------------------------------------------------------------- health targets

func intPort(v any) int {
	if v == nil {
		return 0
	}
	var s string
	switch x := v.(type) {
	case int:
		s = strconv.Itoa(x)
	case float64:
		if x != float64(int64(x)) {
			return int(x) // Python int(float) truncates; str(1.5) → "1.5" fails though
		}
		s = strconv.FormatInt(int64(x), 10)
	case bool:
		if x {
			s = "1"
		} else {
			s = "0"
		}
	default:
		s = str(v)
	}
	s = strings.Trim(strings.TrimSpace(s), `'"`)
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n >= 65536 {
		return 0
	}
	return n
}

type healthTargets struct {
	DNS   *[2]any // host string, port int
	Ports map[int]bool
}

func (t healthTargets) dnsHostPort() (string, int) { return t.DNS[0].(string), t.DNS[1].(int) }

func ReadHealthTargets(configFile string) healthTargets {
	text := ""
	if data, err := os.ReadFile(configFile); err == nil {
		text = string(data)
	}
	ports := map[int]bool{}
	var dnsEnabled bool
	var dnsListen string
	if data, ok := yamlLoadMap(text); ok {
		dns, _ := data["dns"].(map[string]any)
		if dns != nil {
			dnsEnabled = dns["enable"] == true || strings.ToLower(pyStr(dns["enable"])) == "true"
		}
		if dnsEnabled && pyTruthy(dns["listen"]) {
			dnsListen = pyStr(dns["listen"])
		}
		if p := intPort(data["mixed-port"]); p > 0 {
			ports[p] = true
		}
		if ls, ok := data["listeners"].([]any); ok {
			for _, l := range ls {
				if m, ok := l.(map[string]any); ok {
					if p := intPort(m["port"]); p > 0 {
						ports[p] = true
					}
				}
			}
		}
	} else {
		dnsEnabled, dnsListen, ports = fallbackHealthTargets(text)
	}
	t := healthTargets{Ports: ports}
	if dnsEnabled {
		if dnsListen == "" {
			dnsListen = "127.0.0.1:53"
		}
		h, p := ParseListen(dnsListen)
		t.DNS = &[2]any{h, p}
	}
	return t
}

// pyStr is Python str() for YAML scalars (True/False/None capitalised).
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return str(v)
}

var listenerPortRE = regexp.MustCompile(`(?:^|[\s{,])port\s*:\s*['"]?(\d+)`)

func fallbackHealthTargets(text string) (bool, string, map[int]bool) {
	ports := map[int]bool{}
	dnsEnabled, dnsListen := false, ""
	section := ""
	childIndent := -1
	for _, line := range splitLines(text) {
		stripped := line
		if i := strings.Index(stripped, " #"); i >= 0 {
			stripped = stripped[:i]
		}
		stripped = strings.TrimRight(stripped, " \t\r\n\v\f")
		if strings.TrimSpace(stripped) == "" || strings.HasPrefix(strings.TrimLeft(stripped, " \t\r\n\v\f"), "#") {
			continue
		}
		first := line[0]
		if !(first == ' ' || first == '\t' || first == '\r' || first == '\n' || first == '\v' || first == '\f') && !strings.HasPrefix(line, "-") {
			key, value, _ := strings.Cut(stripped, ":")
			section, childIndent = strings.TrimSpace(key), -1
			if section == "mixed-port" {
				if p := intPort(value); p > 0 {
					ports[p] = true
				}
			}
			continue
		}
		switch section {
		case "dns":
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if childIndent < 0 {
				childIndent = indent
			}
			if indent != childIndent {
				continue
			}
			key, value, _ := strings.Cut(strings.TrimSpace(stripped), ":")
			value = strings.Trim(strings.TrimSpace(value), `'"`)
			if key == "enable" {
				dnsEnabled = strings.ToLower(value) == "true"
			} else if key == "listen" {
				dnsListen = value
			}
		case "listeners":
			for _, m := range listenerPortRE.FindAllStringSubmatch(strings.TrimLeft(stripped, " -"), -1) {
				if p := intPort(m[1]); p > 0 {
					ports[p] = true
				}
			}
		}
	}
	return dnsEnabled, dnsListen, ports
}

var listenV6RE = regexp.MustCompile(`^\[([^\]]*)\]:(\d+)$`)
var listenRE = regexp.MustCompile(`^([^:]*):(\d+)$`)

func ParseListen(v string) (string, int) {
	v = strings.Trim(strings.TrimSpace(v), `'"`)
	m := listenV6RE.FindStringSubmatch(v)
	if m == nil {
		m = listenRE.FindStringSubmatch(v)
	}
	if m == nil {
		return "127.0.0.1", 53
	}
	host := m[1]
	port, _ := strconv.Atoi(m[2])
	switch host {
	case "", "0.0.0.0", "::", "*":
		host = "127.0.0.1"
	}
	return host, port
}

func healthSummary(t healthTargets) string {
	parts := []string{"服务"}
	if t.DNS != nil {
		parts = append(parts, "DNS")
	}
	if len(t.Ports) > 0 {
		parts = append(parts, "入口端口")
	}
	return strings.Join(parts, "、")
}

func (rt *UpdateRuntime) healthCheck(expected string, t healthTargets) (bool, []string, []string) {
	deadline := rt.Now() + rt.HealthTimeout.Seconds()
	for {
		var failures, labels []string
		if !rt.ServiceActive("mihomo") {
			failures = append(failures, "systemctl is-active mihomo 不是 active")
			labels = append(labels, "服务没有运行")
		} else {
			reported := versionText(rt.ControllerVer())
			want := versionText(expected)
			if reported == "" {
				failures = append(failures, "控制器 /version 没有响应")
				labels = append(labels, "控制器无响应")
			} else if reported != want {
				failures = append(failures, fmt.Sprintf("控制器报告版本 %s，期望 %s", reported, want))
				labels = append(labels, fmt.Sprintf("运行的版本是 %s，不是 %s", reported, want))
			}
			if t.DNS != nil {
				h, p := t.dnsHostPort()
				if ok, detail := rt.DNSProbe(h, p, dnsTestName); !ok {
					failures = append(failures, detail)
					labels = append(labels, "DNS 无法解析")
				}
			}
			if len(t.Ports) > 0 {
				listening := rt.ListeningPorts()
				var missing []int
				for p := range t.Ports {
					if !listening[p] {
						missing = append(missing, p)
					}
				}
				sort.Ints(missing)
				if len(missing) > 0 {
					ss := make([]string, len(missing))
					for i, p := range missing {
						ss[i] = strconv.Itoa(p)
					}
					ports := strings.Join(ss, ", ")
					failures = append(failures, "入站端口没有在监听："+ports)
					labels = append(labels, fmt.Sprintf("入口端口 %s 没有监听", ports))
				}
			}
		}
		if len(failures) == 0 {
			return true, nil, nil
		}
		if rt.Now() >= deadline {
			return false, failures, labels
		}
		rt.Sleep(rt.HealthInterval)
	}
}

// ---------------------------------------------------------------- core

func (rt *UpdateRuntime) binaryVersion(path string) string {
	if !fileExists(path) {
		return ""
	}
	rc, out := rt.Run([]string{path, "-v"}, 15*time.Second)
	if rc != 0 {
		return ""
	}
	return versionText(out)
}

func (rt *UpdateRuntime) pruneCoreBackups() {
	entries, err := os.ReadDir(rt.BackupDir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "mihomo-core.") {
			names = append(names, e.Name())
		}
	}
	suffix := func(n string) string { return n[strings.LastIndexByte(n, '.')+1:] }
	sort.SliceStable(names, func(i, j int) bool { return suffix(names[i]) > suffix(names[j]) })
	for i, n := range names {
		if i >= coreBackupKeep {
			_ = os.Remove(filepath.Join(rt.BackupDir, n))
		}
	}
}

func (rt *UpdateRuntime) replaceCore(source string) error {
	staging := rt.CoreBin + ".new"
	if err := copyFile2(source, staging); err != nil {
		return err
	}
	if err := os.Chmod(staging, 0o755); err != nil {
		return err
	}
	return os.Rename(staging, rt.CoreBin)
}

// DecompressCore gunzips with CRC check and a size cap (gzip -t).
func DecompressCore(gzPath, output string) error {
	src, err := os.Open(gzPath)
	if err != nil {
		return err
	}
	defer src.Close()
	zr, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	dst, err := os.Create(output)
	if err != nil {
		return err
	}
	n, err := io.Copy(dst, io.LimitReader(zr, coreMaxBytes+1))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > coreMaxBytes {
		return errors.New("解压后超过大小上限")
	}
	if n == 0 {
		return errors.New("解压后文件为空")
	}
	return os.Chmod(output, 0o755)
}

func (rt *UpdateRuntime) updateCore(s AutoUpdateSettings, dryRun bool) M {
	seen := M{}
	report := rt.updateCoreInner(s, dryRun, seen)
	if len(seen) > 0 {
		if pyTruthy(seen["latest"]) {
			report["latest"] = seen["latest"]
		}
		report["latest_eligible"] = seen["latest_eligible"]
		report["latest_published_at"] = seen["latest_published_at"]
	}
	return report
}

func (rt *UpdateRuntime) updateCoreInner(s AutoUpdateSettings, dryRun bool, seen M) M {
	current := rt.binaryVersion(rt.CoreBin)
	if current == "" {
		return makeResult("core", "skipped", rt.CoreBin+" 不存在或无法执行，自动更新不负责首次安装", resultOpt{})
	}
	ok, releases, msg := rt.fetchJSON(coreReleasesAPI)
	if !ok {
		return makeResult("core", "skipped", "无法获取 mihomo 发布列表，跳过："+msg, resultOpt{current: current})
	}
	tag, newest, note := PickCoreRelease(releases, s.CoreMinAgeDays, rt.Now())
	if newest != "" {
		seen["latest"], seen["latest_eligible"], seen["latest_published_at"] = newest, tag, releasePublishedAt(releases, newest)
	}
	if tag == "" {
		if note == "" {
			note = "没有可安装的稳定版"
		}
		return makeResult("core", "up_to_date", note, resultOpt{current: current})
	}
	tv, _ := VersionTuple(tag)
	cv, _ := VersionTuple(current)
	if c := CompareVersion(tv, cv); c <= 0 {
		message := fmt.Sprintf("当前 %s，满足条件的最新稳定版 %s", current, tag)
		if c < 0 {
			message += "，不降级"
		}
		if note != "" {
			message += "；" + note
		}
		return makeResult("core", "up_to_date", message, resultOpt{current: current, latest: tag})
	}
	assetName, u := CoreAsset(tag, rt.Machine())
	if u == "" {
		return makeResult("core", "failed", "不支持的架构："+rt.Machine(), resultOpt{current: current, latest: tag,
			reason: fmt.Sprintf("不支持这台设备的 CPU 架构（%s）", rt.Machine())})
	}
	noteSuffix := ""
	if note != "" {
		noteSuffix = "；" + note
	}
	if dryRun {
		return makeResult("core", "available", fmt.Sprintf("可以从 %s 更新到 %s（%s）", current, tag, assetName)+noteSuffix,
			resultOpt{current: current, latest: tag, from: current, to: tag})
	}
	fail := func(message, reason string) M {
		return makeResult("core", "failed", message, resultOpt{current: current, latest: tag, from: current, to: tag, reason: reason})
	}

	targets := ReadHealthTargets(rt.ConfigFile)
	workdir, err := os.MkdirTemp(rt.MihomoDir, ".auto-update.")
	if err != nil {
		return fail("创建临时目录失败："+err.Error(), "更新过程出错")
	}
	defer os.RemoveAll(workdir)
	gzPath := filepath.Join(workdir, assetName)
	newBin := filepath.Join(workdir, "mihomo-core")
	var metaDoc any
	metaURL := "https://api.github.com/repos/" + CoreRepo + "/releases/tags/" + pyQuote(tag)
	if mok, mtext, msrc := rt.FetchText([]string{metaURL}, 20*time.Second); mok && msrc == metaURL {
		var parsed any
		if json.Unmarshal([]byte(mtext), &parsed) == nil {
			switch parsed.(type) {
			case map[string]any, []any:
				metaDoc = parsed
			}
		}
	}
	okD, detail := rt.Download(rt.Panel.GithubBinaryCandidateURLs(u), gzPath)
	if !okD {
		return fail(fmt.Sprintf("下载 %s 失败：%s", assetName, detail), "新版本下载失败（GitHub 或下载代理连不上）")
	}
	viaProxy := !strings.HasPrefix(detail, "https://github.com/")
	verified, why := VerifyCoreDownload(gzPath, metaDoc, assetName, viaProxy)
	if !verified {
		return fail("内核校验失败："+why, "下载的内核和 GitHub 发布的摘要不一致")
	}
	if why != "" {
		rt.writeLog("core", why)
	}
	if err := DecompressCore(gzPath, newBin); err != nil {
		return fail("压缩包校验失败："+err.Error(), "下载的新版本文件已损坏")
	}
	if reported := rt.binaryVersion(newBin); reported != tag {
		if reported == "" {
			reported = "无法执行"
		}
		return fail(fmt.Sprintf("新内核 -v 报告 %s，期望 %s，未做改动", reported, tag), "新版本无法运行或版本号不对")
	}
	if rc, out := rt.Run([]string{newBin, "-t", "-d", rt.MihomoDir, "-f", rt.ConfigFile}, 60*time.Second); rc != 0 {
		out = strings.TrimSpace(out)
		if r := []rune(out); len(r) > 1500 {
			out = string(r[len(r)-1500:])
		}
		return fail(fmt.Sprintf("新内核 %s 校验当前配置失败，未做改动：\n%s", tag, out),
			fmt.Sprintf("新版本不认当前配置（%s 校验 config.yaml 未通过）", tag))
	}
	if err := os.MkdirAll(rt.BackupDir, 0o755); err != nil {
		return fail("出错："+err.Error(), "更新过程出错："+shortText(err.Error(), 50))
	}
	st := time.Unix(int64(rt.Now()), 0).Format("20060102150405")
	backup := filepath.Join(rt.BackupDir, fmt.Sprintf("mihomo-core.%s.%s", current, st))
	if err := copyFile2(rt.CoreBin, backup); err != nil {
		return fail("出错："+err.Error(), "更新过程出错："+shortText(err.Error(), 50))
	}
	_ = os.Chmod(backup, 0o755)
	rt.pruneCoreBackups()
	rt.writeLog("core", fmt.Sprintf("已备份 %s 到 %s，开始替换为 %s", current, backup, tag))

	var healthy bool
	var failures, labels []string
	if err := rt.replaceCore(newBin); err != nil {
		healthy, failures, labels = false, []string{"替换/重启出错：" + err.Error()}, []string{"替换或重启时出错"}
	} else {
		rt.Run([]string{"systemctl", "restart", "mihomo"}, 60*time.Second)
		healthy, failures, labels = rt.healthCheck(tag, targets)
	}
	if healthy {
		return makeResult("core", "updated", fmt.Sprintf("已从 %s 更新到 %s，健康检查通过", current, tag),
			resultOpt{current: tag, latest: tag, from: current, to: tag, details: []string{"健康检查通过：" + healthSummary(targets)}})
	}
	return rt.rollbackCore(backup, current, tag, targets, failures, labels)
}

func (rt *UpdateRuntime) rollbackCore(backup, current, tag string, t healthTargets, failures, labels []string) M {
	rt.writeLog("core", fmt.Sprintf("%s 健康检查失败：%s，回滚到 %s", tag, strings.Join(failures, "；"), current))
	var healthy bool
	var after, afterLabels []string
	if err := rt.replaceCore(backup); err != nil {
		healthy, after, afterLabels = false, []string{"回滚出错：" + err.Error()}, []string{"换回旧版本时出错"}
	} else {
		rt.Run([]string{"systemctl", "restart", "mihomo"}, 60*time.Second)
		healthy, after, afterLabels = rt.healthCheck(current, t)
	}
	message := fmt.Sprintf("%s 健康检查失败（%s），已回滚到 %s", tag, strings.Join(failures, "；"), current)
	if len(labels) == 0 {
		labels = failures
	}
	reason := "新版本没通过健康检查：" + strings.Join(labels, "、")
	var details []string
	if healthy {
		message += "，回滚后检查通过"
		details = []string{fmt.Sprintf("已换回 %s，服务恢复正常", current)}
	} else {
		if len(afterLabels) == 0 {
			afterLabels = after
		}
		message += fmt.Sprintf("。回滚后检查仍未通过（%s），需要人工处理！", strings.Join(after, "；"))
		details = []string{fmt.Sprintf("已换回 %s，但仍不正常：%s", current, strings.Join(afterLabels, "、")), "需要尽快人工处理"}
	}
	return makeResult("core", "rolled_back", message, resultOpt{current: current, latest: tag, from: current, to: tag, reason: reason, details: details})
}

// ---------------------------------------------------------------- dashboard UI

func (rt *UpdateRuntime) uiDir() string {
	v := rt.Panel.ConfigValue("external-ui")
	if v == "" {
		return ""
	}
	if filepath.IsAbs(v) {
		return v
	}
	return filepath.Join(rt.MihomoDir, v)
}

func (rt *UpdateRuntime) updateUI(s AutoUpdateSettings, state M, dryRun bool) M {
	interval := s.UIIntervalDays
	lastSuccess := firstNumber(asMap(state["items"].(M)["ui"])["last_success"])
	nextDue := lastSuccess + int64(interval*day) - intervalSlack
	if lastSuccess != 0 && rt.Now() < float64(nextDue) {
		dueText := time.Unix(nextDue, 0).Format("2006-01-02 15:04")
		r := makeResult("ui", "not_due", fmt.Sprintf("距上次更新不足 %d 天，%s 之后再更新", interval, dueText), resultOpt{})
		r["next_due"] = nextDue
		return r
	}
	target := rt.uiDir()
	if target == "" {
		return makeResult("ui", "skipped", "config.yaml 没有配置 external-ui，跳过", resultOpt{})
	}
	if dryRun {
		return makeResult("ui", "available", fmt.Sprintf("已到更新间隔（%d 天），将通过控制器重新下载 Dashboard", interval), resultOpt{})
	}
	workdir, err := os.MkdirTemp(rt.MihomoDir, ".ui-backup.")
	if err != nil {
		return makeResult("ui", "failed", "出错："+err.Error(), resultOpt{reason: "更新过程出错：" + shortText(err.Error(), 50)})
	}
	defer os.RemoveAll(workdir)
	backup := filepath.Join(workdir, "ui")
	hadUI := isDir(target)
	if hadUI {
		if err := copyTree(target, backup); err != nil {
			return makeResult("ui", "failed", "出错："+err.Error(), resultOpt{reason: "更新过程出错：" + shortText(err.Error(), 50)})
		}
	}
	status, detail := rt.ControllerReq("POST", "/upgrade/ui", 120*time.Second)
	var problems []string
	var reason string
	if status != 200 && status != 204 {
		st := "无响应"
		if status != 0 {
			st = strconv.Itoa(status)
		}
		problems = append(problems, strings.TrimSpace(fmt.Sprintf("POST /upgrade/ui 返回 %s %s", st, detail)))
		if status != 0 {
			reason = fmt.Sprintf("下载新版本失败（mihomo 返回 HTTP %d）", status)
		} else {
			reason = "下载新版本失败（mihomo 控制器无响应）"
		}
	} else {
		cs, cd := rt.ControllerReq("GET", "/ui/", 15*time.Second)
		if cs != 200 {
			st := "无响应"
			if cs != 0 {
				st = strconv.Itoa(cs)
			}
			problems = append(problems, strings.TrimSpace(fmt.Sprintf("GET /ui/ 返回 %s %s", st, cd)))
		}
		if !fileExists(filepath.Join(target, "index.html")) || isDir(filepath.Join(target, "index.html")) {
			problems = append(problems, "更新后 index.html 不存在")
		}
		reason = "新版本下载后页面打不开"
	}
	if len(problems) == 0 {
		r := makeResult("ui", "updated", "Dashboard 已重新下载，/ui/ 可以访问", resultOpt{details: []string{"已重新下载最新版本", "检查通过：页面可以正常打开"}})
		r["last_success"] = int64(rt.Now())
		return r
	}
	if hadUI {
		_ = os.RemoveAll(target)
		if err := os.Rename(backup, target); err != nil {
			_ = copyTree(backup, target)
		}
		return makeResult("ui", "rolled_back", "Dashboard 更新失败，已恢复原文件："+strings.Join(problems, "；"),
			resultOpt{reason: reason, details: []string{"已恢复原来的 Dashboard，可以继续使用"}})
	}
	return makeResult("ui", "failed", "Dashboard 更新失败："+strings.Join(problems, "；"),
		resultOpt{reason: reason, details: []string{"之前没有安装 Dashboard，代理不受影响"}})
}

// ---------------------------------------------------------------- panel

// checkPanel looks at GitHub Releases (the Go panel upgrades from release
// binaries); the waiting period counts from the release's published_at.
func (rt *UpdateRuntime) checkPanel(s AutoUpdateSettings) M {
	current := PanelVersion
	rel, latest, reason := rt.GoRelease()
	withRelease := func(r M, eligible string, published any) M {
		r["latest_eligible"], r["latest_published_at"] = eligible, published
		return r
	}
	if rel == nil {
		if latest == "" {
			return makeResult("panel", "skipped", "无法获取 Go 版发布信息，跳过："+reason, resultOpt{current: current})
		}
		lv, _ := VersionTuple(latest)
		cv, _ := VersionTuple(current)
		if CompareVersion(lv, cv) <= 0 {
			return withRelease(makeResult("panel", "up_to_date", fmt.Sprintf("当前 v%s，最新发布 v%s", current, latest),
				resultOpt{current: current, latest: latest}), latest, nil)
		}
		return withRelease(makeResult("panel", "skipped", reason, resultOpt{current: current, latest: latest}), "", nil)
	}
	latest = rel.Version
	var published any
	if t, ok := parseGithubTime(rel.PublishedAt); ok {
		published = t
	}
	if minAge := s.PanelMinAgeDays; minAge > 0 {
		if published == nil {
			return withRelease(makeResult("panel", "skipped", fmt.Sprintf("v%s 没有发布时间，无法确认已满 %d 天，跳过", latest, minAge),
				resultOpt{current: current, latest: latest}), "", nil)
		}
		age := rt.Now() - published.(float64)
		if age < float64(minAge*day) {
			return withRelease(makeResult("panel", "skipped", fmt.Sprintf("v%s 发布距今 %s 天，不足 %d 天", latest, formatDays(age), minAge),
				resultOpt{current: current, latest: latest}), "", published)
		}
	}
	return withRelease(makeResult("panel", "available", fmt.Sprintf("可以从 v%s 升级到 v%s", current, latest),
		resultOpt{current: current, latest: latest, from: current, to: latest}), latest, published)
}

func (rt *UpdateRuntime) runPanelUpgrade(state M, s AutoUpdateSettings) M {
	check := rt.checkPanel(s)
	if check["result"] != "available" {
		return check
	}
	current, latest := str(check["from"]), str(check["to"])
	ok, message, reloaded := rt.UpgradePanel()
	if ok && reloaded {
		started := makeResult("panel", "started", fmt.Sprintf("面板升级已开始：v%s → v%s", current, latest),
			resultOpt{current: current, latest: latest, from: current, to: latest})
		started["started_at"] = int64(rt.Now())
		return started
	}
	if ok {
		return makeResult("panel", "up_to_date", strings.SplitN(message, "\n", 2)[0], resultOpt{current: current, latest: latest})
	}
	first := ""
	for _, l := range splitLines(message) {
		if strings.TrimSpace(l) != "" {
			first = l
			break
		}
	}
	reason := "升级没有完成"
	if first != "" {
		reason = "升级没有完成：" + shortText(first, 50)
	}
	return makeResult("panel", "failed", message, resultOpt{current: current, latest: latest, from: current, to: latest,
		reason: reason, details: []string{"继续运行 v" + current}})
}

// ---------------------------------------------------------------- entry

// RunUpdates is run_updates(): returns the final JSON report.
func (rt *UpdateRuntime) RunUpdates(dryRun bool, only string) M {
	s := rt.Panel.AutoUpdateSettings()
	state := rt.Panel.ReadAutoUpdateState(rt.StateFile)
	save := func() { _ = rt.Panel.WriteAutoUpdateState(state, rt.StateFile) }
	reports := []any{}
	stopAfterCore := false
	handle := func(report M) {
		reports = append(reports, report)
		rt.record(state, report, dryRun)
		save()
		prefix := ""
		if dryRun {
			prefix = "[检查] "
		}
		label := AutoUpdateResultLabels[str(report["result"])]
		if label == "" {
			label = str(report["result"])
		}
		rt.Echo(rt.writeLog(str(report["item"]), fmt.Sprintf("%s%s：%s", prefix, label, str(report["message"]))))
		if !dryRun {
			rt.notifyResult(report)
		}
	}
	state["last_run"] = int64(rt.Now())
	mode := "update"
	if dryRun {
		mode = "dry-run"
	}
	state["last_run_mode"] = mode
	save()
	start := "开始自动更新"
	if dryRun {
		start = "开始检查（不安装）"
	}
	if only != "" {
		start += "，只处理 " + only
	}
	rt.writeLog("run", start)
	for _, item := range AutoUpdateItems {
		if only != "" && item != only {
			continue
		}
		func() {
			defer func() {
				if e := recover(); e != nil {
					msg := fmt.Sprint(e)
					handle(makeResult(item, "failed", "出错："+msg, resultOpt{reason: "更新过程出错：" + shortText(msg, 50)}))
				}
			}()
			switch {
			case item == "ui":
				handle(rt.updateUI(s, state, dryRun))
			case item == "core":
				r := rt.updateCore(s, dryRun)
				handle(r)
				stopAfterCore = r["result"] == "rolled_back"
			case stopAfterCore:
				handle(makeResult("panel", "skipped", "本次内核更新已回滚，面板升级推迟到下次", resultOpt{current: PanelVersion}))
			case dryRun:
				handle(rt.checkPanel(s))
			default:
				handle(rt.runPanelUpgrade(state, s))
			}
		}()
	}
	state["last_finished"] = int64(rt.Now())
	save()
	success := true
	for _, r := range reports {
		if res := r.(M)["result"]; res == "failed" || res == "rolled_back" {
			success = false
		}
	}
	return M{"success": success, "dry_run": dryRun, "items": reports, "finished_at": state["last_finished"]}
}

// AutoUpdateMain is the `auto-update` subcommand (auto_update.py main()).
func AutoUpdateMain(pn *Panel, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("auto-update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dryRun := fs.Bool("dry-run", false, "只检查并报告，不安装")
	only := fs.String("only", "", "只处理其中一项（core|ui|panel）")
	asJSON := fs.Bool("json", false, "最后一行输出 JSON 报告（面板用）")
	manual := fs.Bool("manual", false, "手动触发：即使 .env 关闭了自动更新也执行")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	switch *only {
	case "", "core", "ui", "panel":
	default:
		fmt.Fprintf(stderr, "auto-update: --only 只能是 core、ui 或 panel\n")
		return 2
	}
	rt := NewUpdateRuntime(pn)
	rt.Echo = func(s string) { fmt.Fprintln(stdout, s) }
	if *asJSON {
		rt.Echo = func(string) {}
	}
	finish := func(report M, code int) int {
		if *asJSON {
			stdout.Write(jsonMarshal(report))
			fmt.Fprintln(stdout)
		}
		return code
	}
	if !*manual && !pn.AutoUpdateSettings().Enabled {
		rt.writeLog("run", "自动更新已关闭（AUTO_UPDATE_ENABLED=false），退出")
		return finish(M{"success": true, "dry_run": *dryRun, "items": []any{}, "message": "自动更新已关闭"}, 0)
	}
	lock, err := AcquireAutoUpdateLock(rt.LockPath)
	if err != nil || lock == nil {
		message := "另一个自动更新正在运行，本次退出"
		if err != nil {
			message = "无法获取自动更新锁：" + err.Error()
		}
		if !*dryRun {
			rt.writeLog("run", message)
		}
		fmt.Fprintln(stderr, message)
		return finish(M{"success": false, "dry_run": *dryRun, "items": []any{}, "message": message}, ExitAutoUpdateBusy)
	}
	defer ReleaseAutoUpdateLock(lock)
	report := rt.RunUpdates(*dryRun, *only)
	code := 1
	if report["success"] == true {
		code = 0
	}
	return finish(report, code)
}
