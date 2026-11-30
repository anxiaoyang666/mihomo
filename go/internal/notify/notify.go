// Package notify is the Go port of manager/notify_format.py: notification
// title/body formatting and repeated-failure de-duplication.
package notify

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

var LevelIcons = map[string]string{"ok": "✅", "warn": "⚠️", "fail": "❌", "info": "🔔"}

const (
	DefaultSiteName = "mihomo 网关"
	SiteNameMax     = 20
	MaxLines        = 5
	RemindSeconds   = 3 * 86400
	Day             = 86400
	StateFile       = "/etc/mihomo/notify_state.json"
)

var siteNameForbidden = []string{"\n", "\r", "\t", "\"", "'", "`", "\\", "$"}

// ValidateSiteName returns (ok, cleaned, error message). Empty is valid.
func ValidateSiteName(value string) (bool, string, string) {
	text := strings.TrimSpace(value)
	for _, ch := range siteNameForbidden {
		if strings.Contains(text, ch) {
			return false, text, "站点名称不能包含换行、引号、反斜杠或 $ 符号"
		}
	}
	if utf8.RuneCountInString(text) > SiteNameMax {
		return false, text, fmt.Sprintf("站点名称最多 %d 个字符", SiteNameMax)
	}
	return true, text, ""
}

// SiteLabel returns the configured site name or the default.
func SiteLabel(value string) string {
	ok, text, _ := ValidateSiteName(value)
	if ok && text != "" {
		return text
	}
	return DefaultSiteName
}

// pySplitJoin is " ".join(str(x).split()).
func pySplitJoin(s string) string { return strings.Join(strings.Fields(s), " ") }

func BuildTitle(level, subject, site string) string {
	icon, ok := LevelIcons[level]
	if !ok {
		icon = LevelIcons["info"]
	}
	subject = pySplitJoin(subject)
	if subject == "" {
		subject = "通知"
	}
	return icon + " " + SiteLabel(site) + " · " + subject
}

func BuildBody(lines []string) string {
	var clean []string
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		clean = append(clean, pySplitJoin(l))
	}
	if len(clean) > MaxLines {
		clean = clean[:MaxLines]
	}
	return strings.Join(clean, "\n")
}

// Entry is one key in notify_state.json.
type Entry map[string]any

func LoadState(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if json.Unmarshal(data, &out) != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func SaveState(path string, state map[string]any) {
	dir := filepath.Dir(path)
	if dir == "" {
		dir = "."
	}
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".notify_state.")
	if err != nil {
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	err = enc.Encode(state) // map keys are sorted, like sort_keys=True
	if err == nil {
		// json.dump writes no trailing newline
		_, err = f.Write(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
	}
	f.Close()
	if err != nil {
		os.Remove(f.Name())
		return
	}
	if os.Rename(f.Name(), path) != nil {
		os.Remove(f.Name())
	}
}

func num(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	}
	return 0, false
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

// Dedupe returns (send, extra line) and updates state in place.
func Dedupe(state map[string]any, key, level string, now float64) (bool, string) {
	entry, _ := state[key].(map[string]any)
	failing := entry != nil && truthy(entry["failing"])
	if level == "warn" || level == "fail" {
		entryLevel, _ := entry["level"].(string)
		if !failing || entryLevel != level {
			since := int64(now)
			if failing {
				if s, ok := num(entry["since"]); ok && s != 0 {
					since = s
				}
			}
			state[key] = map[string]any{"failing": true, "level": level, "since": since, "last_notified": int64(now)}
			if failing {
				return true, fmt.Sprintf("持续失败第 %d 天", int64((now-float64(since))/Day)+1)
			}
			return true, ""
		}
		last, _ := num(entry["last_notified"])
		if now-float64(last) >= RemindSeconds {
			entry["last_notified"] = int64(now)
			since, ok := num(entry["since"])
			if !ok || since == 0 {
				since = int64(now)
			}
			days := int64((now-float64(since))/Day) + 1
			return true, fmt.Sprintf("持续失败第 %d 天", days)
		}
		return false, ""
	}
	if failing {
		delete(state, key)
		return true, ""
	}
	return false, ""
}

// Prepare returns (title, body, true) or ("", "", false) when suppressed.
// now <= 0 means time.Now().
func Prepare(level, subject string, lines []string, site, key, stateFile string, now float64) (string, string, bool) {
	if _, ok := LevelIcons[level]; !ok {
		level = "info"
	}
	lines = append([]string(nil), lines...)
	if key != "" {
		path := stateFile
		if path == "" {
			path = StateFile
		}
		if now <= 0 {
			now = float64(time.Now().UnixNano()) / 1e9
		}
		state := LoadState(path)
		send, extra := Dedupe(state, key, level, now)
		SaveState(path, state)
		if !send {
			return "", "", false
		}
		if extra != "" {
			if len(lines) > MaxLines-1 {
				lines = lines[:MaxLines-1]
			}
			lines = append(lines, extra)
		}
	}
	return BuildTitle(level, subject, site), BuildBody(lines), true
}
