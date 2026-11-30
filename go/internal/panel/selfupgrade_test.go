package panel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

const testRepo = "https://github.com/acme/mihomo"

func fakeBinary(version string) []byte {
	return []byte("#!/bin/sh\nif [ \"$1\" = version ]; then echo " + version + "; exit 0; fi\nexit 0\n")
}

type tarEntry struct {
	name string
	body string
	mode int64
	typ  byte
}

func makeTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: typ, Size: int64(len(e.body))}
		if typ == tar.TypeDir || typ == tar.TypeSymlink {
			h.Size = 0
			h.Linkname = e.body
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

func releaseFiles(t *testing.T, version string) []byte {
	return makeTarGz(t, []tarEntry{
		{name: "remote-root/", typ: tar.TypeDir},
		{name: "remote-root/etc/mihomo/manager/app.py", body: "PANEL_VERSION = \"" + version + "\"\n"},
		{name: "remote-root/etc/mihomo/manager/templates/index.html", body: "<form>new " + version + "</form>"},
		{name: "remote-root/etc/mihomo/scripts/notify.sh", body: "echo \"$1|$2\" >> \"$(dirname \"$0\")/../notices.log\"\n", mode: 0o755},
		{name: "remote-root/usr/bin/mihomo", body: "#!/bin/sh\necho cli " + version + "\n", mode: 0o755},
		{name: "remote-root/etc/systemd/system/mihomo-manager.service", body: "ExecStart=/usr/bin/python3 /etc/mihomo/manager/app.py\n"},
		{name: GoReleaseUnitRel, body: "[Service]\nExecStart=/usr/bin/mihomo-manager serve\n"},
	})
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeRelease serves releases/latest and the three assets of one tag.
type fakeRelease struct {
	tag      string
	files    map[string][]byte // asset name → bytes
	digests  bool              // put sha256 digests into the API document
	sums     string            // override SHA256SUMS text
	directOK bool              // github.com direct downloads work
	hits     []string
}

func newFakeRelease(t *testing.T, version string) *fakeRelease {
	bin := fakeBinary(version)
	files := releaseFiles(t, version)
	f := &fakeRelease{tag: "v" + version, digests: true, directOK: true, files: map[string][]byte{
		GoReleaseBinaryPrefix + GoReleaseArch(goarchForTest()): bin,
		GoReleaseFilesAsset: files,
	}}
	return f
}

func goarchForTest() string { return GoReleaseArch(runtime.GOARCH) }

func (f *fakeRelease) sumsText() string {
	if f.sums != "" {
		return f.sums
	}
	var names []string
	for name := range f.files {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s  %s\n", sha(f.files[name]), name)
	}
	return b.String()
}

func (f *fakeRelease) document() map[string]any {
	all := map[string][]byte{GoReleaseSumsAsset: []byte(f.sumsText())}
	for k, v := range f.files {
		all[k] = v
	}
	var assets []any
	for name, data := range all {
		a := map[string]any{"name": name, "size": len(data),
			"browser_download_url": testRepo + "/releases/download/" + f.tag + "/" + name}
		if f.digests {
			a["digest"] = "sha256:" + sha(data)
		}
		assets = append(assets, a)
	}
	return map[string]any{"tag_name": f.tag, "published_at": "2026-11-01T00:00:00Z", "assets": assets}
}

func (f *fakeRelease) transport() roundTripFunc {
	return func(u string) (int, string) {
		f.hits = append(f.hits, u)
		if u == "https://api.github.com/repos/acme/mihomo/releases/latest" {
			b, _ := json.Marshal(f.document())
			return 200, string(b)
		}
		direct := strings.HasPrefix(u, testRepo+"/releases/download/")
		if direct && !f.directOK {
			return 502, "bad gateway"
		}
		name := u[strings.LastIndex(u, "/")+1:]
		if name == GoReleaseSumsAsset {
			return 200, f.sumsText()
		}
		if data, ok := f.files[name]; ok {
			return 200, string(data)
		}
		return 404, "not found"
	}
}

// upgradeEnv is a Go panel installed under a temp sysroot.
type upgradeEnv struct {
	pn       *Panel
	rel      *fakeRelease
	detached [][]string
	ran      [][]string
}

func newUpgradeEnv(t *testing.T, newVersion string) *upgradeEnv {
	t.Helper()
	pn := testPanel(t)
	root := filepath.Join(pn.P.MihomoDir, "sysroot")
	pn.P.PanelBin = filepath.Join(root, "usr/bin/mihomo-manager")
	pn.P.CLIBin = filepath.Join(root, "usr/bin/mihomo")
	pn.P.SystemdDir = filepath.Join(root, "etc/systemd/system")
	pn.P.LogrotateFile = filepath.Join(root, "etc/logrotate.d/mihomo")
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{filepath.Dir(pn.P.PanelBin), pn.P.SystemdDir, filepath.Join(pn.P.ManagerDir, "templates"), pn.P.ScriptDir} {
		must(os.MkdirAll(d, 0o755))
	}
	must(os.WriteFile(pn.P.PanelBin, fakeBinary(PanelVersion), 0o755))
	must(os.WriteFile(pn.P.CLIBin, []byte("old cli"), 0o755))
	must(os.WriteFile(filepath.Join(pn.P.SystemdDir, "mihomo-manager.service"), []byte("ExecStart=/usr/bin/mihomo-manager serve\n# old\n"), 0o644))
	must(os.WriteFile(filepath.Join(pn.P.ManagerDir, "templates/index.html"), []byte("<form>old</form>"), 0o644))
	must(os.WriteFile(filepath.Join(pn.P.ScriptDir, "notify.sh"), []byte("echo \"$1|$2\" >> \"$(dirname \"$0\")/../notices.log\"\n"), 0o755))
	must(os.WriteFile(pn.P.EnvFile, []byte("MIHOMO_PANEL_REPO_URL="+testRepo+"\nWEB_PORT=17838\n"), 0o600))
	e := &upgradeEnv{pn: pn, rel: newFakeRelease(t, newVersion)}
	pn.HTTP.Transport = e.rel.transport()
	pn.Run = func(args []string, stdin string, timeout time.Duration) Result {
		e.ran = append(e.ran, args)
		if args[0] == "systemctl" {
			return Result{OK: true}
		}
		if strings.HasSuffix(args[0], "systemd-run") || args[0] == "systemd-run" {
			return Result{Code: 1, Stderr: "no systemd in tests"}
		}
		return DefaultRunner(args, stdin, timeout)
	}
	pn.Detach = func(args ...string) error {
		e.detached = append(e.detached, args)
		if len(args) == 3 && args[1] == "panel-healthcheck" {
			os.WriteFile(filepath.Join(pn.P.BackupDir, "panel-upgrade-health.armed"), []byte("armed\n"), 0o600)
		}
		return nil
	}
	return e
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParseGoRelease(t *testing.T) {
	f := newFakeRelease(t, "0.2.0")
	doc := f.document()
	rel, why := ParseGoRelease(any(doc), "acme", "mihomo", goarchForTest())
	if rel == nil || rel.Version != "0.2.0" || rel.Tag != "v0.2.0" || !strings.HasSuffix(rel.Binary.URL, "/v0.2.0/mihomo-manager-linux-"+goarchForTest()) {
		t.Fatalf("rel=%+v why=%s", rel, why)
	}
	cases := map[string]func(m map[string]any){
		"预发布":       func(m map[string]any) { m["prerelease"] = true },
		"不是 vX.Y.Z": func(m map[string]any) { m["tag_name"] = "v0.2.0-rc1" },
		"没有 SHA256SUMS": func(m map[string]any) {
			var keep []any
			for _, a := range m["assets"].([]any) {
				if a.(map[string]any)["name"] != GoReleaseSumsAsset {
					keep = append(keep, a)
				}
			}
			m["assets"] = keep
		},
		"不是本仓库": func(m map[string]any) {
			for _, a := range m["assets"].([]any) {
				a.(map[string]any)["browser_download_url"] = "https://evil.example/x"
			}
		},
	}
	for want, mutate := range cases {
		d := f.document()
		mutate(d)
		if rel, why := ParseGoRelease(any(d), "acme", "mihomo", goarchForTest()); rel != nil || !strings.Contains(why, want) {
			t.Errorf("%s: rel=%v why=%q", want, rel, why)
		}
	}
	if rel, _ := ParseGoRelease(any(doc), "acme", "mihomo", "riscv64"); rel != nil {
		t.Error("missing arch accepted")
	}
}

func TestParseSHA256Sums(t *testing.T) {
	h := strings.Repeat("a", 64)
	got := ParseSHA256Sums(h + "  one\n" + strings.ToUpper(h) + " *two\nbad line\n")
	if got["one"] != h || got["two"] != h || len(got) != 2 {
		t.Fatalf("%v", got)
	}
}

func downloadErr(t *testing.T, e *upgradeEnv) error {
	t.Helper()
	rel, _, why := e.pn.GoUpgradeCandidate()
	if rel == nil {
		t.Fatalf("no candidate: %s", why)
	}
	_, err := e.pn.DownloadGoRelease(rel, t.TempDir())
	return err
}

func TestDownloadGoReleaseVerification(t *testing.T) {
	bin := GoReleaseBinaryPrefix + goarchForTest()
	t.Run("ok", func(t *testing.T) {
		if err := downloadErr(t, newUpgradeEnv(t, "0.2.0")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("digest mismatch", func(t *testing.T) {
		e := newUpgradeEnv(t, "0.2.0")
		doc := e.rel.document()
		e.pn.HTTP.Transport = roundTripFunc(func(u string) (int, string) {
			if strings.Contains(u, "/releases/latest") {
				b, _ := json.Marshal(doc)
				return 200, string(b)
			}
			if strings.HasSuffix(u, "/"+bin) {
				return 200, string(fakeBinary("0.2.0")) + "# tampered\n"
			}
			return e.rel.transport()(u)
		})
		if err := downloadErr(t, e); err == nil || !strings.Contains(err.Error(), "校验失败") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("SHA256SUMS mismatch without API digest", func(t *testing.T) {
		e := newUpgradeEnv(t, "0.2.0")
		e.rel.digests = false
		e.rel.sums = strings.Repeat("0", 64) + "  " + bin + "\n" + sha(e.rel.files[GoReleaseFilesAsset]) + "  " + GoReleaseFilesAsset + "\n"
		if err := downloadErr(t, e); err == nil || !strings.Contains(err.Error(), "SHA256SUMS 不一致") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing from SHA256SUMS", func(t *testing.T) {
		e := newUpgradeEnv(t, "0.2.0")
		e.rel.sums = sha(e.rel.files[bin]) + "  " + bin + "\n"
		if err := downloadErr(t, e); err == nil || !strings.Contains(err.Error(), "SHA256SUMS 里没有") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("proxy without digest is refused", func(t *testing.T) {
		e := newUpgradeEnv(t, "0.2.0")
		os.WriteFile(e.pn.P.EnvFile, []byte("MIHOMO_PANEL_REPO_URL="+testRepo+"\nGH_PROXY=https://proxy.example/\nGH_PROXY_BINARIES=true\n"), 0o600)
		e.rel.digests = false
		e.rel.directOK = false
		if err := downloadErr(t, e); err == nil || !strings.Contains(err.Error(), "代理") {
			t.Fatalf("err = %v", err)
		}
		if !strings.HasPrefix(e.rel.hits[len(e.rel.hits)-1], "https://proxy.example/https://github.com/") {
			t.Fatalf("proxy not tried: %v", e.rel.hits)
		}
	})
	t.Run("proxy with digest is accepted", func(t *testing.T) {
		e := newUpgradeEnv(t, "0.2.0")
		os.WriteFile(e.pn.P.EnvFile, []byte("MIHOMO_PANEL_REPO_URL="+testRepo+"\nGH_PROXY=https://proxy.example/\nGH_PROXY_BINARIES=true\n"), 0o600)
		e.rel.directOK = false
		if err := downloadErr(t, e); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("binary reports another version", func(t *testing.T) {
		e := newUpgradeEnv(t, "0.2.0")
		e.rel.files[bin] = fakeBinary("0.1.0")
		if err := downloadErr(t, e); err == nil || !strings.Contains(err.Error(), "报告的版本是 0.1.0") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("files of another version", func(t *testing.T) {
		e := newUpgradeEnv(t, "0.2.0")
		e.rel.files[GoReleaseFilesAsset] = releaseFiles(t, "0.1.99")
		if err := downloadErr(t, e); err == nil || !strings.Contains(err.Error(), "面板版本 0.1.99") {
			t.Fatalf("err = %v", err)
		}
	})
	for name, entries := range map[string][]tarEntry{
		"symlink":   {{name: "remote-root/x", body: "/etc/passwd", typ: tar.TypeSymlink}},
		"dotdot":    {{name: "remote-root/../../evil", body: "x"}},
		"outside":   {{name: "etc/evil", body: "x"}},
		"absolute":  {{name: "/remote-root/x", body: "x"}},
		"hardlink":  {{name: "remote-root/x", body: "remote-root/y", typ: tar.TypeLink}},
		"go/ other": {{name: "go/internal/x.go", body: "x"}},
	} {
		t.Run("tar "+name, func(t *testing.T) {
			e := newUpgradeEnv(t, "0.2.0")
			e.rel.files[GoReleaseFilesAsset] = makeTarGz(t, entries)
			if err := downloadErr(t, e); err == nil || !strings.Contains(err.Error(), "无法解压") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestGoUpgradeCandidate(t *testing.T) {
	e := newUpgradeEnv(t, PanelVersion)
	if rel, latest, why := e.pn.GoUpgradeCandidate(); rel != nil || latest != PanelVersion || !strings.Contains(why, "已是最新") {
		t.Fatalf("%v %q %q", rel, latest, why)
	}
	e = newUpgradeEnv(t, "9.0.0")
	e.pn.markGoUpgradeFailed("9.0.0", "boom")
	if rel, _, why := e.pn.GoUpgradeCandidate(); rel != nil || !strings.Contains(why, "上次升级失败") {
		t.Fatalf("%v %q", rel, why)
	}
	e.rel.tag = "v9.0.1"
	if rel, _, _ := e.pn.GoUpgradeCandidate(); rel == nil || rel.Version != "9.0.1" {
		t.Fatalf("newer release after a failure must be offered: %v", rel)
	}
}

func TestUpgradePanelInstallsAtomicallyKeepsBakAndArmsHealthcheck(t *testing.T) {
	e := newUpgradeEnv(t, "9.0.0")
	pn := e.pn
	envBefore := readFile(t, pn.P.EnvFile)
	ok, msg, reload := pn.UpgradePanel()
	if !ok || !reload {
		t.Fatalf("upgrade failed: %s", msg)
	}
	if out := DefaultRunner([]string{pn.P.PanelBin, "version"}, "", 5*time.Second).Stdout; strings.TrimSpace(out) != "9.0.0" {
		t.Fatalf("installed binary reports %q", out)
	}
	if out := DefaultRunner([]string{pn.P.PanelBin + ".bak", "version"}, "", 5*time.Second).Stdout; strings.TrimSpace(out) != PanelVersion {
		t.Fatalf(".bak reports %q", out)
	}
	if got := readFile(t, filepath.Join(pn.P.SystemdDir, "mihomo-manager.service")); !strings.Contains(got, "ExecStart=/usr/bin/mihomo-manager serve") || strings.Contains(got, "python3") {
		t.Fatalf("unit = %q", got)
	}
	if got := readFile(t, filepath.Join(pn.P.ManagerDir, "templates/index.html")); !strings.Contains(got, "new 9.0.0") {
		t.Fatalf("templates not updated: %q", got)
	}
	if got := readFile(t, pn.P.CLIBin); !strings.Contains(got, "cli 9.0.0") {
		t.Fatalf("cli = %q", got)
	}
	if readFile(t, pn.P.EnvFile) != envBefore {
		t.Fatal(".env must not change")
	}
	// no temp files left next to the binary
	entries, _ := os.ReadDir(filepath.Dir(pn.P.PanelBin))
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), ".new") {
			t.Fatalf("temp file left: %s", en.Name())
		}
	}
	// health check runs from the old binary, then the delayed restart
	if len(e.detached) != 2 || e.detached[0][0] != pn.P.PanelBin+".bak" || e.detached[0][1] != "panel-healthcheck" || e.detached[1][0] != "sh" {
		t.Fatalf("detached = %v", e.detached)
	}
	var plan map[string]any
	json.Unmarshal([]byte(readFile(t, e.detached[0][2])), &plan)
	rf := plan["restore_files"].([]any)[0].(map[string]any)
	if rf["from"] != pn.P.PanelBin+".bak" || rf["to"] != pn.P.PanelBin || plan["url"] != "http://127.0.0.1:17838/login" {
		t.Fatalf("plan = %v", plan)
	}
	if _, ok := plan["rollback_notify"]; !ok {
		t.Fatal("plan has no rollback notice")
	}
	var manifest []map[string]any
	json.Unmarshal([]byte(readFile(t, filepath.Join(str(plan["backup_root"]), "manifest.json"))), &manifest)
	for _, m := range manifest {
		if m["target"] == pn.P.PanelBin {
			t.Fatal("binary belongs in .bak, not the file backup")
		}
	}
}

func TestUpgradePanelRollsBackWhenInstallFails(t *testing.T) {
	e := newUpgradeEnv(t, "9.0.0")
	pn := e.pn
	// systemctl daemon-reload fails after everything is copied
	run := pn.Run
	pn.Run = func(args []string, stdin string, timeout time.Duration) Result {
		if len(args) == 2 && args[0] == "systemctl" && args[1] == "daemon-reload" {
			return Result{Code: 1, Stderr: "boom"}
		}
		return run(args, stdin, timeout)
	}
	ok, msg, reload := pn.UpgradePanel()
	if ok || reload || !strings.Contains(msg, "已自动回滚") {
		t.Fatalf("ok=%v msg=%s", ok, msg)
	}
	if out := DefaultRunner([]string{pn.P.PanelBin, "version"}, "", 5*time.Second).Stdout; strings.TrimSpace(out) != PanelVersion {
		t.Fatalf("binary not rolled back: %q", out)
	}
	if got := readFile(t, filepath.Join(pn.P.ManagerDir, "templates/index.html")); got != "<form>old</form>" {
		t.Fatalf("templates not rolled back: %q", got)
	}
	if got := readFile(t, filepath.Join(pn.P.SystemdDir, "mihomo-manager.service")); !strings.Contains(got, "# old") {
		t.Fatalf("unit not rolled back: %q", got)
	}
	if pn.GoUpgradeFailedVersion() != "9.0.0" {
		t.Fatal("failed version not recorded")
	}
	if len(e.detached) != 0 {
		t.Fatalf("nothing should restart: %v", e.detached)
	}
	// failure notice through notify.sh (restored copy)
	notices := filepath.Join(pn.P.MihomoDir, "notices.log")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !fileExists(notices) {
		time.Sleep(20 * time.Millisecond)
	}
	if got, _ := os.ReadFile(notices); !strings.Contains(string(got), "管理面板更新失败") {
		t.Fatalf("notice = %q", got)
	}
}

func TestUpgradePanelVerifyFailureTouchesNothing(t *testing.T) {
	e := newUpgradeEnv(t, "9.0.0")
	e.rel.files[GoReleaseBinaryPrefix+goarchForTest()] = fakeBinary("1.0.0")
	before := readFile(t, e.pn.P.PanelBin)
	ok, msg, _ := e.pn.upgradePanel(false)
	if ok || !strings.Contains(msg, "没有改动任何文件") {
		t.Fatalf("ok=%v msg=%s", ok, msg)
	}
	if readFile(t, e.pn.P.PanelBin) != before || fileExists(e.pn.P.PanelBin+".bak") {
		t.Fatal("files changed")
	}
	if e.pn.GoUpgradeFailedVersion() != "" {
		t.Fatal("a download/verify failure must be retried next time")
	}
}

func TestPanelUpgradeStateFromReleases(t *testing.T) {
	e := newUpgradeEnv(t, "9.0.0")
	st := e.pn.panelUpgradeState()
	if st["update_available"] != true || st["latest_version"] != "9.0.0" || st["online_upgrade_supported"] != true {
		t.Fatalf("%v", st)
	}
}
