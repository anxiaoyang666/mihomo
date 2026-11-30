// Package healthcheck is the Go port of manager/panel_healthcheck.py: a
// standalone probe that runs before mihomo-manager restarts into an upgraded
// panel and rolls back from the backup if /login never answers.
//
// It must not depend on the rest of the panel code at run time: a bad upgrade
// is exactly what it guards against.
package healthcheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Plan map[string]any

func LoadPlan(path string) (Plan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil || p == nil {
		return nil, errors.New("健康检查计划必须是 JSON 对象")
	}
	return p, nil
}

func (p Plan) str(key string) string {
	if s, ok := p[key].(string); ok {
		return s
	}
	return ""
}

func (p Plan) float(key string, def float64) float64 {
	switch v := p[key].(type) {
	case float64:
		return v
	case string:
		var f float64
		if _, err := fmt.Sscanf(v, "%g", &f); err == nil {
			return f
		}
	}
	return def
}

func (p Plan) flag(key string) bool {
	switch v := p[key].(type) {
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	}
	return false
}

// Runner holds the side effects so tests can replace them.
type Runner struct {
	Plan      Plan
	Sleep     func(time.Duration)
	Now       func() time.Time
	Probe     func(url string) bool
	Systemctl func(args ...string) error
	PidGone   func(pid int) bool
	// Command runs rollback_notify; nil means exec it (tests replace it).
	Command func(args ...string)
	Stderr  io.Writer
}

func NewRunner(p Plan) *Runner {
	return &Runner{
		Plan:  p,
		Sleep: time.Sleep,
		Now:   time.Now,
		Probe: ProbeOnce,
		Systemctl: func(args ...string) error {
			cmd := exec.Command("systemctl", args...)
			done := make(chan error, 1)
			if err := cmd.Start(); err != nil {
				return err
			}
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				return err
			case <-time.After(60 * time.Second):
				_ = cmd.Process.Kill()
				return errors.New("timeout")
			}
		},
		PidGone: func(pid int) bool {
			if pid <= 0 {
				return true
			}
			_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
			return err != nil
		},
		Stderr: os.Stderr,
	}
}

func (r *Runner) Log(message string) {
	text := r.Now().Format("2006-01-02 15:04:05") + " " + message
	fmt.Fprintln(r.Stderr, text)
	path := r.Plan.str("log_path")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(text + "\n")
}

func (r *Runner) WriteArm() error {
	path := r.Plan.str("armed_path")
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString("armed\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (r *Runner) waitPid(pid int) bool {
	timeout := r.Plan.float("pid_wait", 25)
	interval := r.Plan.float("pid_interval", 0.5)
	if interval < 0.05 {
		interval = 0.05
	}
	deadline := r.Now().Add(time.Duration(maxf(0, timeout) * float64(time.Second)))
	for r.Now().Before(deadline) {
		if r.PidGone(pid) {
			return true
		}
		r.Sleep(time.Duration(interval * float64(time.Second)))
	}
	return r.PidGone(pid)
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// ProbeOnce GETs url and requires HTTP 200 plus a login form in the body.
func ProbeOnce(url string) bool {
	client := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "mihomo-panel-healthcheck")
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
	return resp.StatusCode == 200 && bytes.Contains(body, []byte(`name="password"`)) && bytes.Contains(body, []byte("/login"))
}

func safeTarget(target string, allowed map[string]bool) bool {
	if !allowed[target] {
		return false
	}
	if !strings.HasPrefix(target, "/") {
		return false
	}
	for _, part := range strings.Split(target, "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

// Restore puts the manifest's targets back from backup_root.
func (r *Runner) Restore() (int, error) {
	root := r.Plan.str("backup_root")
	if st, err := os.Stat(root); root == "" || err != nil || !st.IsDir() {
		return 0, errors.New("备份目录不存在")
	}
	allowed := r.allowed()
	data, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		return 0, err
	}
	var manifest []any
	if err := json.Unmarshal(data, &manifest); err != nil {
		return 0, errors.New("备份清单格式不对")
	}
	restored := 0
	for _, raw := range manifest {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		target, _ := item["target"].(string)
		if !safeTarget(target, allowed) {
			r.Log(fmt.Sprintf("跳过不在允许列表中的恢复目标：%v", item["target"]))
			continue
		}
		backupPath := filepath.Join(root, strings.TrimLeft(target, "/"))
		if st, err := os.Lstat(target); err == nil {
			if st.IsDir() {
				if err := os.RemoveAll(target); err != nil {
					return restored, err
				}
			} else if err := os.Remove(target); err != nil {
				return restored, err
			}
		}
		if existed, _ := item["existed"].(bool); !existed {
			restored++
			continue
		}
		if parent := filepath.Dir(target); parent != "" {
			if err := os.MkdirAll(parent, 0o755); err != nil {
				return restored, err
			}
		}
		if kind, _ := item["kind"].(string); kind == "dir" {
			if err := CopyTree(backupPath, target); err != nil {
				return restored, err
			}
		} else if err := CopyFile(backupPath, target); err != nil {
			return restored, err
		}
		restored++
	}
	if restored <= 0 {
		return 0, errors.New("没有恢复任何文件")
	}
	return restored, nil
}

// RestoreFiles handles the plan's restore_files [{"from", "to", "mode"}]:
// each "to" (which must be an allowed target) is replaced atomically by a
// copy of "from". The Go self-upgrade uses it to put mihomo-manager.bak back.
func (r *Runner) RestoreFiles() error {
	list, _ := r.Plan["restore_files"].([]any)
	allowed := r.allowed()
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		from, _ := item["from"].(string)
		to, _ := item["to"].(string)
		if !safeTarget(to, allowed) || !strings.HasPrefix(from, "/") {
			r.Log(fmt.Sprintf("跳过不在允许列表中的恢复目标：%v", item["to"]))
			continue
		}
		mode := os.FileMode(0o755)
		if m, ok := item["mode"].(float64); ok && m > 0 {
			mode = os.FileMode(int(m)) & os.ModePerm
		}
		if err := InstallFileAtomic(from, to, mode); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) allowed() map[string]bool {
	allowed := map[string]bool{}
	if list, ok := r.Plan["allowed_targets"].([]any); ok {
		for _, v := range list {
			if s, ok := v.(string); ok {
				allowed[s] = true
			}
		}
	}
	return allowed
}

// writeRollbackMarker handles rollback_marker {"path", "content"}.
func (r *Runner) writeRollbackMarker() {
	m, ok := r.Plan["rollback_marker"].(map[string]any)
	if !ok {
		return
	}
	path, _ := m["path"].(string)
	content, _ := m["content"].(string)
	if !strings.HasPrefix(path, "/") || strings.Contains("/"+path+"/", "/../") {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
		tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
		if err = os.WriteFile(tmp, []byte(content), 0o600); err == nil {
			err = os.Rename(tmp, path)
		}
		if err != nil {
			os.Remove(tmp)
			r.Log(fmt.Sprintf("写回退记录失败：%v", err))
		}
	}
}

// sendRollbackNotice runs rollback_notify (a ready-made argv, usually
// notify.sh TITLE BODY) once after the rollback.
func (r *Runner) sendRollbackNotice() {
	list, ok := r.Plan["rollback_notify"].([]any)
	if !ok || len(list) == 0 {
		return
	}
	args := make([]string, 0, len(list))
	for _, v := range list {
		s, ok := v.(string)
		if !ok {
			return
		}
		args = append(args, s)
	}
	if r.Command != nil {
		r.Command(args...)
		return
	}
	cmd := exec.Command(args[0], args[1:]...)
	if err := cmd.Start(); err != nil {
		r.Log(fmt.Sprintf("发送回退通知失败：%v", err))
		return
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
	}
}

func (r *Runner) systemctl(args ...string) {
	if !r.Plan.flag("control_service") {
		return
	}
	if err := r.Systemctl(args...); err != nil {
		r.Log("systemctl " + strings.Join(args, " ") + fmt.Sprintf(" 失败：%v", err))
	}
}

// Run waits for the old pid to exit, probes the URL and rolls back on failure.
func (r *Runner) Run() int {
	oldPid := int(r.Plan.float("old_pid", 0))
	if !r.waitPid(oldPid) && r.Plan.flag("control_service") {
		r.Log("旧进程仍在，尝试重启 mihomo-manager")
		r.systemctl("restart", "mihomo-manager")
		r.waitPid(oldPid)
	}
	if initial := r.Plan.float("initial_wait", 0); initial > 0 {
		r.Sleep(time.Duration(initial * float64(time.Second)))
	}
	url := r.Plan.str("url")
	attempts := int(r.Plan.float("attempts", 0))
	if attempts == 0 {
		attempts = 12
	}
	interval := 2.0
	if _, present := r.Plan["interval"]; present && r.Plan["interval"] != nil {
		interval = r.Plan.float("interval", 2)
	}
	if attempts < 1 {
		attempts = 1
	}
	streak := 0
	for i := 0; i < attempts; i++ {
		if url != "" && r.Probe(url) {
			streak++
			if streak >= 2 {
				r.Log("/login 连续两次响应，保留新版本")
				return 0
			}
		} else {
			streak = 0
		}
		if interval > 0 {
			r.Sleep(time.Duration(interval * float64(time.Second)))
		}
	}
	r.Log("/login 未通过健康检查，开始回滚")
	r.systemctl("stop", "mihomo-manager")
	if err := r.RestoreFiles(); err != nil {
		r.Log(fmt.Sprintf("换回旧版程序失败：%v", err))
	}
	if _, err := r.Restore(); err != nil {
		r.Log(fmt.Sprintf("回滚失败：%v", err))
		return 1
	}
	r.writeRollbackMarker()
	r.systemctl("daemon-reload")
	r.systemctl("start", "mihomo-manager")
	r.Log("已回滚到升级前的备份")
	r.sendRollbackNotice()
	return 1
}

// Main implements `panel-healthcheck PLAN.json`.
func Main(args []string, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: panel-healthcheck PLAN.json")
		return 2
	}
	plan, err := LoadPlan(args[0])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	r := NewRunner(plan)
	r.Stderr = stderr
	if err := r.WriteArm(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return r.Run()
}

// CopyFile copies content and mode (shutil.copy2 without xattrs).
func CopyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	_ = os.Chmod(dst, st.Mode().Perm())
	return os.Chtimes(dst, st.ModTime(), st.ModTime())
}

// InstallFileAtomic copies src to a temp file next to dst and renames it
// over dst, so a running binary is swapped whole, never half-written.
func InstallFileAtomic(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.new")
	if err != nil {
		return err
	}
	tmp := out.Name()
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, mode)
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// CopyTree copies a directory tree; symlinks are copied as their targets'
// content would be with shutil.copytree(symlinks=False).
func CopyTree(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		return CopyFile(path, target)
	})
}
