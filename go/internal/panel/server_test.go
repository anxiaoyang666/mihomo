package panel

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

var repoManager = filepath.Join("..", "..", "..", "remote-root", "etc", "mihomo", "manager")

func TestPanelVersionMatchesAppPy(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoManager, "app.py"))
	if err != nil {
		t.Fatal(err)
	}
	if v := ParsePanelVersion(string(data)); v != PanelVersion {
		t.Fatalf("app.py PANEL_VERSION %q != Go PanelVersion %q", v, PanelVersion)
	}
}

// Every Flask route in app.py must exist in the Go mux with the same methods.
func TestAllFlaskRoutesPorted(t *testing.T) {
	data, _ := os.ReadFile(filepath.Join(repoManager, "app.py"))
	re := regexp.MustCompile(`@app\.route\(['"]([^'"]+)['"](?:,\s*methods=\[([^\]]*)\])?`)
	pn := testPanel(t)
	h := pn.Handler()
	matches := re.FindAllStringSubmatch(string(data), -1)
	if len(matches) < 25 {
		t.Fatalf("only %d routes found", len(matches))
	}
	for _, m := range matches {
		path := regexp.MustCompile(`<[^>]+>`).ReplaceAllString(m[1], "x")
		methods := []string{"GET"}
		if m[2] != "" {
			methods = nil
			for _, part := range strings.Split(m[2], ",") {
				methods = append(methods, strings.Trim(strings.TrimSpace(part), `'"`))
			}
		}
		for _, method := range methods {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code == http.StatusNotFound && !strings.HasPrefix(path, "/api/rules/") && !strings.HasPrefix(path, "/api/rule-sync-jobs/") {
				t.Errorf("%s %s → 404", method, m[1])
			}
			if rec.Code == http.StatusMethodNotAllowed {
				t.Errorf("%s %s → 405", method, m[1])
			}
		}
	}
}

func TestTemplatesRender(t *testing.T) {
	for _, name := range []string{"login.html", "index.html"} {
		data, err := os.ReadFile(filepath.Join(repoManager, "templates", name))
		if err != nil {
			t.Fatal(err)
		}
		out, err := RenderTemplate(string(data), map[string]string{"site_name": "<b>站</b>", "panel_version": PanelVersion, "error": "x&y"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(out, "<b>站</b>") || !strings.Contains(out, "&lt;b&gt;站&lt;/b&gt;") {
			t.Fatalf("%s: site_name not escaped", name)
		}
	}
	out, _ := RenderTemplate(`[{{ site_name or "Mihomo" }}]{% if error %}E={{ error }}{% endif %}`, map[string]string{})
	if out != "[Mihomo]" {
		t.Fatalf("got %q", out)
	}
	if _, err := RenderTemplate(`{% for x in y %}`, nil); err == nil {
		t.Fatal("unsupported syntax must error")
	}
}

func TestSessionRoundTripAndTamper(t *testing.T) {
	now := time.Now()
	c, err := EncodeSession("k", map[string]any{"logged_in": true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := DecodeSession("k", c, now); err != nil || s["logged_in"] != true {
		t.Fatalf("decode: %v %v", s, err)
	}
	if _, err := DecodeSession("other", c, now); err == nil {
		t.Fatal("wrong key accepted")
	}
	if _, err := DecodeSession("k", c+"x", now); err == nil {
		t.Fatal("tampered cookie accepted")
	}
	if _, err := DecodeSession("k", c, now.Add(31*24*time.Hour)); err == nil {
		t.Fatal("expired cookie accepted")
	}
}

func authedPanel(t *testing.T) (*Panel, http.Handler, *http.Cookie) {
	t.Helper()
	pn := testPanel(t)
	os.MkdirAll(filepath.Join(pn.P.ManagerDir, "templates"), 0o755)
	for _, n := range []string{"login.html", "index.html"} {
		data, _ := os.ReadFile(filepath.Join(repoManager, "templates", n))
		os.WriteFile(filepath.Join(pn.P.ManagerDir, "templates", n), data, 0o644)
	}
	hash, _ := HashPassword("s3cret-pass")
	os.WriteFile(pn.P.EnvFile, []byte("WEB_USER=admin\nWEB_SECRET='"+hash+"'\nRULE_SYNC_TOKEN=tok\n"), 0o600)
	os.Unsetenv("WEB_USER")
	os.Unsetenv("WEB_SECRET")
	pn.EnsureSessionSecret()
	h := pn.Handler()
	form := url.Values{"username": {"admin"}, "password": {"s3cret-pass"}}
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "session" {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Expires.IsZero() {
		t.Fatalf("session cookie = %+v", cookie)
	}
	return pn, h, cookie
}

func do(h http.Handler, method, path, body string, cookie *http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthMiddleware(t *testing.T) {
	_, h, cookie := authedPanel(t)
	if rec := do(h, "GET", "/api/status", "", nil, nil); rec.Code != 401 {
		t.Fatalf("unauth api %d", rec.Code)
	}
	if rec := do(h, "GET", "/", "", nil, nil); rec.Code != 302 || rec.Header().Get("Location") != "/login" {
		t.Fatalf("unauth page %d", rec.Code)
	}
	if rec := do(h, "GET", "/api/status", "", cookie, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), PanelVersion) {
		t.Fatalf("authed status %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(h, "POST", "/api/control", `{"action":"start"}`, cookie, nil); rec.Code != 403 {
		t.Fatalf("missing XHR %d", rec.Code)
	}
	xhr := map[string]string{"X-Requested-With": "XMLHttpRequest"}
	if rec := do(h, "POST", "/api/control", `{"action":"nope"}`, cookie, xhr); !strings.Contains(rec.Body.String(), "未知指令") {
		t.Fatalf("unknown action %s", rec.Body.String())
	}
	big := `{"content":"` + strings.Repeat("a", MaxContentLength) + `"}`
	if rec := do(h, "POST", "/api/config", big, cookie, xhr); rec.Code != 413 {
		t.Fatalf("oversized body %d", rec.Code)
	}
	if rec := do(h, "GET", "/static/../app.py", "", cookie, nil); rec.Code != 404 {
		t.Fatalf("traversal %d", rec.Code)
	}
	if rec := do(h, "GET", "/api/site-info", "", nil, nil); rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("site-info CORS header missing")
	}
}

func TestRuleSyncTokenAndLoginRateLimit(t *testing.T) {
	_, h, _ := authedPanel(t)
	if rec := do(h, "POST", "/api/rule-sync", `{"token":"bad","rules":{}}`, nil, nil); rec.Code != 403 {
		t.Fatalf("bad token %d", rec.Code)
	}
	if rec := do(h, "POST", "/api/rule-sync", `[1]`, nil, map[string]string{"X-Mosdns-Sync-Token": "tok"}); rec.Code != 400 {
		t.Fatalf("non-object %d", rec.Code)
	}
	codes := []int{}
	for i := 0; i < LoginMaxFailures+1; i++ {
		req := httptest.NewRequest("POST", "/login", strings.NewReader("username=admin&password=x"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		codes = append(codes, rec.Code)
	}
	if codes[0] != 401 || codes[len(codes)-1] != 429 {
		t.Fatalf("login codes %v", codes)
	}
}

func TestAccountChangeRotatesSession(t *testing.T) {
	pn, h, cookie := authedPanel(t)
	xhr := map[string]string{"X-Requested-With": "XMLHttpRequest"}
	rec := do(h, "POST", "/api/account", `{"current_password":"s3cret-pass","web_user":"admin2","web_secret":"new-password-1","web_secret_confirm":"new-password-1"}`, cookie, xhr)
	if !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("account: %s", rec.Body.String())
	}
	defer os.Unsetenv("WEB_USER")
	defer os.Unsetenv("WEB_SECRET")
	if rec := do(h, "GET", "/api/status", "", cookie, nil); rec.Code != 401 {
		t.Fatalf("old session still valid: %d", rec.Code)
	}
	env := pn.ReadEnv()
	if env["WEB_USER"] != "admin2" || !PasswordIsHashed(env["WEB_SECRET"]) || env["WEB_PASSWORD_STRONG"] != "true" {
		t.Fatalf("env = %v", env)
	}
	if !pn.CheckCreds("admin2", "new-password-1") {
		t.Fatal("new credentials rejected")
	}
}
