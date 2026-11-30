// Package asset is the Go port of scripts/verify_github_asset.py: check a
// downloaded GitHub release asset against metadata from api.github.com. It
// never touches the network.
package asset

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// Meta is {"size": int|None, "digest": str}.
type Meta struct {
	Size   *int64
	Digest string
}

// Metadata finds asset name in a release document (object or list).
func Metadata(document any, name string) Meta {
	var releases []any
	switch d := document.(type) {
	case map[string]any:
		releases = []any{d}
	case []any:
		releases = d
	}
	for _, r := range releases {
		rel, ok := r.(map[string]any)
		if !ok {
			continue
		}
		assets, _ := rel["assets"].([]any)
		for _, a := range assets {
			am, ok := a.(map[string]any)
			if !ok || am["name"] != name {
				continue
			}
			var size *int64
			// Python: isinstance(size, int) and not bool. JSON numbers that
			// are whole count as int.
			if f, ok := am["size"].(float64); ok && f == float64(int64(f)) {
				s := int64(f)
				size = &s
			}
			digest := ""
			switch d := am["digest"].(type) {
			case string:
				digest = d
			case nil, bool:
			default:
				digest = fmt.Sprint(d)
			}
			return Meta{Size: size, Digest: digest}
		}
	}
	return Meta{}
}

var hex64RE = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// VerifyFile returns (ok, message).
func VerifyFile(path string, meta Meta, viaProxy bool) (bool, string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return false, "", err
	}
	if meta.Size != nil && st.Size() != *meta.Size {
		return false, fmt.Sprintf("文件大小不符：期望 %d 字节，实际 %d 字节", *meta.Size, st.Size()), nil
	}
	digest := strings.TrimSpace(meta.Digest)
	algo, hexpart, sep := strings.Cut(digest, ":")
	hexpart = strings.TrimSpace(hexpart)
	if sep && strings.ToLower(algo) == "sha256" && hex64RE.MatchString(hexpart) {
		f, err := os.Open(path)
		if err != nil {
			return false, "", err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return false, "", err
		}
		actual := hex.EncodeToString(h.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(actual), []byte(strings.ToLower(hexpart))) != 1 {
			return false, "sha256 与 GitHub 发布资产的 digest 不一致，已拒绝安装", nil
		}
		return true, "sha256 校验通过", nil
	}
	if viaProxy {
		if digest != "" {
			return false, "通过代理下载的内核没有可用的 sha256 digest，已拒绝安装", nil
		}
		return false, "通过代理下载内核必须校验 GitHub 资产 sha256，但 API 没有提供可用的 digest，已中止", nil
	}
	if digest != "" {
		return true, "GitHub digest 不是可用的 sha256，直连下载改为 gzip 完整性校验", nil
	}
	return true, "GitHub 未提供 sha256，直连下载使用 gzip 完整性校验", nil
}

// LoadDocument reads the release JSON; nil when absent/empty.
func LoadDocument(path string) (any, error) {
	if path == "" || path == "-" {
		return nil, nil
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// Main implements `verify_github_asset.py FILE META_JSON ASSET_NAME VIA_PROXY`.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) != 4 {
		fmt.Fprintln(stderr, "usage: verify-asset FILE META_JSON ASSET_NAME VIA_PROXY")
		return 2
	}
	path, metaPath, name, via := args[0], args[1], args[2], args[3]
	viaProxy := via == "1"
	doc, err := LoadDocument(metaPath)
	if err != nil {
		if viaProxy {
			fmt.Fprintf(stderr, "无法解析 GitHub 资产信息：%v\n", err)
			return 1
		}
		doc = nil
	}
	meta := Meta{}
	if doc != nil {
		meta = Metadata(doc, name)
	}
	ok, msg, err := VerifyFile(path, meta, viaProxy)
	if err != nil {
		fmt.Fprintf(stderr, "无法读取内核文件：%v\n", err)
		return 1
	}
	if !ok {
		fmt.Fprintln(stderr, msg)
		return 1
	}
	fmt.Fprintln(stdout, msg)
	return 0
}
