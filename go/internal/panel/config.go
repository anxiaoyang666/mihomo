package panel

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ConfigValue reads a top-level (0-indent) scalar key from config.yaml.
func (pn *Panel) ConfigValue(key string) string {
	f, err := os.Open(pn.P.ConfigFile)
	if err != nil {
		return ""
	}
	defer f.Close()
	pat := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `\s*:(.*)$`)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		if m := pat.FindStringSubmatch(line); m != nil {
			return yamlScalarText(m[1])
		}
	}
	return ""
}

type controllerSettings struct {
	BaseURL string
	Secret  string
}

func (pn *Panel) controllerSettings() controllerSettings {
	env := pn.ReadEnv()
	controller := pn.envOverride(env, "MIHOMO_CONTROLLER")
	if controller == "" {
		controller = pn.ConfigValue("external-controller")
	}
	if controller == "" {
		controller = "127.0.0.1:9090"
	}
	controller = strings.Trim(strings.TrimSpace(controller), `"`)
	controller = strings.Trim(controller, "'")
	if strings.HasPrefix(controller, ":") {
		controller = "127.0.0.1" + controller
	}
	if !strings.Contains(controller, "://") {
		controller = "http://" + controller
	}
	controller = strings.ReplaceAll(controller, "0.0.0.0", "127.0.0.1")
	controller = strings.ReplaceAll(controller, "[::]", "127.0.0.1")
	secret := pn.envOverride(env, "MIHOMO_API_SECRET")
	if secret == "" {
		secret = pn.ConfigValue("secret")
	}
	return controllerSettings{BaseURL: strings.TrimRight(controller, "/"), Secret: secret}
}

// controllerDo sends a request with the bearer secret. It returns the status
// and body; a non-2xx status is not an error.
func (pn *Panel) controllerDo(method, url, secret string, body []byte, contentType string, timeout time.Duration) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	} else if method == "PUT" || method == "POST" {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", "mihomo-web-manager")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	client := *pn.HTTP
	client.Timeout = timeout
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024*1024))
	return resp.StatusCode, data, err
}

// MihomoAPIGet returns (ok, decoded JSON or {"error","url"}).
func (pn *Panel) MihomoAPIGet(path string, timeout time.Duration) (bool, map[string]any) {
	s := pn.controllerSettings()
	url := s.BaseURL + path
	status, body, err := pn.controllerDo("GET", url, s.Secret, nil, "", timeout)
	if err == nil && status >= 400 {
		err = fmt.Errorf("HTTP Error %d: %s", status, http.StatusText(status))
	}
	if err == nil {
		var v any
		dec := json.NewDecoder(bytes.NewReader(body))
		if derr := dec.Decode(&v); derr != nil {
			err = derr
		} else if m, ok := v.(map[string]any); ok {
			return true, m
		} else {
			// Python returns the decoded value as-is; every caller expects a dict.
			return true, map[string]any{}
		}
	}
	return false, map[string]any{"error": err.Error(), "url": url}
}

func (pn *Panel) validateConfig(path string) (bool, string) {
	if !fileExists(pn.P.CoreBin) {
		return true, "未找到 mihomo-core，已跳过配置校验。"
	}
	res := pn.Run([]string{pn.P.CoreBin, "-t", "-d", pn.P.MihomoDir, "-f", path}, "", 30*time.Second)
	if res.Code == 124 {
		return false, "配置校验超时（30 秒），请检查配置里的远程资源是否可达。"
	}
	if res.Err != "" {
		return false, "配置校验无法执行：" + res.Err
	}
	return res.OK, res.Stdout + res.Stderr
}

func (pn *Panel) backupKeepCount() int {
	raw, ok := pn.ReadEnv()["BACKUP_KEEP_COUNT"]
	count := DefaultBackupKeep
	if ok {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err == nil {
			count = n
		}
	}
	if count < 1 {
		count = 1
	}
	return count
}

func (pn *Panel) pruneConfigBackups(keep int) {
	if keep <= 0 {
		keep = pn.backupKeepCount()
	}
	type entry struct {
		path  string
		mtime time.Time
	}
	var backups []entry
	for _, pattern := range []string{"config_*.yaml", "config.before-rule-sync.*.yaml"} {
		matches, _ := filepath.Glob(filepath.Join(pn.P.BackupDir, pattern))
		for _, m := range matches {
			if st, err := os.Stat(m); err == nil && st.Mode().IsRegular() {
				backups = append(backups, entry{m, st.ModTime()})
			}
		}
	}
	sort.SliceStable(backups, func(i, j int) bool { return backups[i].mtime.After(backups[j].mtime) })
	for i := keep; i < len(backups); i++ {
		removeQuietly(backups[i].path)
	}
}

// ---------------------------------------------------------------- restart vs reload

var RestartTopLevelKeys = []string{
	"tun", "port", "socks-port", "mixed-port", "redir-port", "tproxy-port", "allow-lan", "bind-address",
	"ipv6", "listeners", "external-controller", "external-controller-tls", "external-ui", "secret",
	"interface-name", "routing-mark", "profile",
}

var RestartDNSKeys = []string{"listen", "enable", "enhanced-mode", "fake-ip-range"}

const CompareFailedReason = "无法比较配置，保守起见重启"

func yamlLoadMap(text string) (map[string]any, bool) {
	var v any
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		return nil, false
	}
	m, ok := normalizeYAML(v).(map[string]any)
	return m, ok
}

// normalizeYAML converts map[any]any (non-string keys) into map[string]any
// so comparisons and JSON work.
func normalizeYAML(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			x[k] = normalizeYAML(val)
		}
		return x
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = normalizeYAML(val)
		}
		return out
	case []any:
		for i := range x {
			x[i] = normalizeYAML(x[i])
		}
		return x
	}
	return v
}

// ConfigNeedsRestart returns (restart?, reasons).
func ConfigNeedsRestart(oldText, newText string) (bool, []string) {
	old, ok1 := yamlLoadMap(oldText)
	nw, ok2 := yamlLoadMap(newText)
	if !ok1 || !ok2 {
		return true, []string{CompareFailedReason}
	}
	var reasons []string
	for _, k := range RestartTopLevelKeys {
		if !reflect.DeepEqual(old[k], nw[k]) {
			reasons = append(reasons, "修改了 "+k)
		}
	}
	oldDNS, _ := old["dns"].(map[string]any)
	newDNS, _ := nw["dns"].(map[string]any)
	for _, k := range RestartDNSKeys {
		if !reflect.DeepEqual(oldDNS[k], newDNS[k]) {
			reasons = append(reasons, "修改了 dns."+k)
		}
	}
	return len(reasons) > 0, reasons
}

const hotReloadTimeout = 30 * time.Second

func (pn *Panel) hotReloadMihomo(path string) (bool, string) {
	if path == "" {
		path = pn.P.ConfigFile
	}
	s := pn.controllerSettings()
	body := jsonMarshal(M{"path": path, "payload": ""})
	status, resp, err := pn.controllerDo("PUT", s.BaseURL+"/configs?force=true", s.Secret, body, "application/json", hotReloadTimeout)
	if err != nil {
		return false, err.Error()
	}
	if status >= 400 {
		detail := strings.TrimSpace(strings.ToValidUTF8(string(resp), "�"))
		msg := fmt.Sprintf("HTTP %d", status)
		if detail != "" {
			msg += "：" + truncRunes(detail, 200)
		}
		return false, msg
	}
	if status != 200 && status != 204 {
		return false, fmt.Sprintf("HTTP %d", status)
	}
	ok, info := pn.MihomoAPIGet("/version", 5*time.Second)
	if !ok {
		return false, "热加载后控制器无响应：" + str(info["error"])
	}
	return true, "ok"
}

func configTextKey(text string) string {
	t := strings.ReplaceAll(text, "\r\n", "\n")
	return strings.TrimSuffix(t, "\n")
}

// ApplyConfigChange: config.yaml already holds newText. action is unchanged / reloaded / restarted.
func (pn *Panel) ApplyConfigChange(oldText, newText string) (bool, string, string) {
	if configTextKey(oldText) == configTextKey(newText) {
		return true, ConfigUnchangedMsg, "unchanged"
	}
	needs, reasons := ConfigNeedsRestart(oldText, newText)
	if needs {
		ok, out := pn.restartMihomo()
		if ok {
			return true, "已重启（因为" + strings.Join(reasons, "，") + "）", "restarted"
		}
		return false, "mihomo 重启失败（" + strings.Join(reasons, "，") + "）：\n" + out, "restarted"
	}
	reloaded, detail := pn.hotReloadMihomo("")
	if reloaded {
		return true, "已热加载，未中断连接", "reloaded"
	}
	ok, out := pn.restartMihomo()
	if ok {
		return true, "热加载失败，已改为重启：" + detail, "restarted"
	}
	return false, "热加载失败，改为重启也失败：" + detail + "\n" + out, "restarted"
}

// ApplyConfigChangeCLI is the update_subscription.sh helper: prints the
// message on stderr and "action\twhy" on stdout.
func (pn *Panel) ApplyConfigChangeCLI(oldPath, newPath string, stdout, stderr io.Writer) int {
	oldData, err1 := os.ReadFile(oldPath)
	newData, err2 := os.ReadFile(newPath)
	if err := errors.Join(err1, err2); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	oldText, newText := string(oldData), string(newData)
	ok, message, action := pn.ApplyConfigChange(oldText, newText)
	fmt.Fprintln(stderr, message)
	why := ""
	if action == "restarted" {
		needs, reasons := ConfigNeedsRestart(oldText, newText)
		var keys []string
		for _, r := range reasons {
			if strings.HasPrefix(r, "修改了 ") {
				keys = append(keys, strings.TrimPrefix(r, "修改了 "))
			}
		}
		switch {
		case len(keys) > 0:
			shown := keys
			if len(shown) > 4 {
				shown = shown[:4]
			}
			why = "改动了 " + strings.Join(shown, "、")
			if len(keys) > 4 {
				why += "等"
			}
			why += "，需要重启"
		case needs:
			why = "无法比较新旧配置，保守起见重启"
		default:
			why = "热加载没成功，改为重启"
		}
	}
	fmt.Fprintf(stdout, "%s\t%s\n", action, why)
	if ok {
		return 0
	}
	return 1
}
