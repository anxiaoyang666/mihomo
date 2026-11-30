package panel

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/anxiaoyang666/mihomo/go/internal/notify"
)

const (
	AutoUpdateJobID         = "# MIHOMO_AUTO_UPDATE"
	autoUpdateLockName      = "mihomo-auto-update.lock"
	AutoUpdatePanelPending  = 600
	autoUpdateDryRunTimeout = 180 * time.Second
)

var AutoUpdateItems = []string{"ui", "core", "panel"}
var AutoUpdateItemLabels = map[string]string{"ui": "Dashboard", "core": "mihomo 内核", "panel": "管理面板"}
var AutoUpdateResultLabels = map[string]string{
	"updated": "已更新", "up_to_date": "已是最新", "skipped": "已跳过", "failed": "失败",
	"rolled_back": "已回滚", "started": "升级已开始", "available": "有可用更新", "not_due": "未到间隔",
}

var autoUpdateEnvKeys = map[string]string{
	"enabled": "AUTO_UPDATE_ENABLED", "time": "AUTO_UPDATE_TIME",
	"core_min_age_days": "AUTO_UPDATE_CORE_MIN_AGE_DAYS", "panel_min_age_days": "AUTO_UPDATE_PANEL_MIN_AGE_DAYS",
	"ui_interval_days": "AUTO_UPDATE_UI_INTERVAL_DAYS",
}

type autoRange struct {
	key       string
	low, high int
	label     string
	def       int
}

var autoUpdateRanges = []autoRange{
	{"core_min_age_days", 0, 90, "内核发布满几天才更新", 3},
	{"panel_min_age_days", 0, 90, "面板发布满几天才更新", 0},
	{"ui_interval_days", 1, 365, "Dashboard 每隔几天更新", 7},
}

// AutoUpdateSettings is the typed form of the .env settings.
type AutoUpdateSettings struct {
	Enabled         bool   `json:"enabled"`
	Time            string `json:"time"`
	CoreMinAgeDays  int    `json:"core_min_age_days"`
	PanelMinAgeDays int    `json:"panel_min_age_days"`
	UIIntervalDays  int    `json:"ui_interval_days"`
}

func (s *AutoUpdateSettings) set(key string, v int) {
	switch key {
	case "core_min_age_days":
		s.CoreMinAgeDays = v
	case "panel_min_age_days":
		s.PanelMinAgeDays = v
	case "ui_interval_days":
		s.UIIntervalDays = v
	}
}

func (s AutoUpdateSettings) get(key string) int {
	switch key {
	case "core_min_age_days":
		return s.CoreMinAgeDays
	case "panel_min_age_days":
		return s.PanelMinAgeDays
	}
	return s.UIIntervalDays
}

var auTimeRE = regexp.MustCompile(`^(\d{2}):(\d{2})$`)

func autoUpdateTimeValid(v string) bool {
	m := auTimeRE.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	return h <= 23 && mi <= 59
}

var auIntRE = regexp.MustCompile(`^\d{1,6}$`)

// autoUpdateInt: non-negative ints (number or digit string) only.
func autoUpdateInt(v any) (int, bool) {
	switch x := v.(type) {
	case bool, nil:
		return 0, false
	case float64:
		if x != float64(int64(x)) {
			return 0, false
		}
		return int(x), true
	case int:
		return x, true
	}
	text := strings.TrimSpace(str(v))
	if !auIntRE.MatchString(text) {
		return 0, false
	}
	n, _ := strconv.Atoi(text)
	return n, true
}

func defaultAutoUpdateSettings() AutoUpdateSettings {
	return AutoUpdateSettings{Enabled: true, Time: "04:00", CoreMinAgeDays: 3, PanelMinAgeDays: 0, UIIntervalDays: 7}
}

func AutoUpdateSettingsFromEnv(env map[string]string) AutoUpdateSettings {
	s := defaultAutoUpdateSettings()
	switch strings.ToLower(strings.TrimSpace(env[autoUpdateEnvKeys["enabled"]])) {
	case "true":
		s.Enabled = true
	case "false":
		s.Enabled = false
	}
	if t := strings.TrimSpace(env[autoUpdateEnvKeys["time"]]); autoUpdateTimeValid(t) {
		s.Time = t
	}
	for _, r := range autoUpdateRanges {
		raw, ok := env[autoUpdateEnvKeys[r.key]]
		if !ok {
			continue
		}
		if n, ok := autoUpdateInt(raw); ok && n >= r.low && n <= r.high {
			s.set(r.key, n)
		}
	}
	return s
}

func (pn *Panel) AutoUpdateSettings() AutoUpdateSettings {
	return AutoUpdateSettingsFromEnv(pn.ReadEnv())
}

func validateAutoUpdateSettings(data M) (bool, string, AutoUpdateSettings) {
	var errs []string
	out := AutoUpdateSettings{}
	enabled, has := data["enabled"]
	if !has {
		enabled = true
	}
	if s, ok := enabled.(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true":
			enabled = true
		case "false":
			enabled = false
		}
	}
	if b, ok := enabled.(bool); ok {
		out.Enabled = b
	} else {
		errs = append(errs, "开关只能是 true 或 false")
	}
	t := strings.TrimSpace(strOr(data["time"]))
	if !autoUpdateTimeValid(t) {
		errs = append(errs, "更新时间格式应为 HH:MM（00:00–23:59）")
	}
	out.Time = t
	for _, r := range autoUpdateRanges {
		raw, has := data[r.key]
		if !has {
			raw = float64(r.def)
		}
		n, ok := autoUpdateInt(raw)
		if !ok || n < r.low || n > r.high {
			errs = append(errs, fmt.Sprintf("%s应为 %d–%d 的整数", r.label, r.low, r.high))
		}
		out.set(r.key, n)
	}
	if len(errs) > 0 {
		return false, strings.Join(errs, "；"), AutoUpdateSettings{}
	}
	return true, "", out
}

func autoUpdateEnvUpdates(s AutoUpdateSettings) (map[string]string, []string) {
	enabled := "false"
	if s.Enabled {
		enabled = "true"
	}
	u := map[string]string{autoUpdateEnvKeys["enabled"]: enabled, autoUpdateEnvKeys["time"]: s.Time}
	order := []string{autoUpdateEnvKeys["enabled"], autoUpdateEnvKeys["time"]}
	for _, r := range autoUpdateRanges {
		u[autoUpdateEnvKeys[r.key]] = strconv.Itoa(s.get(r.key))
		order = append(order, autoUpdateEnvKeys[r.key])
	}
	return u, order
}

func autoUpdateCronSchedule(t string) string {
	h, m := ParseDailyTime(t, 4, 0)
	return fmt.Sprintf("%d %d * * *", m, h)
}

// AutoUpdateCronCommand runs this binary's auto-update subcommand.
func (pn *Panel) AutoUpdateCronCommand() string {
	return fmt.Sprintf("%s auto-update >/dev/null 2>>%s", pn.Exe, pn.P.AutoUpdateLog)
}

func (pn *Panel) autoUpdateCronLine(s AutoUpdateSettings) string {
	return autoUpdateCronSchedule(s.Time) + " " + pn.AutoUpdateCronCommand() + " " + AutoUpdateJobID
}

func (pn *Panel) applyAutoUpdateCron(s AutoUpdateSettings) (bool, string) {
	return pn.UpdateCron(AutoUpdateJobID, autoUpdateCronSchedule(s.Time), pn.AutoUpdateCronCommand(), s.Enabled)
}

// EnsureAutoUpdateCron rewrites the cron line when it differs from .env.
// Switching from the Python panel this replaces `python3 .../auto_update.py`
// with this binary.
func (pn *Panel) EnsureAutoUpdateCron() (bool, string) {
	s := pn.AutoUpdateSettings()
	res := pn.Run([]string{"crontab", "-l"}, "", 15*time.Second)
	var current []string
	known := res.Err == ""
	for _, l := range splitLines(res.Stdout) {
		if strings.Contains(l, AutoUpdateJobID) {
			current = append(current, l)
		}
	}
	var desired []string
	if s.Enabled {
		desired = []string{pn.autoUpdateCronLine(s)}
	}
	if known && strings.Join(current, "\n") == strings.Join(desired, "\n") && len(current) == len(desired) {
		return true, ""
	}
	return pn.applyAutoUpdateCron(s)
}

// ---------------------------------------------------------------- state & lock

// ReadAutoUpdateState loads auto_update_state.json with the items normalised.
func (pn *Panel) ReadAutoUpdateState(path string) M {
	if path == "" {
		path = pn.P.AutoUpdateState
	}
	var data M
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &data)
	}
	if data == nil {
		data = M{}
	}
	items := asMap(data["items"])
	norm := M{}
	for _, k := range AutoUpdateItems {
		if m, ok := items[k].(map[string]any); ok {
			norm[k] = m
		} else {
			norm[k] = M{}
		}
	}
	data["items"] = norm
	return data
}

func (pn *Panel) WriteAutoUpdateState(state M, path string) error {
	if path == "" {
		path = pn.P.AutoUpdateState
	}
	return writeTextAtomic(path, string(jsonMarshalIndent(state)), 0o644)
}

func AutoUpdateLockPath() string {
	dir := "/run"
	if st, err := os.Stat(dir); err != nil || !st.IsDir() || syscall.Access(dir, 2) != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, autoUpdateLockName)
}

// AcquireAutoUpdateLock takes the flock; nil file when busy.
func AcquireAutoUpdateLock(path string) (*os.File, error) {
	if path == "" {
		path = AutoUpdateLockPath()
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, nil
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	return f, nil
}

func ReleaseAutoUpdateLock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	f.Close()
}

func AutoUpdateLockBusy(path string) bool {
	f, err := AcquireAutoUpdateLock(path)
	if err != nil {
		return false
	}
	if f == nil {
		return true
	}
	ReleaseAutoUpdateLock(f)
	return false
}

// ---------------------------------------------------------------- notifications

// RunNotify hands title/content to notify.sh in the background.
func (pn *Panel) RunNotify(title, content string) bool {
	cmd := exec.Command("bash", filepath.Join(pn.P.ScriptDir, "notify.sh"), title, content)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		pn.logf("WARNING", "发送通知失败：%v", err)
		return false
	}
	go cmd.Wait()
	return true
}

// NotifyEvent formats (and de-duplicates by key) then sends with send.
func (pn *Panel) NotifyEvent(level, subject string, lines []string, key string, send func(title, body string) bool) (string, string, bool) {
	site := notify.SiteLabel(pn.ReadEnv()["SITE_NAME"])
	title, body, ok := notify.Prepare(level, subject, lines, site, key, pn.P.NotifyState, 0)
	if !ok {
		return "", "", false
	}
	if send == nil {
		send = pn.RunNotify
	}
	send(title, body)
	return title, body, true
}

func vlabelOr(v any) string {
	s := str(v)
	if !pyTruthy(v) {
		s = "?"
	}
	return "v" + strings.TrimLeft(s, "v")
}

// FinalizePanelAutoUpdate turns a pending "started" panel upgrade into its result.
func (pn *Panel) FinalizePanelAutoUpdate(path string, now int64, send func(string, string) bool) string {
	if now == 0 {
		now = unixNow()
	}
	state := pn.ReadAutoUpdateState(path)
	items := state["items"].(M)
	item := asMap(items["panel"])
	if item == nil || item["last_result"] != "started" {
		return ""
	}
	target, okT := VersionTuple(str(item["to"]))
	current, okC := VersionTuple(PanelVersion)
	from, to := vlabelOr(item["from"]), vlabelOr(item["to"])
	startedAt := firstNumber(item["started_at"])
	if startedAt == 0 {
		startedAt = firstNumber(item["last_check"])
	}
	var result, message, level, subject string
	var lines []string
	switch {
	case okT && okC && CompareVersion(current, target) >= 0:
		result, message = "updated", "面板已升级到 v"+PanelVersion
		level, subject, lines = "ok", "管理面板已更新", []string{from + " → v" + PanelVersion, "新版本已启动，面板可以正常访问"}
	case now-startedAt > AutoUpdatePanelPending:
		result, message = "failed", fmt.Sprintf("升级到 %s 后面板仍是 v%s，可能已回滚", to, PanelVersion)
		level, subject, lines = "fail", "管理面板更新失败，已回滚", []string{from + " → " + to,
			fmt.Sprintf("升级 10 分钟后仍在运行 v%s，新版本没有启动成功", PanelVersion), "当前继续使用 v" + PanelVersion}
	default:
		return ""
	}
	item["last_result"], item["message"], item["finished_at"] = result, message, now
	items["panel"] = item
	_ = pn.WriteAutoUpdateState(state, path)
	if f, err := os.OpenFile(pn.P.AutoUpdateLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintf(f, "[%s] [panel] %s\n", time.Now().Format("2006-01-02 15:04:05"), message)
		f.Close()
	}
	if send != nil {
		pn.NotifyEvent(level, subject, lines, "", send)
	}
	return result
}

func (pn *Panel) StartupAutoUpdateHooks() {
	pn.FinalizePanelAutoUpdate("", 0, pn.RunNotify)
	if ok, msg := pn.EnsureAutoUpdateCron(); !ok {
		pn.logf("WARNING", "自动更新启动检查失败 (ensure_auto_update_cron)：%s", msg)
	}
}

func (pn *Panel) dashboardUpdatedAt() int64 {
	v := pn.ConfigValue("external-ui")
	if v == "" {
		v = "ui"
	}
	target := v
	if !filepath.IsAbs(v) {
		target = filepath.Join(pn.P.MihomoDir, v)
	}
	st, err := os.Stat(filepath.Join(target, "index.html"))
	if err != nil {
		return 0
	}
	return st.ModTime().Unix()
}

func (pn *Panel) autoUpdateStatusPayload() M {
	ok, ver := pn.MihomoAPIGet("/version", 2*time.Second)
	core := any("")
	if ok {
		if v, has := ver["version"]; has {
			core = v
		}
	}
	return M{
		"settings": pn.AutoUpdateSettings(), "state": pn.ReadAutoUpdateState(""), "running": AutoUpdateLockBusy(""),
		"timezone": ServerTimezoneInfo(time.Now()), "panel_version": PanelVersion, "core_version": core,
		"ui_updated_at": pn.dashboardUpdatedAt(), "server_time": unixNow(),
		"labels": M{"items": AutoUpdateItemLabels, "results": AutoUpdateResultLabels},
	}
}

func (pn *Panel) runAutoUpdateDryRun() (bool, any) {
	res := pn.Run([]string{pn.Exe, "auto-update", "--dry-run", "--json", "--manual"}, "", autoUpdateDryRunTimeout)
	if res.Code == 124 {
		return false, fmt.Sprintf("检查超时（%d 秒）", int(autoUpdateDryRunTimeout.Seconds()))
	}
	if res.Err != "" {
		return false, "检查无法执行：" + res.Err
	}
	var lines []string
	for _, l := range splitLines(res.Stdout) {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	var report map[string]any
	if len(lines) > 0 {
		_ = json.Unmarshal([]byte(lines[len(lines)-1]), &report)
	}
	if report == nil {
		out := strings.TrimSpace(res.Stdout + res.Stderr)
		if len(out) > 2000 {
			out = out[len(out)-2000:]
		}
		if out == "" {
			out = fmt.Sprintf("检查失败（退出码 %d）", res.Code)
		}
		return false, out
	}
	success, has := report["success"].(bool)
	if !has {
		success = res.OK
	}
	return success, report
}

func (pn *Panel) spawnAutoUpdate() (bool, string) {
	command := []string{pn.Exe, "auto-update", "--manual"}
	if _, err := exec.LookPath("systemd-run"); err == nil {
		unit := fmt.Sprintf("mihomo-auto-update-%d", unixNow())
		ok, out := pn.runArgs(20*time.Second, append([]string{"systemd-run", "--quiet", "--collect", "--unit=" + unit}, command...)...)
		if ok {
			return true, "已在后台开始更新"
		}
		pn.logf("WARNING", "systemd-run 启动自动更新失败，改用普通后台进程：%s", out)
	}
	errf, err := os.OpenFile(pn.P.AutoUpdateLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false, "无法启动后台更新：" + err.Error()
	}
	defer errf.Close()
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stderr = errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return false, "无法启动后台更新：" + err.Error()
	}
	go cmd.Wait()
	return true, "已在后台开始更新"
}
