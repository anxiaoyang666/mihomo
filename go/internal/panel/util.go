package panel

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anxiaoyang666/mihomo/go/internal/healthcheck"
)

// M is a JSON object.
type M = map[string]any

// Result is the outcome of one external command.
type Result struct {
	OK     bool
	Code   int
	Stdout string
	Stderr string
	Err    string // set when the command could not run / timed out
}

// Output is stdout+stderr, or the error text (app.run_args).
func (r Result) Output() string {
	if r.Err != "" {
		return r.Err
	}
	return r.Stdout + r.Stderr
}

// Runner executes external commands; tests replace it.
type Runner func(args []string, stdin string, timeout time.Duration) Result

// DefaultRunner is subprocess.run(capture_output=True, timeout=...).
func DefaultRunner(args []string, stdin string, timeout time.Duration) Result {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if ctx.Err() == context.DeadlineExceeded {
		res.Code = 124
		res.Err = fmt.Sprintf("Command '%s' timed out after %v seconds", strings.Join(args, " "), timeout.Seconds())
		return res
	}
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			res.Code = ee.ExitCode()
			return res
		}
		res.Code = 127
		res.Err = err.Error()
		return res
	}
	res.OK = true
	return res
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// tokenURLSafe is secrets.token_urlsafe(n).
func tokenURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b64url(b)
}

// readRecentLogLines reads only the tail of a log and returns the last limit lines.
func readRecentLogLines(path string, limit int, tailBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return pyErr(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return pyErr(err)
	}
	start := st.Size() - tailBytes
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return pyErr(err)
	}
	chunk, err := io.ReadAll(f)
	if err != nil {
		return pyErr(err)
	}
	text := strings.ToValidUTF8(string(chunk), "�")
	lines := splitLinesKeep(text)
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return strings.Join(lines, "")
}

func pyErr(err error) string { return err.Error() }

// splitLinesKeep is str.splitlines(True) for \n, \r\n and \r.
func splitLinesKeep(s string) []string {
	var out []string
	for len(s) > 0 {
		i := strings.IndexAny(s, "\r\n")
		if i < 0 {
			out = append(out, s)
			break
		}
		j := i + 1
		if s[i] == '\r' && j < len(s) && s[j] == '\n' {
			j++
		}
		out = append(out, s[:j])
		s = s[j:]
	}
	return out
}

// splitLines is str.splitlines().
func splitLines(s string) []string {
	parts := splitLinesKeep(s)
	for i, p := range parts {
		parts[i] = strings.TrimRight(p, "\r\n")
	}
	return parts
}

var commentSplitRE = regexp.MustCompile(`\s+#`)

// yamlScalarText takes the value of one YAML scalar line.
func yamlScalarText(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		return raw[1 : len(raw)-1]
	}
	for _, q := range []byte{'"', '\''} {
		if len(raw) > 0 && raw[0] == q {
			if end := strings.IndexByte(raw[1:], q); end >= 0 {
				return raw[1 : 1+end]
			}
		}
	}
	return strings.TrimSpace(commentSplitRE.Split(raw, 2)[0])
}

// writeTextAtomic writes via a temp file in the same dir and renames.
func writeTextAtomic(path, text string, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), mode)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

func removeQuietly(path string) { _ = os.Remove(path) }

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func isTrue(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.ToLower(x) == "true"
	case nil:
		return false
	}
	return strings.ToLower(fmt.Sprint(v)) == "true"
}

// firstNumber is int(value or 0) with errors → 0.
func firstNumber(v any) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0
		}
		return int64(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		if f, err := x.Float64(); err == nil {
			return int64(f)
		}
		return 0
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		n, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
		if err != nil {
			return 0
		}
		return n
	}
	return 0
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

// strOr is str(v or "").
func strOr(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	return str(v)
}

func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// truncRunes is Python s[:n].
func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func now() float64 { return float64(time.Now().UnixNano()) / 1e9 }

func unixNow() int64 { return time.Now().Unix() }

func maxI(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// isSafeText: str, utf-8 length <= maxLen, no NUL.
func isSafeText(v any, maxLen int) bool {
	s, ok := v.(string)
	return ok && len(s) <= maxLen && !strings.Contains(s, "\x00")
}

// dedupe keeps the first occurrence, order preserved (dict.fromkeys).
func dedupe(items []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(items))
	for _, it := range items {
		if !seen[it] {
			seen[it] = true
			out = append(out, it)
		}
	}
	return out
}

func strftimeLocal(t time.Time, layout string) string { return t.Local().Format(layout) }

// stamp is time.strftime('%Y%m%d%H%M%S').
func stamp() string { return time.Now().Format("20060102150405") }

func jsonMarshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func jsonMarshalIndent(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return buf.Bytes()
}

// deepCopyJSON round-trips through JSON (json.loads(json.dumps(x))).
func deepCopyJSON(v any) any {
	var out any
	_ = json.Unmarshal(jsonMarshal(v), &out)
	return out
}

// copyFile2 is shutil.copy2 (content, mode, mtime).
func copyFile2(src, dst string) error { return healthcheck.CopyFile(src, dst) }

// copyTree is shutil.copytree.
func copyTree(src, dst string) error { return healthcheck.CopyTree(src, dst) }
