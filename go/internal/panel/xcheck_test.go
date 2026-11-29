package panel

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestEmitForPython prints a Go hash and Go cookie for an external check
// (only when XCHECK_OUT is set).
func TestEmitForPython(t *testing.T) {
	out := os.Getenv("XCHECK_OUT")
	if out == "" {
		t.Skip("XCHECK_OUT not set")
	}
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	c, err := EncodeSession("golden-secret-key", map[string]any{"logged_in": true, "_permanent": true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	big, _ := EncodeSession("golden-secret-key", map[string]any{"logged_in": true, "pad": fmt.Sprintf("%0400d", 0)}, time.Now())
	os.WriteFile(out, []byte(h+"\n"+c+"\n"+big+"\n"), 0o644)
}
