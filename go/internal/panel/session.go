package panel

import (
	"bytes"
	"compress/zlib"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// Flask-compatible signed session cookie (itsdangerous URLSafeTimedSerializer,
// salt "cookie-session", HMAC-SHA1 with hmac key derivation). A browser that
// logged in to the Python panel stays logged in after switching to this
// binary, and the other way round, as long as WEB_SESSION_SECRET is the same.

const (
	sessionCookieName = "session"
	sessionSalt       = "cookie-session"
	sessionMaxAge     = SessionDays * 24 * time.Hour
)

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func b64urlDecode(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	return base64.RawURLEncoding.DecodeString(s)
}

func deriveKey(secret string) []byte {
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(sessionSalt))
	return mac.Sum(nil)
}

func signature(secret string, value []byte) string {
	mac := hmac.New(sha1.New, deriveKey(secret))
	mac.Write(value)
	return b64url(mac.Sum(nil))
}

func intToBytes(n int64) []byte { return new(big.Int).SetInt64(n).Bytes() }

// EncodeSession signs a session dict the way Flask does.
func EncodeSession(secret string, data map[string]any, now time.Time) (string, error) {
	raw, err := json.Marshal(data) // sorted keys, compact
	if err != nil {
		return "", err
	}
	payload := raw
	compressed := false
	var zb bytes.Buffer
	zw := zlib.NewWriter(&zb)
	zw.Write(raw)
	zw.Close()
	if zb.Len() < len(raw)-1 {
		payload, compressed = zb.Bytes(), true
	}
	value := b64url(payload)
	if compressed {
		value = "." + value
	}
	value += "." + b64url(intToBytes(now.Unix()))
	return value + "." + signature(secret, []byte(value)), nil
}

var errBadSession = errors.New("bad session")

// DecodeSession verifies and decodes a Flask session cookie.
func DecodeSession(secret, cookie string, now time.Time) (map[string]any, error) {
	i := strings.LastIndexByte(cookie, '.')
	if i < 0 || secret == "" {
		return nil, errBadSession
	}
	value, sig := cookie[:i], cookie[i+1:]
	if !hmac.Equal([]byte(signature(secret, []byte(value))), []byte(sig)) {
		return nil, errBadSession
	}
	j := strings.LastIndexByte(value, '.')
	if j < 0 {
		return nil, errBadSession
	}
	payload, tsRaw := value[:j], value[j+1:]
	tsb, err := b64urlDecode(tsRaw)
	if err != nil {
		return nil, errBadSession
	}
	ts := new(big.Int).SetBytes(tsb).Int64()
	age := now.Unix() - ts
	if age < 0 || time.Duration(age)*time.Second > sessionMaxAge {
		return nil, errBadSession
	}
	compressed := strings.HasPrefix(payload, ".")
	data, err := b64urlDecode(strings.TrimPrefix(payload, "."))
	if err != nil {
		return nil, errBadSession
	}
	if compressed {
		zr, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, errBadSession
		}
		data, err = io.ReadAll(io.LimitReader(zr, 1<<20))
		if err != nil {
			return nil, errBadSession
		}
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil || out == nil {
		return nil, errBadSession
	}
	return out, nil
}

func (pn *Panel) loadSession(r *http.Request) map[string]any {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return map[string]any{}
	}
	s, err := DecodeSession(pn.sessionKey(), c.Value, time.Now())
	if err != nil {
		return map[string]any{}
	}
	return s
}

func (pn *Panel) writeSession(w http.ResponseWriter, s map[string]any) {
	pn.sessionMu.RLock()
	secure := pn.cookieSecure
	pn.sessionMu.RUnlock()
	h := w.Header()
	var kept []string
	for _, v := range h.Values("Set-Cookie") {
		if !strings.HasPrefix(v, sessionCookieName+"=") {
			kept = append(kept, v)
		}
	}
	h.Del("Set-Cookie")
	for _, v := range kept {
		h.Add("Set-Cookie", v)
	}
	if len(s) == 0 {
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", Expires: time.Unix(0, 0), MaxAge: -1,
			HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
		return
	}
	now := time.Now()
	value, err := EncodeSession(pn.sessionKey(), s, now)
	if err != nil {
		return
	}
	c := &http.Cookie{Name: sessionCookieName, Value: value, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode}
	if s["_permanent"] == true {
		c.Expires = now.Add(sessionMaxAge).UTC()
	}
	http.SetCookie(w, c)
}
