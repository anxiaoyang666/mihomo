package healthcheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func setup(t *testing.T) (string, Plan) {
	dir := t.TempDir()
	target := filepath.Join(dir, "live", "app.py")
	os.MkdirAll(filepath.Dir(target), 0o755)
	os.WriteFile(target, []byte("new"), 0o644)
	backup := filepath.Join(dir, "backup")
	os.MkdirAll(filepath.Join(backup, filepath.Dir(target)), 0o755)
	os.WriteFile(filepath.Join(backup, target), []byte("old"), 0o644)
	manifest, _ := json.Marshal([]any{map[string]any{"target": target, "existed": true, "kind": "file"}})
	os.WriteFile(filepath.Join(backup, "manifest.json"), manifest, 0o644)
	return target, Plan{"backup_root": backup, "allowed_targets": []any{target}, "url": "http://x/login",
		"attempts": 3.0, "interval": 0.0, "log_path": filepath.Join(dir, "hc.log"), "control_service": true}
}

func fakeRunner(p Plan, probe func() bool) (*Runner, *[]string) {
	r := NewRunner(p)
	var calls []string
	r.Sleep = func(time.Duration) {}
	r.Probe = func(string) bool { return probe() }
	r.PidGone = func(int) bool { return true }
	r.Systemctl = func(args ...string) error { calls = append(calls, args[0]); return nil }
	return r, &calls
}

func TestHealthyKeepsNewVersion(t *testing.T) {
	target, plan := setup(t)
	r, calls := fakeRunner(plan, func() bool { return true })
	if code := r.Run(); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if data, _ := os.ReadFile(target); string(data) != "new" || len(*calls) != 0 {
		t.Fatalf("file %q calls %v", data, *calls)
	}
}

func TestUnhealthyRestoresBackup(t *testing.T) {
	target, plan := setup(t)
	n := 0
	r, calls := fakeRunner(plan, func() bool { n++; return n == 2 }) // never two in a row
	if code := r.Run(); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if data, _ := os.ReadFile(target); string(data) != "old" {
		t.Fatalf("not restored: %q", data)
	}
	if got := len(*calls); got != 3 { // stop, daemon-reload, start
		t.Fatalf("systemctl calls %v", *calls)
	}
}

func TestRestoreRefusesTargetsOutsideAllowList(t *testing.T) {
	target, plan := setup(t)
	plan["allowed_targets"] = []any{"/somewhere/else"}
	r, _ := fakeRunner(plan, func() bool { return false })
	if _, err := r.Restore(); err == nil {
		t.Fatal("restore outside allow list succeeded")
	}
	if data, _ := os.ReadFile(target); string(data) != "new" {
		t.Fatal("target was touched")
	}
}

func TestUnhealthyPutsBakBackWritesMarkerAndNotifies(t *testing.T) {
	target, plan := setup(t)
	dir := filepath.Dir(filepath.Dir(target))
	bin := filepath.Join(dir, "usr", "bin", "mihomo-manager")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, []byte("new binary"), 0o755)
	os.WriteFile(bin+".bak", []byte("old binary"), 0o755)
	marker := filepath.Join(dir, "backup-dir", "go-upgrade-failed.json")
	plan["allowed_targets"] = []any{target, bin}
	plan["restore_files"] = []any{map[string]any{"from": bin + ".bak", "to": bin, "mode": float64(0o755)}}
	plan["rollback_marker"] = map[string]any{"path": marker, "content": `{"version":"9.0.0"}`}
	plan["rollback_notify"] = []any{"bash", "/x/notify.sh", "title", "body"}
	r, calls := fakeRunner(plan, func() bool { return false })
	var order []string
	r.Systemctl = func(args ...string) error {
		order = append(order, "systemctl "+args[0])
		*calls = append(*calls, args[0])
		return nil
	}
	r.Command = func(args ...string) { order = append(order, "notify "+args[2]) }
	if code := r.Run(); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if data, _ := os.ReadFile(bin); string(data) != "old binary" {
		t.Fatalf("binary = %q", data)
	}
	if st, _ := os.Stat(bin); st.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v", st.Mode())
	}
	if data, _ := os.ReadFile(bin + ".bak"); string(data) != "old binary" {
		t.Fatal(".bak must stay for manual use")
	}
	if data, _ := os.ReadFile(marker); string(data) != `{"version":"9.0.0"}` {
		t.Fatalf("marker = %q", data)
	}
	want := "[systemctl stop systemctl daemon-reload systemctl start notify title]"
	if got := fmt.Sprint(order); got != want {
		t.Fatalf("order = %s", got)
	}
}

func TestRestoreFilesRefusesTargetsOutsideAllowList(t *testing.T) {
	_, plan := setup(t)
	evil := filepath.Join(t.TempDir(), "evil")
	os.WriteFile(evil, []byte("keep"), 0o644)
	plan["restore_files"] = []any{map[string]any{"from": "/bin/sh", "to": evil}}
	r, _ := fakeRunner(plan, func() bool { return false })
	if err := r.RestoreFiles(); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(evil); string(data) != "keep" {
		t.Fatal("target outside allow list was replaced")
	}
}
