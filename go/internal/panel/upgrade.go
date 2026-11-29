package panel

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/anxiaoyang666/mihomo/go/internal/asset"
)

// PanelUpgradeUnsupported is the message for the online panel upgrade, which
// the Go build does not do yet (see go/README.md).
const PanelUpgradeUnsupported = "Go 版面板暂不支持在线升级：仓库还没有发布预编译的 mihomo-manager 二进制。请按 go/README.md 手动替换二进制。"

func (pn *Panel) panelRepoSettings() (string, string) {
	env := pn.ReadEnv()
	repo, branch := env["MIHOMO_PANEL_REPO_URL"], env["MIHOMO_PANEL_BRANCH"]
	if repo == "" {
		repo = DefaultPanelRepoURL
	}
	if branch == "" {
		branch = DefaultPanelBranch
	}
	return repo, branch
}

var githubRepoRE = regexp.MustCompile(`^https://github\.com/([^/\s]+)/([^/\s]+)$`)

func GithubRepoParts(repoURL string) (string, string, bool) {
	repo := strings.TrimSpace(repoURL)
	repo = strings.TrimSuffix(repo, ".git")
	m := githubRepoRE.FindStringSubmatch(repo)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// quoteSafeSlash is urllib.parse.quote(s, safe='/').
func quoteSafeSlash(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = pyQuote(p)
	}
	return strings.Join(parts, "/")
}

// pyQuote is urllib.parse.quote(s, safe=”).
func pyQuote(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func GithubArchiveURL(repoURL, branch string) string {
	owner, name, ok := GithubRepoParts(repoURL)
	if !ok {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/%s/archive/refs/heads/%s.zip", owner, name, quoteSafeSlash(branch))
}

func githubRawAppURL(repoURL, branch string) string {
	owner, name, ok := GithubRepoParts(repoURL)
	if !ok {
		return ""
	}
	return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s/remote-root/etc/mihomo/manager/app.py", owner, name, quoteSafeSlash(branch))
}

func githubContentsAppURL(repoURL, branch string) string {
	owner, name, ok := GithubRepoParts(repoURL)
	if !ok {
		return ""
	}
	return fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/remote-root/etc/mihomo/manager/app.py?ref=%s", owner, name, quoteSafeSlash(branch))
}

func parseGithubContentsText(text string) string {
	var data map[string]any
	if json.Unmarshal([]byte(text), &data) != nil || data == nil {
		return ""
	}
	if data["encoding"] != "base64" || !pyTruthy(data["content"]) {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(str(data["content"]), "\n", ""))
	if err != nil {
		return ""
	}
	return strings.ToValidUTF8(string(raw), "�")
}

// GithubProxyPrefix is GH_PROXY normalised to end with "/".
func (pn *Panel) GithubProxyPrefix() string {
	prefix := strings.TrimSpace(pn.ReadEnv()["GH_PROXY"])
	if prefix == "" || !(strings.HasPrefix(prefix, "http://") || strings.HasPrefix(prefix, "https://")) {
		return ""
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix
}

func (pn *Panel) githubCandidateURLs(u string) []string {
	if u == "" {
		return nil
	}
	urls := []string{u}
	if p := pn.GithubProxyPrefix(); p != "" && (strings.HasPrefix(u, "https://github.com/") || strings.HasPrefix(u, "https://raw.githubusercontent.com/")) {
		urls = append(urls, p+u)
	}
	return urls
}

func (pn *Panel) githubProxyBinariesEnabled() bool {
	raw := os.Getenv("GH_PROXY_BINARIES")
	if strings.TrimSpace(raw) == "" {
		raw = pn.ReadEnv()["GH_PROXY_BINARIES"]
	}
	return EnvFlag(raw, false)
}

// GithubBinaryCandidateURLs: direct first; GH_PROXY only with GH_PROXY_BINARIES.
func (pn *Panel) GithubBinaryCandidateURLs(u string) []string {
	if u == "" {
		return nil
	}
	urls := []string{u}
	if pn.githubProxyBinariesEnabled() {
		if p := pn.GithubProxyPrefix(); p != "" && strings.HasPrefix(u, "https://github.com/") {
			urls = append(urls, p+u)
		}
	}
	return urls
}

// VerifyCoreDownload checks a kernel archive against the GitHub asset digest.
func VerifyCoreDownload(path string, document any, assetName string, viaProxy bool) (bool, string) {
	meta := asset.Meta{}
	if document != nil {
		meta = asset.Metadata(document, assetName)
	}
	ok, msg, err := asset.VerifyFile(path, meta, viaProxy)
	if err != nil {
		return false, err.Error()
	}
	return ok, msg
}

func (pn *Panel) httpGet(u string, timeout time.Duration) (*http.Response, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "mihomo-web-manager")
	client := *pn.HTTP
	client.Timeout = timeout
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		resp.Body.Close()
		return nil, errors.New(httpErrorText(resp.StatusCode))
	}
	return resp, nil
}

// ReadURLText tries urls in order; returns (ok, text or last error, source url).
func (pn *Panel) ReadURLText(urls []string, timeout time.Duration, maxBytes int64) (bool, string, string) {
	if maxBytes <= 0 {
		maxBytes = DownloadMaxBytes
	}
	last := ""
	for _, u := range urls {
		resp, err := pn.httpGet(u, timeout)
		if err != nil {
			last = err.Error()
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		resp.Body.Close()
		if err != nil {
			last = err.Error()
			continue
		}
		if int64(len(data)) > maxBytes {
			last = fmt.Sprintf("响应超过 %d MB 上限", maxBytes/(1024*1024))
			continue
		}
		return true, strings.ToValidUTF8(string(data), "�"), u
	}
	return false, last, ""
}

// DownloadFile streams the first working url into output with a size cap.
func (pn *Panel) DownloadFile(urls []string, output string, timeout time.Duration, maxBytes int64) (bool, string) {
	if maxBytes <= 0 {
		maxBytes = DownloadMaxBytes
	}
	mb := maxBytes / (1024 * 1024)
	last := ""
	for _, u := range urls {
		err := func() error {
			resp, err := pn.httpGet(u, timeout)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			f, err := os.Create(output)
			if err != nil {
				return err
			}
			defer f.Close()
			if cl := resp.Header.Get("Content-Length"); cl != "" {
				if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n > maxBytes {
					return fmt.Errorf("文件大小 %d MB 超过 %d MB 上限", n/(1024*1024), mb)
				}
			}
			n, err := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
			if err != nil {
				return err
			}
			if n > maxBytes {
				return fmt.Errorf("下载超过 %d MB 上限，已中止", mb)
			}
			return nil
		}()
		if err == nil {
			return true, u
		}
		last = err.Error()
		removeQuietly(output)
	}
	return false, last
}

var panelVersionRE = regexp.MustCompile(`v?(\d+)\.(\d+)\.(\d+)`)

// VersionTuple parses "v1.2.3" anywhere in the text.
func VersionTuple(v string) ([3]int, bool) {
	m := panelVersionRE.FindStringSubmatch(v)
	if m == nil {
		return [3]int{}, false
	}
	var t [3]int
	for i := 0; i < 3; i++ {
		t[i], _ = strconv.Atoi(m[i+1])
	}
	return t, true
}

func CompareVersion(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

var panelVersionLineRE = regexp.MustCompile(`(?m)^PANEL_VERSION\s*=\s*["']([^"']+)["']\s*$`)

func ParsePanelVersion(text string) string {
	m := panelVersionLineRE.FindStringSubmatch(strings.ReplaceAll(text, "\r\n", "\n"))
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

// RemotePanelVersion reads PANEL_VERSION of app.py on the configured branch.
func (pn *Panel) RemotePanelVersion() M {
	repo, branch := pn.panelRepoSettings()
	raw := githubRawAppURL(repo, branch)
	contents := githubContentsAppURL(repo, branch)
	if raw == "" || contents == "" {
		return M{"success": false, "latest_version": "", "source": "", "message": "当前只支持 GitHub 仓库地址。"}
	}
	ok, text, source := pn.ReadURLText(append([]string{contents}, pn.githubCandidateURLs(raw)...), 15*time.Second, 0)
	if !ok {
		return M{"success": false, "latest_version": "", "source": "", "message": text}
	}
	if source == contents {
		text = parseGithubContentsText(text)
	}
	if v := ParsePanelVersion(text); v != "" {
		return M{"success": true, "latest_version": v, "source": source, "message": ""}
	}
	return M{"success": false, "latest_version": "", "source": source, "message": "远端 app.py 没有声明 PANEL_VERSION。"}
}

func (pn *Panel) panelUpgradeState() M {
	repo, branch := pn.panelRepoSettings()
	remote := pn.RemotePanelVersion()
	cur, ok1 := VersionTuple(PanelVersion)
	latest, ok2 := VersionTuple(str(remote["latest_version"]))
	available := remote["success"] == true && ok1 && ok2 && CompareVersion(latest, cur) > 0
	archive := GithubArchiveURL(repo, branch)
	return M{
		"repo_url": repo, "branch": branch, "archive_url": archive, "supported": archive != "",
		"current_version": PanelVersion, "latest_version": remote["latest_version"], "update_available": available,
		"check_success": remote["success"], "source": remote["source"], "message": remote["message"],
		"online_upgrade_supported": false, "implementation": "go",
	}
}

// UpgradePanel returns (ok, message, reload). The Go build refuses: the
// Python flow installs app.py + manager/ from a git archive, which would not
// replace this binary and would put back the python3 systemd unit.
func (pn *Panel) UpgradePanel() (bool, string, bool) {
	return false, PanelUpgradeUnsupported, false
}

// escape for url paths used by autoupdate
func PathEscape(s string) string { return url.PathEscape(s) }

// PyQuote is urllib.parse.quote(s, safe=”).
func PyQuote(s string) string { return pyQuote(s) }
