package panel

// Online upgrade of the Go panel from GitHub Releases ("升级面板" and the
// auto-update panel item). Release format (see go/README.md「发布流程」):
//
//	mihomo-manager-linux-amd64 / mihomo-manager-linux-arm64  static binaries
//	mihomo-manager-files.tar.gz  remote-root/ and go/deploy/mihomo-manager.service of the same commit
//	SHA256SUMS                   sha256sum lines for the files above
//
// Every file is checked against the size/digest that api.github.com reports
// (asset.VerifyFile: a proxied download without a sha256 digest is refused)
// and against SHA256SUMS; the new binary must run here and print the tag's
// version. Install: remote-root files as the Python upgrade does them, the
// binary through a temp file + rename with the old one kept as
// mihomo-manager.bak. The health check then runs from the .bak binary (known
// good, not the new code) and, if /login never answers after the restart,
// puts the .bak and the file backup back and restarts.

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/anxiaoyang666/mihomo/go/internal/healthcheck"
	"github.com/anxiaoyang666/mihomo/go/internal/notify"
)

const (
	GoReleaseBinaryPrefix = "mihomo-manager-linux-"
	GoReleaseFilesAsset   = "mihomo-manager-files.tar.gz"
	GoReleaseSumsAsset    = "SHA256SUMS"
	GoReleaseUnitRel      = "go/deploy/mihomo-manager.service"
	goReleaseMaxUnpacked  = 200 << 20
	panelBackupKeep       = 3
	panelAppRel           = "remote-root/etc/mihomo/manager/app.py"
)

type releaseAsset struct{ Name, URL string }

// GoRelease is one parsed GitHub release that carries the Go panel.
type GoRelease struct {
	Version, Tag, PublishedAt, Arch string
	Binary, Files, Sums             releaseAsset
	Document                        any
}

// GoReleaseArch maps GOARCH to the asset suffix; "" when there is no build.
func GoReleaseArch(goarch string) string {
	switch goarch {
	case "amd64", "arm64":
		return goarch
	}
	return ""
}

var releaseTagRE = regexp.MustCompile(`^v(\d+\.\d+\.\d+)$`)

// ParseGoRelease reads a releases/latest document. Missing assets, a tag that
// is not vX.Y.Z, or download URLs outside this repository's release page are
// rejected.
func ParseGoRelease(document any, owner, name, arch string) (*GoRelease, string) {
	doc, ok := document.(map[string]any)
	if !ok {
		return nil, "GitHub 发布信息格式无法识别"
	}
	if pyTruthy(doc["draft"]) || pyTruthy(doc["prerelease"]) {
		return nil, "最新发布是草稿或预发布"
	}
	tag := str(doc["tag_name"])
	m := releaseTagRE.FindStringSubmatch(tag)
	if m == nil {
		if tag == "" {
			tag = "(空)"
		}
		return nil, fmt.Sprintf("发布 tag %s 不是 vX.Y.Z 格式", tag)
	}
	assets := map[string]map[string]any{}
	if list, ok := doc["assets"].([]any); ok {
		for _, a := range list {
			if am, ok := a.(map[string]any); ok && str(am["name"]) != "" {
				assets[str(am["name"])] = am
			}
		}
	}
	prefix := fmt.Sprintf("https://github.com/%s/%s/releases/download/%s/", owner, name, tag)
	pick := func(assetName string) (releaseAsset, string) {
		a, ok := assets[assetName]
		if !ok {
			return releaseAsset{}, fmt.Sprintf("发布 %s 没有 %s", tag, assetName)
		}
		u := str(a["browser_download_url"])
		if u != prefix+assetName {
			return releaseAsset{}, fmt.Sprintf("%s 的下载地址不是本仓库 %s 的发布页", assetName, tag)
		}
		return releaseAsset{Name: assetName, URL: u}, ""
	}
	rel := &GoRelease{Version: m[1], Tag: tag, PublishedAt: str(doc["published_at"]), Arch: arch, Document: document}
	var why string
	if rel.Binary, why = pick(GoReleaseBinaryPrefix + arch); why != "" {
		return nil, why
	}
	if rel.Files, why = pick(GoReleaseFilesAsset); why != "" {
		return nil, why
	}
	if rel.Sums, why = pick(GoReleaseSumsAsset); why != "" {
		return nil, why
	}
	return rel, ""
}

// readGithubAPIJSON is app.read_github_api_json: only this one api.github.com
// URL, never GH_PROXY — digests must come from GitHub itself.
func (pn *Panel) readGithubAPIJSON(u string) (any, string) {
	if !strings.HasPrefix(u, "https://api.github.com/") {
		return nil, "只接受 api.github.com"
	}
	ok, text, source := pn.ReadURLText([]string{u}, 20*time.Second, 0)
	if !ok {
		return nil, text
	}
	if source != u {
		return nil, "校验信息不是直接从 api.github.com 取得的"
	}
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return nil, "GitHub API 返回的不是 JSON"
	}
	if _, ok := v.(map[string]any); !ok {
		return nil, "GitHub API 返回格式无法识别"
	}
	return v, ""
}

// FetchGoRelease reads releases/latest of the configured panel repository.
func (pn *Panel) FetchGoRelease() (*GoRelease, string) {
	repo, _ := pn.panelRepoSettings()
	owner, name, ok := GithubRepoParts(repo)
	if !ok {
		return nil, "当前只支持 GitHub 仓库地址。"
	}
	arch := GoReleaseArch(runtime.GOARCH)
	if arch == "" {
		return nil, "本机架构 " + runtime.GOARCH + " 没有对应的 Go 版二进制"
	}
	doc, err := pn.readGithubAPIJSON(fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", owner, name))
	if doc == nil {
		return nil, "无法从 GitHub API 读取 Go 版发布信息：" + err
	}
	return ParseGoRelease(doc, owner, name, arch)
}

func (pn *Panel) goUpgradeFailedPath() string {
	return filepath.Join(pn.P.BackupDir, "go-upgrade-failed.json")
}

// GoUpgradeFailedVersion is the release that last failed and was rolled
// back; it is not retried automatically.
func (pn *Panel) GoUpgradeFailedVersion() string {
	data, err := os.ReadFile(pn.goUpgradeFailedPath())
	if err != nil {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	return str(m["version"])
}

func goUpgradeFailedMarker(version, reason string) string {
	b, _ := json.Marshal(map[string]any{"version": version, "reason": reason, "at": unixNow()})
	return string(b) + "\n"
}

func (pn *Panel) markGoUpgradeFailed(version, reason string) {
	if err := writeTextAtomic(pn.goUpgradeFailedPath(), goUpgradeFailedMarker(version, reason), 0o600); err != nil {
		pn.logf("WARNING", "无法记录 Go 版升级失败：%v", err)
	}
}

// GoUpgradeCandidate returns the release to upgrade to (nil when there is
// none) and why not. latest is the newest release version seen ("" when the
// lookup failed).
func (pn *Panel) GoUpgradeCandidate() (rel *GoRelease, latest string, reason string) {
	r, why := pn.FetchGoRelease()
	if r == nil {
		return nil, "", why
	}
	cur, _ := VersionTuple(PanelVersion)
	target, _ := VersionTuple(r.Version)
	if CompareVersion(target, cur) <= 0 {
		return nil, r.Version, fmt.Sprintf("当前 v%s 已是最新（最新发布 v%s）", PanelVersion, r.Version)
	}
	if pn.GoUpgradeFailedVersion() == r.Version {
		return nil, r.Version, fmt.Sprintf("v%s 上次升级失败并已回滚，等下一个版本", r.Version)
	}
	return r, r.Version, ""
}

// ParseSHA256Sums reads `sha256sum` output into name → lowercase hex.
func ParseSHA256Sums(text string) map[string]string {
	out := map[string]string{}
	re := regexp.MustCompile(`^([0-9a-fA-F]{64})[ \t]+\*?(\S+)$`)
	for _, line := range strings.Split(text, "\n") {
		if m := re.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			out[m[2]] = strings.ToLower(m[1])
		}
	}
	return out
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type stagedRelease struct {
	Binary, Root, Unit, Source string
}

func (pn *Panel) downloadReleaseAsset(rel *GoRelease, a releaseAsset, dir string) (string, string, error) {
	path := filepath.Join(dir, a.Name)
	ok, source := pn.DownloadFile(pn.GithubBinaryCandidateURLs(a.URL), path, 120*time.Second, 0)
	if !ok {
		return "", "", fmt.Errorf("下载 %s 失败：%s", a.Name, source)
	}
	if ok, why := VerifyCoreDownload(path, rel.Document, a.Name, source != a.URL); !ok {
		return "", "", fmt.Errorf("%s 校验失败：%s", a.Name, why)
	}
	return path, source, nil
}

// ExtractReleaseFiles unpacks mihomo-manager-files.tar.gz: regular files and
// directories only, under remote-root/ or go/deploy/mihomo-manager.service.
func ExtractReleaseFiles(tarPath, dest string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(zr)
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		parts := strings.Split(name, "/")
		bad := name == "" || strings.HasPrefix(name, "/")
		for _, p := range parts {
			if p == ".." || p == "" {
				bad = true
			}
		}
		if bad {
			return errors.New("发布包路径非法：" + h.Name)
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeDir {
			return errors.New("发布包里只能有普通文件和目录：" + h.Name)
		}
		if parts[0] != "remote-root" && name != "go" && name != "go/deploy" && name != GoReleaseUnitRel {
			return errors.New("发布包含有意外的路径：" + h.Name)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if h.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		total += h.Size
		if total > goReleaseMaxUnpacked {
			return errors.New("发布包解压后过大")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, io.LimitReader(tr, h.Size))
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}

// checkGoBinary: the new binary must start here and print the release version.
func (pn *Panel) checkGoBinary(path, version string) error {
	if err := os.Chmod(path, 0o755); err != nil {
		return err
	}
	r := pn.Run([]string{path, "version"}, "", 15*time.Second)
	if r.Err != "" {
		return fmt.Errorf("新版程序无法在本机运行：%s", r.Err)
	}
	if !r.OK {
		return fmt.Errorf("新版程序无法在本机运行（退出码 %d）：%s", r.Code, truncRunes(strings.TrimSpace(r.Stderr), 200))
	}
	if got := strings.TrimSpace(r.Stdout); got != version {
		if got == "" {
			got = "(空)"
		}
		return fmt.Errorf("新版程序报告的版本是 %s，与发布 v%s 不一致", got, version)
	}
	return nil
}

// DownloadGoRelease fetches and verifies every release file into dir.
func (pn *Panel) DownloadGoRelease(rel *GoRelease, dir string) (*stagedRelease, error) {
	sumsPath, _, err := pn.downloadReleaseAsset(rel, rel.Sums, dir)
	if err != nil {
		return nil, err
	}
	binPath, source, err := pn.downloadReleaseAsset(rel, rel.Binary, dir)
	if err != nil {
		return nil, err
	}
	filesPath, _, err := pn.downloadReleaseAsset(rel, rel.Files, dir)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(sumsPath)
	if err != nil {
		return nil, fmt.Errorf("无法读取 SHA256SUMS：%v", err)
	}
	sums := ParseSHA256Sums(string(data))
	for _, item := range []struct{ name, path string }{{rel.Binary.Name, binPath}, {rel.Files.Name, filesPath}} {
		want, ok := sums[item.name]
		if !ok {
			return nil, fmt.Errorf("SHA256SUMS 里没有 %s", item.name)
		}
		got, err := fileSHA256(item.path)
		if err != nil {
			return nil, err
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			return nil, fmt.Errorf("%s 的 sha256 与 SHA256SUMS 不一致", item.name)
		}
	}
	if err := pn.checkGoBinary(binPath, rel.Version); err != nil {
		return nil, err
	}
	root := filepath.Join(dir, "files")
	if err := ExtractReleaseFiles(filesPath, root); err != nil {
		return nil, fmt.Errorf("%s 无法解压：%v", GoReleaseFilesAsset, err)
	}
	appPath := filepath.Join(root, filepath.FromSlash(panelAppRel))
	unitPath := filepath.Join(root, filepath.FromSlash(GoReleaseUnitRel))
	for _, req := range []string{appPath, filepath.Join(root, "remote-root/usr/bin/mihomo"), unitPath, filepath.Join(root, "remote-root/etc/mihomo/manager/templates")} {
		if _, err := os.Stat(req); err != nil {
			rel, _ := filepath.Rel(root, req)
			return nil, fmt.Errorf("%s 不完整：缺少 %s", GoReleaseFilesAsset, rel)
		}
	}
	appText, _ := os.ReadFile(appPath)
	if v := ParsePanelVersion(string(appText)); v != rel.Version {
		if v == "" {
			v = "(空)"
		}
		return nil, fmt.Errorf("%s 里的面板版本 %s 与发布 v%s 不一致", GoReleaseFilesAsset, v, rel.Version)
	}
	unitText, _ := os.ReadFile(unitPath)
	if !strings.Contains("\n"+string(unitText), "\nExecStart=/usr/bin/mihomo-manager serve") {
		return nil, errors.New("发布包里的 systemd 单元不是 Go 版面板")
	}
	return &stagedRelease{Binary: binPath, Root: filepath.Join(root, "remote-root"), Unit: unitPath, Source: source}, nil
}

// ---------------------------------------------------------------- install / backup

type managedTarget struct {
	target, rel, kind string
	mode              os.FileMode
}

func (pn *Panel) panelUnitFile() string {
	return filepath.Join(pn.P.SystemdDir, "mihomo-manager.service")
}

// panelManagedTargets mirrors app.panel_managed_targets (same order and
// manifest layout, so either implementation can restore the other's backup).
func (pn *Panel) panelManagedTargets() []managedTarget {
	p := pn.P
	return []managedTarget{
		{p.ManagerDir, "etc/mihomo/manager", "dir", 0o755},
		{p.ScriptDir, "etc/mihomo/scripts", "dir", 0o755},
		{filepath.Join(p.MihomoDir, "templates"), "etc/mihomo/templates", "dir", 0o755},
		{p.CLIBin, "usr/bin/mihomo", "file", 0o755},
		{filepath.Join(p.MihomoDir, "config.example.yaml"), "etc/mihomo/config.example.yaml", "file", 0o644},
		{filepath.Join(p.SystemdDir, "mihomo.service"), "etc/systemd/system/mihomo.service", "file", 0o644},
		{pn.panelUnitFile(), "etc/systemd/system/mihomo-manager.service", "file", 0o644},
		{filepath.Join(p.SystemdDir, "force-ip-forward.service"), "etc/systemd/system/force-ip-forward.service", "file", 0o644},
		{p.LogrotateFile, "etc/logrotate.d/mihomo", "file", 0o644},
		{p.PanelBin, "usr/bin/mihomo-manager", "file", 0o755},
	}
}

func (pn *Panel) allowedTargets() []any {
	var out []any
	for _, t := range pn.panelManagedTargets() {
		out = append(out, t.target)
	}
	return out
}

// backupPanelTargets copies every managed target except the binary (that one
// is kept as mihomo-manager.bak) into BackupDir/mihomo-panel.<stamp>.
func (pn *Panel) backupPanelTargets() (string, error) {
	root := filepath.Join(pn.P.BackupDir, "mihomo-panel."+time.Now().Format("20060102150405"))
	if _, err := os.Stat(root); err == nil {
		root += "." + randHex(3)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	var manifest []M
	for _, t := range pn.panelManagedTargets() {
		if t.target == pn.P.PanelBin {
			continue
		}
		_, err := os.Stat(t.target)
		existed := err == nil
		manifest = append(manifest, M{"target": t.target, "kind": t.kind, "existed": existed})
		if !existed {
			continue
		}
		dst := filepath.Join(root, strings.TrimLeft(t.target, "/"))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return root, err
		}
		if t.kind == "dir" {
			err = healthcheck.CopyTree(t.target, dst)
		} else {
			err = healthcheck.CopyFile(t.target, dst)
		}
		if err != nil {
			return root, err
		}
	}
	data, _ := json.Marshal(manifest)
	return root, os.WriteFile(filepath.Join(root, "manifest.json"), data, 0o644)
}

func (pn *Panel) cleanupPanelBackups() {
	matches, _ := filepath.Glob(filepath.Join(pn.P.BackupDir, "mihomo-panel.*"))
	type entry struct {
		path string
		mod  time.Time
	}
	var dirs []entry
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && st.IsDir() {
			dirs = append(dirs, entry{m, st.ModTime()})
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	for i := panelBackupKeep; i < len(dirs); i++ {
		os.RemoveAll(dirs[i].path)
	}
}

// installFileAtomic copies src next to dst and renames it over dst.
func installFileAtomic(src, dst string, mode os.FileMode) error {
	return healthcheck.InstallFileAtomic(src, dst, mode)
}

func (pn *Panel) installPanelPayload(root string) error {
	excluded := map[string]bool{pn.P.EnvFile: true, pn.P.ConfigFile: true, filepath.Join(pn.P.MihomoDir, "ui"): true,
		pn.panelUnitFile(): true, pn.P.PanelBin: true}
	for _, t := range pn.panelManagedTargets() {
		if excluded[t.target] {
			continue
		}
		src := filepath.Join(root, filepath.FromSlash(t.rel))
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(t.target), 0o755); err != nil {
			return err
		}
		if t.kind == "dir" {
			if err := os.RemoveAll(t.target); err != nil {
				return err
			}
			if err := healthcheck.CopyTree(src, t.target); err != nil {
				return err
			}
			continue
		}
		if err := installFileAtomic(src, t.target, t.mode); err != nil {
			return err
		}
	}
	return nil
}

// installGoRelease keeps the running binary as bak first (bakDone reports
// whether that happened, so a rollback never restores a stale .bak), then
// installs the files, the new binary and the unit.
func (pn *Panel) installGoRelease(st *stagedRelease, bak string) (bakDone bool, err error) {
	if err := installFileAtomic(pn.P.PanelBin, bak, 0o755); err != nil {
		return false, fmt.Errorf("无法保留旧版程序 %s：%v", bak, err)
	}
	if err := pn.installPanelPayload(st.Root); err != nil {
		return true, err
	}
	if err := installFileAtomic(st.Binary, pn.P.PanelBin, 0o755); err != nil {
		return true, err
	}
	if err := installFileAtomic(st.Unit, pn.panelUnitFile(), 0o644); err != nil {
		return true, err
	}
	if ok, out := pn.runArgs(30*time.Second, "systemctl", "daemon-reload"); !ok {
		return true, errors.New("systemctl daemon-reload 失败：" + strings.TrimSpace(out))
	}
	return true, nil
}

// ---------------------------------------------------------------- restart + health check

func (pn *Panel) rollbackPlan(backupRoot, bak, version string) healthcheck.Plan {
	env := pn.ReadEnv()
	plan := healthcheck.Plan{
		"backup_root":     backupRoot,
		"allowed_targets": pn.allowedTargets(),
		"old_pid":         float64(os.Getpid()),
		"url":             pn.PanelProbeURL(env),
		"control_service": true,
		"attempts":        float64(12),
		"interval":        float64(2),
		"initial_wait":    float64(2),
		"pid_wait":        float64(25),
		"pid_interval":    0.5,
		"armed_path":      filepath.Join(pn.P.BackupDir, "panel-upgrade-health.armed"),
		"log_path":        pn.P.PanelHealthLog,
		"restore_files":   []any{map[string]any{"from": bak, "to": pn.P.PanelBin, "mode": float64(0o755)}},
		"rollback_marker": map[string]any{"path": pn.goUpgradeFailedPath(), "content": goUpgradeFailedMarker(version, "重启后没有通过健康检查")},
	}
	site := notify.SiteLabel(env["SITE_NAME"])
	if title, body, ok := notify.Prepare("fail", "管理面板更新失败，已回滚", []string{
		fmt.Sprintf("v%s → v%s", PanelVersion, version),
		"新版本重启后 /login 打不开，没有通过健康检查",
		"已换回 v" + PanelVersion,
	}, site, "", pn.P.NotifyState, 0); ok {
		plan["rollback_notify"] = []any{"bash", filepath.Join(pn.P.ScriptDir, "notify.sh"), title, body}
	}
	return plan
}

// startDetached runs args in its own session and does not wait for it.
func startDetached(args ...string) error {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// scheduleRestartWithHealthcheck writes the plan, starts the health check
// from the old binary (.bak) and restarts the service a second later.
func (pn *Panel) scheduleRestartWithHealthcheck(plan healthcheck.Plan, runner string) string {
	planPath := filepath.Join(pn.P.BackupDir, "panel-upgrade-pending.json")
	armed := str(plan["armed_path"])
	removeQuietly(armed)
	data, _ := json.MarshalIndent(plan, "", "  ")
	restart := func() { _ = pn.Detach("sh", "-c", "sleep 1; systemctl restart mihomo-manager") }
	if err := writeTextAtomic(planPath, string(data)+"\n", 0o600); err != nil {
		restart()
		return fmt.Sprintf("无法写下健康检查计划（%v）。若新版本无法打开 /login，需要手动换回 %s", err, runner)
	}
	launched := false
	if _, err := exec.LookPath("systemd-run"); err == nil {
		r := pn.Run([]string{"systemd-run", "--collect", "--unit", "mihomo-panel-health-" + randHex(4), runner, "panel-healthcheck", planPath}, "", 20*time.Second)
		launched = r.OK
		if !launched {
			pn.logf("WARNING", "systemd-run 启动健康检查失败：%s", strings.TrimSpace(r.Output()))
		}
	}
	if !launched {
		if err := pn.Detach(runner, "panel-healthcheck", planPath); err != nil {
			pn.logf("WARNING", "无法启动健康检查进程：%v", err)
			restart()
			return "健康检查进程没有启动。若新版本无法打开 /login，需要手动换回 " + runner
		}
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && !fileExists(armed) {
		time.Sleep(100 * time.Millisecond)
	}
	if !fileExists(armed) {
		pn.logf("WARNING", "健康检查没有在超时内就绪，仍将重启面板")
	}
	restart()
	return "已安排重启后的健康检查：若 /login 无法连续打开，将自动换回旧版本。"
}

// upgradePanel is the Go panel's online upgrade. notifyFailure: send a notice
// for failures before the restart (auto-update sends its own).
func (pn *Panel) upgradePanel(notifyFailure bool) (bool, string, bool) {
	rel, latest, reason := pn.GoUpgradeCandidate()
	if rel == nil {
		if latest != "" {
			return true, fmt.Sprintf("当前面板已经是最新版本。\n当前版本：v%s\n最新发布：v%s\n%s", PanelVersion, latest, reason), false
		}
		return false, reason, false
	}
	fail := func(message string) (bool, string, bool) {
		if notifyFailure {
			first := ""
			for _, l := range splitLines(message) {
				if strings.TrimSpace(l) != "" {
					first = l
					break
				}
			}
			pn.NotifyEvent("fail", "管理面板更新失败", []string{fmt.Sprintf("v%s → v%s", PanelVersion, rel.Version),
				truncRunes(first, 80), "继续使用 v" + PanelVersion}, "", pn.RunNotify)
		}
		return false, message, false
	}
	if _, err := os.Stat(pn.P.PanelBin); err != nil {
		return fail(fmt.Sprintf("没有找到 %s，当前面板不是按 Go 版方式安装的，无法在线升级。", pn.P.PanelBin))
	}
	if err := os.MkdirAll(pn.P.BackupDir, 0o755); err != nil {
		return fail(err.Error())
	}
	tmp, err := os.MkdirTemp("", "mihomo-manager-upgrade-")
	if err != nil {
		return fail(err.Error())
	}
	defer os.RemoveAll(tmp)
	st, err := pn.DownloadGoRelease(rel, tmp)
	if err != nil {
		return fail("新版本发布包校验失败，没有改动任何文件：\n" + err.Error())
	}
	backupRoot, err := pn.backupPanelTargets()
	if err != nil {
		os.RemoveAll(backupRoot)
		return fail("备份当前面板失败，没有改动任何文件：\n" + err.Error())
	}
	bak := pn.P.PanelBin + ".bak"
	plan := pn.rollbackPlan(backupRoot, bak, rel.Version)
	if bakDone, err := pn.installGoRelease(st, bak); err != nil {
		r := healthcheck.NewRunner(plan)
		r.Stderr = io.Discard
		if bakDone {
			if rerr := r.RestoreFiles(); rerr != nil {
				pn.logf("ERROR", "换回旧版程序失败：%v", rerr)
			}
		}
		if _, rerr := r.Restore(); rerr != nil {
			pn.logf("ERROR", "恢复面板文件失败：%v", rerr)
		}
		pn.runArgs(30*time.Second, "systemctl", "daemon-reload")
		pn.markGoUpgradeFailed(rel.Version, err.Error())
		return fail("面板升级失败，已自动回滚：\n" + err.Error())
	}
	pn.cleanupPanelBackups()
	note := pn.scheduleRestartWithHealthcheck(plan, bak)
	return true, fmt.Sprintf("Mihomo 面板升级完成，Web 服务将在 1 秒后重启。\n升级源：%s\n发布：%s（linux/%s）\n旧版本：v%s\n新版本：v%s\n旧版程序：%s\n备份位置：%s\n%s",
		st.Source, rel.Tag, rel.Arch, PanelVersion, rel.Version, bak, backupRoot, note), true
}
