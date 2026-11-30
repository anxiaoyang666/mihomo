// Package envfile reads and writes /etc/mihomo/.env with the same rules as
// app.py (parse_env_line / write_env) and scripts/envutil.sh.
//
// Values are parsed like a POSIX shell word (Python shlex.split with
// comments=False): KEY='a b', KEY=a\ b and KEY="x" # note all work, and an
// unquoted # is not a comment. bash printf %q's $'...' form is decoded
// separately. Values are written with shlex.quote semantics.
package envfile

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var keyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidKey reports whether key is a legal shell variable name.
func ValidKey(key string) bool { return keyRE.MatchString(key) }

// ParseLine parses one KEY=value line. ok is false for blank lines,
// comments, lines without '=' and illegal keys.
func ParseLine(line string) (key, value string, ok bool) {
	stripped := strings.TrimSpace(line)
	if stripped == "" || strings.HasPrefix(stripped, "#") || !strings.Contains(stripped, "=") {
		return "", "", false
	}
	idx := strings.Index(stripped, "=")
	key = strings.TrimSpace(stripped[:idx])
	raw := stripped[idx+1:]
	if strings.HasPrefix(key, "export ") {
		key = strings.TrimSpace(key[len("export "):])
	}
	if !ValidKey(key) {
		return "", "", false
	}
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "$'") {
		body := ""
		if m := ansiCBodyRE.FindStringSubmatch(raw); m != nil {
			body = m[1]
		} else {
			body = strings.TrimRight(raw[2:], "'")
		}
		return key, DecodeANSIC(body), true
	}
	parts, err := ShlexSplit(raw)
	if err != nil {
		return key, stripOneQuoteLayer(raw), true
	}
	if len(parts) == 0 {
		return key, "", true
	}
	return key, parts[0], true
}

var ansiCBodyRE = regexp.MustCompile(`^\$'((?:[^'\\]|\\.)*)'`)

func stripOneQuoteLayer(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 2 && (raw[0] == '"' || raw[0] == '\'') && raw[len(raw)-1] == raw[0] {
		return raw[1 : len(raw)-1]
	}
	return raw
}

var ansiCEscapes = map[byte]string{
	'a': "\a", 'b': "\b", 'e': "\x1b", 'E': "\x1b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t", 'v': "\v",
	'\\': "\\", '\'': "'", '"': "\"", '?': "?",
}

var ansiCEscapeRE = regexp.MustCompile(`\\(?:x[0-9A-Fa-f]{1,2}|u[0-9A-Fa-f]{1,4}|U[0-9A-Fa-f]{1,8}|[0-7]{1,3}|(?s:.))`)

// DecodeANSIC decodes the body of a bash $'...' literal.
func DecodeANSIC(body string) string {
	return ansiCEscapeRE.ReplaceAllStringFunc(body, func(esc string) string {
		rest := esc[1:]
		if s, ok := ansiCEscapes[rest[0]]; ok && len(rest) == 1 {
			return s
		}
		switch rest[0] {
		case 'x', 'u', 'U':
			if len(rest) > 1 {
				n, err := strconv.ParseUint(rest[1:], 16, 32)
				if err == nil {
					return string(rune(n))
				}
			}
		}
		if rest[0] >= '0' && rest[0] <= '7' {
			n, err := strconv.ParseUint(rest, 8, 32)
			if err == nil {
				return string(rune(n))
			}
		}
		// Python's table lookup uses esc[0] only; for ". " style escapes
		// (backslash + other char) it falls to chr(int(esc, 8)) which raises.
		// Keep the character itself, which is what bash does.
		return rest
	})
}

// ErrShlex is returned for unbalanced quotes / trailing escapes.
var ErrShlex = errors.New("shlex: unbalanced quoting")

// ShlexSplit mimics Python shlex.split(s, comments=False, posix=True).
func ShlexSplit(s string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			i++
		case c == '\\':
			if i+1 >= len(s) {
				return nil, ErrShlex
			}
			cur.WriteByte(s[i+1])
			inToken = true
			i += 2
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, ErrShlex
			}
			cur.WriteString(s[i+1 : i+1+end])
			inToken = true
			i += end + 2
		case c == '"':
			i++
			closed := false
			for i < len(s) {
				d := s[i]
				if d == '"' {
					closed = true
					i++
					break
				}
				if d == '\\' {
					if i+1 >= len(s) {
						return nil, ErrShlex
					}
					n := s[i+1]
					if n == '"' || n == '\\' {
						cur.WriteByte(n)
					} else {
						cur.WriteByte('\\')
						cur.WriteByte(n)
					}
					i += 2
					continue
				}
				cur.WriteByte(d)
				i++
			}
			if !closed {
				return nil, ErrShlex
			}
			inToken = true
		default:
			cur.WriteByte(c)
			inToken = true
			i++
		}
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

var shlexSafeRE = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// ShlexQuote mimics Python shlex.quote.
func ShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	if shlexSafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ValueForShell normalises newlines to a literal \n and quotes, like
// app.env_value_for_shell.
func ValueForShell(value string) string {
	v := strings.ReplaceAll(value, "\r\n", "\n")
	v = strings.ReplaceAll(v, "\r", "\n")
	v = strings.ReplaceAll(v, "\n", `\n`)
	return ShlexQuote(v)
}

// Line renders KEY=value\n.
func Line(key, value string) (string, error) {
	if !ValidKey(key) {
		return "", fmt.Errorf("Invalid env key: %s", key)
	}
	return key + "=" + ValueForShell(value) + "\n", nil
}

// Read parses the whole file; a missing or unreadable file is an empty map.
func Read(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if k, v, ok := ParseLine(sc.Text()); ok {
			out[k] = v
		}
	}
	return out
}

// Get returns a single key (envutil.sh get_env).
func Get(path, key string) string { return Read(path)[key] }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Write applies updates in place (keeping other lines and comments) and
// replaces the file atomically through a 0600 temp file. Keys are appended in
// the order given by order (falls back to map iteration order when nil).
func Write(path string, updates map[string]string, order []string) error {
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		lines = splitKeepEnds(string(data))
	}
	var out []string
	seen := map[string]bool{}
	for _, line := range lines {
		if k, _, ok := ParseLine(line); ok {
			if v, has := updates[k]; has {
				l, err := Line(k, v)
				if err != nil {
					return err
				}
				out = append(out, l)
				seen[k] = true
				continue
			}
		}
		out = append(out, line)
	}
	if len(out) > 0 && !strings.HasSuffix(out[len(out)-1], "\n") {
		out[len(out)-1] += "\n"
	}
	keys := order
	if keys == nil {
		for k := range updates {
			keys = append(keys, k)
		}
	}
	for _, k := range keys {
		v, has := updates[k]
		if !has || seen[k] {
			continue
		}
		l, err := Line(k, v)
		if err != nil {
			return err
		}
		out = append(out, l)
		seen[k] = true
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".env.%d.%s.tmp", os.Getpid(), randHex(4)))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(strings.Join(out, "")); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

// Upsert is envutil.sh upsert_env: replace the first KEY= line (with
// shlex.quote, no newline folding) or append it.
func Upsert(path, key, value string) error {
	if !ValidKey(key) {
		return fmt.Errorf("envutil: 非法的键名 %q", key)
	}
	line := key + "=" + ShlexQuote(value) + "\n"
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		lines = splitKeepEnds(string(data))
	}
	pat := regexp.MustCompile(`^\s*(?:export\s+)?` + regexp.QuoteMeta(key) + `=`)
	replaced := false
	for i, l := range lines {
		if pat.MatchString(l) {
			lines[i] = line
			replaced = true
			break
		}
	}
	if !replaced {
		if len(lines) > 0 && !strings.HasSuffix(lines[len(lines)-1], "\n") {
			lines[len(lines)-1] += "\n"
		}
		lines = append(lines, line)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".env.%d.%s.tmp", os.Getpid(), randHex(4)))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(strings.Join(lines, "")); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(path, 0o600)
}

// splitKeepEnds is Python str.splitlines(keepends=True) for \n / \r\n.
func splitKeepEnds(s string) []string {
	var out []string
	for len(s) > 0 {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}
