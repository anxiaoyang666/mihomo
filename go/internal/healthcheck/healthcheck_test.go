package healthcheck

import (
	"encoding/json"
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
