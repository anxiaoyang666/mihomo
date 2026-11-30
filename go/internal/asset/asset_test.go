package asset

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestVerifyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.gz")
	os.WriteFile(p, []byte("payload"), 0o644)
	sum := sha256.Sum256([]byte("payload"))
	good := "sha256:" + hex.EncodeToString(sum[:])
	doc := map[string]any{"assets": []any{map[string]any{"name": "a.gz", "digest": good, "size": 7.0}}}
	cases := []struct {
		meta  Meta
		proxy bool
		ok    bool
		name  string
	}{
		{Metadata(doc, "a.gz"), true, true, "digest matches"},
		{Meta{Digest: "sha256:" + hex.EncodeToString(make([]byte, 32))}, false, false, "digest mismatch"},
		{Meta{}, false, true, "direct without digest"},
		{Meta{}, true, false, "proxy without digest"},
		{Metadata(doc, "other.gz"), true, false, "asset not listed"},
	}
	for _, c := range cases {
		ok, msg, err := VerifyFile(p, c.meta, c.proxy)
		if err != nil || ok != c.ok {
			t.Errorf("%s: ok=%v msg=%s err=%v", c.name, ok, msg, err)
		}
	}
	size := int64(8)
	if ok, _, _ := VerifyFile(p, Meta{Size: &size}, false); ok {
		t.Error("size mismatch accepted")
	}
}
