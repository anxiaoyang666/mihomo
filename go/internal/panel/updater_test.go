package panel

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeCore struct {
	installed string // version the "running" binary reports
	healthy   bool   // health of the new version
	restarts  int
	notices   []string
}

// newFakeRuntime wires an UpdateRuntime to fakes: core binaries are text
// files "VERSION=vX.Y.Z" and `-v` prints that version.
func newFakeRuntime(t *testing.T, current, release string, published time.Time, newHealthy bool) (*UpdateRuntime, *fakeCore) {
	t.Helper()
	pn := testPanel(t)
	dir := pn.P.MihomoDir
	os.WriteFile(pn.P.ConfigFile, []byte("mixed-port: 7890\ndns:\n  enable: true\n  listen: 0.0.0.0:1053\nexternal-ui: ui\n"), 0o644)
	os.WriteFile(pn.P.EnvFile, []byte("AUTO_UPDATE_ENABLED=true\n"), 0o600)
	coreBin := filepath.Join(dir, "mihomo-core")
	os.WriteFile(coreBin, []byte("VERSION="+current), 0o755)
	fc := &fakeCore{installed: current, healthy: true}
	rt := NewUpdateRuntime(pn)
	rt.CoreBin = coreBin
	rt.LockPath = filepath.Join(dir, "lock")
	nowT := float64(published.Add(10 * 24 * time.Hour).Unix())
	rt.Now = func() float64 { return nowT }
	rt.Sleep = func(time.Duration) { nowT += 2 }
	rt.Machine = func() string { return "x86_64" }
	rt.Echo = func(string) {}
	rt.Run = func(args []string, timeout time.Duration) (int, string) {
		switch {
		case len(args) == 2 && args[1] == "-v":
			data, err := os.ReadFile(args[0])
			if err != nil {
				return 127, err.Error()
			}
			return 0, "Mihomo Meta " + strings.TrimPrefix(string(data), "VERSION=") + " linux amd64"
		case len(args) > 1 && args[1] == "-t":
			return 0, "ok"
		case args[0] == "systemctl" && args[1] == "restart":
			fc.restarts++
			data, _ := os.ReadFile(coreBin)
			fc.installed = strings.TrimPrefix(string(data), "VERSION=")
			return 0, ""
		}
		return 127, "unexpected " + strings.Join(args, " ")
	}
	releases, _ := json.Marshal([]any{map[string]any{"tag_name": release, "published_at": published.UTC().Format(time.RFC3339)}})
	rt.FetchText = func(urls []string, timeout time.Duration) (bool, string, string) {
		if strings.Contains(urls[0], "/releases?") {
			return true, string(releases), urls[0]
		}
		return false, "not found", ""
	}
	rt.Download = func(urls []string, output string) (bool, string) {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Write([]byte("VERSION=" + release))
		zw.Close()
		os.WriteFile(output, buf.Bytes(), 0o644)
		return true, urls[0]
	}
	rt.ServiceActive = func(string) bool { return true }
	rt.ControllerVer = func() string { return fc.installed }
	rt.DNSProbe = func(host string, port int, name string) (bool, string) {
		if fc.installed == release && !newHealthy {
			return false, "DNS 失败"
		}
		return true, "ok"
	}
	rt.ListeningPorts = func() map[int]bool { return map[int]bool{7890: true} }
	rt.Notify = func(title, content string) bool { fc.notices = append(fc.notices, title+"|"+content); return true }
	rt.ControllerReq = func(method, path string, timeout time.Duration) (int, string) { return 0, "no controller" }
	return rt, fc
}

func TestCoreUpdateSuccess(t *testing.T) {
	rt, fc := newFakeRuntime(t, "v1.19.9", "v1.19.10", time.Now().Add(-10*24*time.Hour), true)
	report := rt.RunUpdates(false, "core")
	item := report["items"].([]any)[0].(M)
	if item["result"] != "updated" || report["success"] != true {
		t.Fatalf("report = %v", item)
	}
	data, _ := os.ReadFile(rt.CoreBin)
	if string(data) != "VERSION=v1.19.10" || fc.restarts != 1 {
		t.Fatalf("core = %q restarts = %d", data, fc.restarts)
	}
	backups, _ := filepath.Glob(filepath.Join(rt.BackupDir, "mihomo-core.v1.19.9.*"))
	if len(backups) != 1 {
		t.Fatalf("backups = %v", backups)
	}
	if len(fc.notices) != 1 || !strings.Contains(fc.notices[0], "mihomo 内核已更新") || !strings.Contains(fc.notices[0], "v1.19.9 → v1.19.10") {
		t.Fatalf("notices = %v", fc.notices)
	}
	state := rt.Panel.ReadAutoUpdateState(rt.StateFile)
	core := state["items"].(M)["core"].(map[string]any)
	if core["last_result"] != "updated" || core["latest_eligible"] != "v1.19.10" {
		t.Fatalf("state = %v", core)
	}
}

func TestCoreUpdateRollsBackOnFailedHealthCheck(t *testing.T) {
	rt, fc := newFakeRuntime(t, "v1.19.9", "v1.19.10", time.Now().Add(-10*24*time.Hour), false)
	report := rt.RunUpdates(false, "")
	items := report["items"].([]any)
	var core, panelItem M
	for _, it := range items {
		switch it.(M)["item"] {
		case "core":
			core = it.(M)
		case "panel":
			panelItem = it.(M)
		}
	}
	if core["result"] != "rolled_back" || report["success"] != false {
		t.Fatalf("core = %v", core)
	}
	if !strings.Contains(core["message"].(string), "回滚后检查通过") {
		t.Fatalf("message = %v", core["message"])
	}
	data, _ := os.ReadFile(rt.CoreBin)
	if string(data) != "VERSION=v1.19.9" || fc.restarts != 2 {
		t.Fatalf("core = %q restarts = %d", data, fc.restarts)
	}
	if panelItem["result"] != "skipped" || !strings.Contains(panelItem["message"].(string), "已回滚") {
		t.Fatalf("panel = %v", panelItem)
	}
	found := false
	for _, n := range fc.notices {
		if strings.Contains(n, "更新失败，已回滚") && strings.Contains(n, "DNS 无法解析") {
			found = true
		}
	}
	if !found {
		t.Fatalf("notices = %v", fc.notices)
	}
}

func TestCoreUpdateRespectsMinAgeAndNoDowngrade(t *testing.T) {
	rt, _ := newFakeRuntime(t, "v1.19.9", "v1.19.10", time.Now(), true)
	rt.Now = func() float64 { return float64(time.Now().Unix()) } // released just now, min age 3 days
	r := rt.updateCore(rt.Panel.AutoUpdateSettings(), false)
	if r["result"] != "up_to_date" || !strings.Contains(r["message"].(string), "不足 3 天") {
		t.Fatalf("report = %v", r)
	}
	rt2, _ := newFakeRuntime(t, "v1.20.0", "v1.19.10", time.Now().Add(-30*24*time.Hour), true)
	r = rt2.updateCore(rt2.Panel.AutoUpdateSettings(), false)
	if r["result"] != "up_to_date" || !strings.Contains(r["message"].(string), "不降级") {
		t.Fatalf("report = %v", r)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	rt, fc := newFakeRuntime(t, "v1.19.9", "v1.19.10", time.Now().Add(-10*24*time.Hour), true)
	report := rt.RunUpdates(true, "core")
	item := report["items"].([]any)[0].(M)
	if item["result"] != "available" || fc.restarts != 0 || len(fc.notices) != 0 {
		t.Fatalf("item = %v restarts=%d", item, fc.restarts)
	}
	data, _ := os.ReadFile(rt.CoreBin)
	if string(data) != "VERSION=v1.19.9" {
		t.Fatal("dry run replaced the core")
	}
}

func TestUIUpdateRestoresOnFailure(t *testing.T) {
	rt, _ := newFakeRuntime(t, "v1.19.9", "v1.19.10", time.Now().Add(-10*24*time.Hour), true)
	ui := filepath.Join(rt.MihomoDir, "ui")
	os.MkdirAll(ui, 0o755)
	os.WriteFile(filepath.Join(ui, "index.html"), []byte("old"), 0o644)
	rt.ControllerReq = func(method, path string, timeout time.Duration) (int, string) {
		os.RemoveAll(ui) // the controller wiped the dir then failed
		return 500, "boom"
	}
	r := rt.updateUI(rt.Panel.AutoUpdateSettings(), rt.Panel.ReadAutoUpdateState(rt.StateFile), false)
	if r["result"] != "rolled_back" {
		t.Fatalf("report = %v", r)
	}
	if data, _ := os.ReadFile(filepath.Join(ui, "index.html")); string(data) != "old" {
		t.Fatalf("ui not restored: %q", data)
	}
	// success path then not_due
	rt.ControllerReq = func(method, path string, timeout time.Duration) (int, string) { return 200, "" }
	state := rt.Panel.ReadAutoUpdateState(rt.StateFile)
	r = rt.updateUI(rt.Panel.AutoUpdateSettings(), state, false)
	if r["result"] != "updated" {
		t.Fatalf("report = %v", r)
	}
	rt.record(state, r, false)
	if r = rt.updateUI(rt.Panel.AutoUpdateSettings(), state, false); r["result"] != "not_due" {
		t.Fatalf("report = %v", r)
	}
}

func TestPanelItemFromGoReleases(t *testing.T) {
	rt, fc := newFakeRuntime(t, "v1.19.9", "v1.19.10", time.Now(), true)
	os.WriteFile(rt.Panel.P.EnvFile, []byte("AUTO_UPDATE_PANEL_MIN_AGE_DAYS=2\n"), 0o600)
	published := time.Unix(int64(rt.Now()), 0).Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	rel := &GoRelease{Version: "9.9.9", Tag: "v9.9.9", PublishedAt: published}
	rt.GoRelease = func() (*GoRelease, string, string) { return rel, "9.9.9", "" }
	calls := 0
	rt.UpgradePanel = func() (bool, string, bool) { calls++; return true, "ok", true }
	s := rt.Panel.AutoUpdateSettings()
	if r := rt.runPanelUpgrade(rt.Panel.ReadAutoUpdateState(rt.StateFile), s); r["result"] != "skipped" || !strings.Contains(r["message"].(string), "不足 2 天") || calls != 0 {
		t.Fatalf("too new: %v", r)
	}
	s.PanelMinAgeDays = 0
	if r := rt.runPanelUpgrade(rt.Panel.ReadAutoUpdateState(rt.StateFile), s); r["result"] != "started" || r["to"] != "9.9.9" || calls != 1 {
		t.Fatalf("started: %v", r)
	}
	rt.GoRelease = func() (*GoRelease, string, string) { return nil, PanelVersion, "已是最新" }
	if r := rt.checkPanel(s); r["result"] != "up_to_date" {
		t.Fatalf("up to date: %v", r)
	}
	rt.GoRelease = func() (*GoRelease, string, string) { return nil, "", "HTTP Error 404: Not Found" }
	r := rt.checkPanel(s)
	if r["result"] != "skipped" || !strings.Contains(r["message"].(string), "404") {
		t.Fatalf("lookup failed: %v", r)
	}
	rt.notifyResult(r)
	rt.GoRelease = func() (*GoRelease, string, string) { return rel, "9.9.9", "" }
	rt.UpgradePanel = func() (bool, string, bool) {
		return false, "新版本发布包校验失败，没有改动任何文件：\nboom", false
	}
	r = rt.runPanelUpgrade(rt.Panel.ReadAutoUpdateState(rt.StateFile), s)
	if r["result"] != "failed" {
		t.Fatalf("failed: %v", r)
	}
	rt.notifyResult(r)
	if len(fc.notices) != 1 {
		t.Fatalf("only the failure notifies: %v", fc.notices)
	}
}

func TestAutoUpdateMainLockAndDisabled(t *testing.T) {
	pn := testPanel(t)
	os.WriteFile(pn.P.EnvFile, []byte("AUTO_UPDATE_ENABLED=false\n"), 0o600)
	var out, errb bytes.Buffer
	if code := AutoUpdateMain(pn, []string{"--json"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "自动更新已关闭") {
		t.Fatalf("code=%d out=%s", code, out.String())
	}
	lockPath := filepath.Join(t.TempDir(), "lock")
	held, err := AcquireAutoUpdateLock(lockPath)
	if err != nil || held == nil {
		t.Fatal("could not take lock", err)
	}
	defer ReleaseAutoUpdateLock(held)
	if !AutoUpdateLockBusy(lockPath) {
		t.Fatal("lock should be busy")
	}
	if code := AutoUpdateMain(pn, []string{"--only", "nope"}, &out, &errb); code != 2 {
		t.Fatalf("bad --only exit %d", code)
	}
}

func TestReadHealthTargets(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("mixed-port: 7890\ndns:\n  enable: true\n  listen: '[::]:1053'\nlisteners:\n  - {name: a, port: 10001}\n  - name: b\n    port: '10002'\n"), 0o644)
	tg := ReadHealthTargets(p)
	h, port := tg.dnsHostPort()
	if h != "127.0.0.1" || port != 1053 || fmt.Sprint(sortedInts(tg.Ports)) != "[7890 10001 10002]" {
		t.Fatalf("targets = %v %v %v", h, port, tg.Ports)
	}
	os.WriteFile(p, []byte("dns:\n  enable: false\n"), 0o644)
	if tg := ReadHealthTargets(p); tg.DNS != nil || len(tg.Ports) != 0 {
		t.Fatalf("targets = %+v", tg)
	}
}

func TestDecompressCoreRejectsCorrupt(t *testing.T) {
	dir := t.TempDir()
	gz := filepath.Join(dir, "a.gz")
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte("binary"))
	zw.Close()
	data := buf.Bytes()
	os.WriteFile(gz, data[:len(data)-3], 0o644)
	if err := DecompressCore(gz, filepath.Join(dir, "out")); err == nil {
		t.Fatal("truncated gzip accepted")
	}
	os.WriteFile(gz, data, 0o644)
	if err := DecompressCore(gz, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
}
