package notify

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDedupeSequence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	send := func(level string, now float64) (string, bool) {
		_, body, ok := Prepare(level, "订阅更新失败", []string{"x"}, "站", "sub", path, now)
		return body, ok
	}
	if _, ok := send("fail", 1000); !ok {
		t.Fatal("first failure must be sent")
	}
	if _, ok := send("fail", 2000); ok {
		t.Fatal("repeat failure must be suppressed")
	}
	if body, ok := send("fail", 1000+3*Day); !ok || !strings.Contains(body, "持续失败第 4 天") {
		t.Fatalf("reminder: %v %q", ok, body)
	}
	if _, ok := send("ok", 1000+4*Day); !ok {
		t.Fatal("recovery must be sent")
	}
	if _, ok := send("ok", 1000+4*Day+1); ok {
		t.Fatal("second ok must be suppressed")
	}
}

func TestTitle(t *testing.T) {
	if got := BuildTitle("fail", "  a   b ", ""); got != "❌ "+DefaultSiteName+" · a b" {
		t.Fatalf("got %q", got)
	}
}
