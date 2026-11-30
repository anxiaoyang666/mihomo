package envfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShlexRoundTrip(t *testing.T) {
	for _, v := range []string{"", "plain", "has space", "it's", "$HOME", "中文", `a"b`, "x=y", "tab\tx"} {
		parts, err := ShlexSplit(ShlexQuote(v))
		if err != nil || len(parts) != 1 || parts[0] != v {
			t.Errorf("%q → %q → %v %v", v, ShlexQuote(v), parts, err)
		}
	}
}

func TestWriteKeepsOtherLinesAndMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	os.WriteFile(p, []byte("# keep\nA=1\nexport B='two words'\n"), 0o644)
	if err := Write(p, map[string]string{"B": "new value", "C": "multi\nline"}, []string{"B", "C"}); err != nil {
		t.Fatal(err)
	}
	env := Read(p)
	if env["A"] != "1" || env["B"] != "new value" || env["C"] != `multi\nline` {
		t.Fatalf("env = %#v", env)
	}
	data, _ := os.ReadFile(p)
	if string(data[:7]) != "# keep\n" {
		t.Fatalf("comment lost: %q", data)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func TestUpsertAndGet(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	if err := Upsert(p, "K", "it's here"); err != nil {
		t.Fatal(err)
	}
	if err := Upsert(p, "bad-key", "x"); err == nil {
		t.Fatal("invalid key accepted")
	}
	if Get(p, "K") != "it's here" {
		t.Fatalf("got %q", Get(p, "K"))
	}
}
