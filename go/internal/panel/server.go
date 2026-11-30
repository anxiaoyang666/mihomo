package panel

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/anxiaoyang666/mihomo/go/internal/notify"
)

// ---------------------------------------------------------------- templates

var (
	tplIfRE  = regexp.MustCompile(`(?s)\{%\s*if\s+(\w+)\s*%\}(.*?)\{%\s*endif\s*%\}`)
	tplVarRE = regexp.MustCompile(`\{\{\s*(\w+)(?:\s+or\s+"([^"]*)")?\s*\}\}`)
	tplAnyRE = regexp.MustCompile(`\{\{|\{%`)
)

// RenderTemplate renders the Jinja subset used by manager/templates:
// {{ name }}, {{ name or "default" }} and {% if name %}...{% endif %}, with
// HTML autoescaping like Flask.
func RenderTemplate(src string, vars map[string]string) (string, error) {
	out := tplIfRE.ReplaceAllStringFunc(src, func(m string) string {
		sub := tplIfRE.FindStringSubmatch(m)
		if vars[sub[1]] != "" {
			return sub[2]
		}
		return ""
	})
	out = tplVarRE.ReplaceAllStringFunc(out, func(m string) string {
		sub := tplVarRE.FindStringSubmatch(m)
		v := vars[sub[1]]
		if v == "" {
			v = sub[2]
		}
		return html.EscapeString(v)
	})
	if loc := tplAnyRE.FindStringIndex(out); loc != nil {
		end := loc[0] + 60
		if end > len(out) {
			end = len(out)
		}
		return "", fmt.Errorf("unsupported template syntax near %q", out[loc[0]:end])
	}
	return out, nil
}

func (pn *Panel) render(w http.ResponseWriter, name string, status int, vars map[string]string) {
	data, err := os.ReadFile(filepath.Join(pn.P.ManagerDir, "templates", name))
	var body string
	if err == nil {
		body, err = RenderTemplate(string(data), vars)
	}
	if err != nil {
		pn.logf("ERROR", "渲染模板 %s 失败：%v", name, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	io.WriteString(w, body)
}

// ---------------------------------------------------------------- helpers

type reqCtx struct {
	session map[string]any
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(jsonMarshal(v))
	w.Write([]byte("\n"))
}

var errTooLarge = errors.New("request entity too large")

// readBody reads the request body within MAX_CONTENT_LENGTH.
func readBody(r *http.Request) ([]byte, error) {
	if r.ContentLength > MaxContentLength {
		return nil, errTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxContentLength+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxContentLength {
		return nil, errTooLarge
	}
	return data, nil
}

func isJSONMime(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	return mt == "application/json" || (strings.HasPrefix(mt, "application/") && strings.HasSuffix(mt, "+json"))
}

// getJSON is request.get_json(silent=True): any JSON value, or nil.
func getJSON(r *http.Request) (any, error) {
	if !isJSONMime(r) {
		return nil, nil
	}
	data, err := readBody(r)
	if err != nil {
		return nil, err
	}
	var v any
	if json.Unmarshal(data, &v) != nil {
		return nil, nil
	}
	return v, nil
}

// jsonBody only accepts an object; anything else is {}.
func jsonBody(r *http.Request) (M, error) {
	v, err := getJSON(r)
	if err != nil {
		return nil, err
	}
	if m, ok := v.(map[string]any); ok {
		return m, nil
	}
	return M{}, nil
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "unknown"
	}
	return host
}

func hostURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/"
}

func tooLarge(w http.ResponseWriter) {
	http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
}

type handler func(w http.ResponseWriter, r *http.Request, c *reqCtx)

// withSession loads the cookie and refreshes a permanent session like
// SESSION_REFRESH_EACH_REQUEST.
func (pn *Panel) withSession(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := &reqCtx{session: pn.loadSession(r)}
		if c.session["_permanent"] == true {
			pn.writeSession(w, c.session)
		}
		h(w, r, c)
	}
}

// loginRequired is the app.py decorator: 401 for /api, redirect otherwise,
// and X-Requested-With for writes under /api.
func (pn *Panel) loginRequired(h handler) http.HandlerFunc {
	return pn.withSession(func(w http.ResponseWriter, r *http.Request, c *reqCtx) {
		isAPI := strings.HasPrefix(r.URL.Path, "/api")
		if c.session["logged_in"] != true {
			if isAPI {
				writeJSON(w, 401, M{"error": "Unauthorized"})
				return
			}
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		switch r.Method {
		case "GET", "HEAD", "OPTIONS":
		default:
			if isAPI && r.Header.Get("X-Requested-With") != "XMLHttpRequest" {
				writeJSON(w, 403, M{"success": false, "message": "缺少 X-Requested-With 请求头"})
				return
			}
		}
		h(w, r, c)
	})
}

// ---------------------------------------------------------------- routes

// Handler builds the HTTP routes of app.py.
func (pn *Panel) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", pn.withSession(pn.handleLoginGet))
	mux.HandleFunc("POST /login", pn.withSession(pn.handleLoginPost))
	mux.HandleFunc("POST /logout", pn.withSession(pn.handleLogout))
	mux.HandleFunc("GET /{$}", pn.withSession(pn.handleIndex))
	mux.HandleFunc("GET /api/site-info", pn.handleSiteInfo)
	mux.HandleFunc("GET /static/", pn.handleStatic)

	auth := func(pattern string, h handler) { mux.HandleFunc(pattern, pn.loginRequired(h)) }
	auth("GET /api/status", pn.handleStatus)
	auth("GET /api/overview", func(w http.ResponseWriter, r *http.Request, c *reqCtx) { writeJSON(w, 200, pn.collectOverview()) })
	auth("GET /api/notify-log", func(w http.ResponseWriter, r *http.Request, c *reqCtx) {
		writeJSON(w, 200, M{"items": pn.recentNotifications(15)})
	})
	auth("GET /api/devices", func(w http.ResponseWriter, r *http.Request, c *reqCtx) {
		writeJSON(w, 200, pn.DevicesSnapshot(pn.nowInt()))
	})
	auth("POST /api/devices/reset", pn.handleDevicesReset)
	auth("POST /api/devices/{ip}/note", pn.handleDeviceNote)
	auth("GET /api/devices/{ip}/apps", func(w http.ResponseWriter, r *http.Request, c *reqCtx) {
		payload, status := pn.deviceApps(r.PathValue("ip"), pn.nowInt())
		writeJSON(w, status, payload)
	})
	auth("GET /api/ikuai-settings", func(w http.ResponseWriter, r *http.Request, c *reqCtx) { writeJSON(w, 200, pn.ikuaiSettingsPayload()) })
	auth("POST /api/ikuai-settings", pn.handleIkuaiSettingsPost)
	auth("POST /api/ikuai-test", pn.handleIkuaiTest)
	auth("GET /api/panel-upgrade-source", func(w http.ResponseWriter, r *http.Request, c *reqCtx) { writeJSON(w, 200, pn.panelUpgradeState()) })
	auth("GET /api/auto-update", func(w http.ResponseWriter, r *http.Request, c *reqCtx) {
		writeJSON(w, 200, pn.autoUpdateStatusPayload())
	})
	auth("POST /api/auto-update/settings", pn.handleAutoUpdateSettings)
	auth("POST /api/auto-update/check", pn.handleAutoUpdateCheck)
	auth("POST /api/auto-update/run", pn.handleAutoUpdateRun)
	auth("POST /api/control", pn.handleControl)
	auth("GET /api/config", pn.handleConfigGet)
	auth("POST /api/config", pn.handleConfigPost)
	auth("GET /api/logs", pn.handleLogs)
	auth("POST /api/account", pn.handleAccount)
	auth("GET /api/security-status", func(w http.ResponseWriter, r *http.Request, c *reqCtx) { writeJSON(w, 200, pn.securityStatus()) })
	auth("GET /api/rule-sync-settings", func(w http.ResponseWriter, r *http.Request, c *reqCtx) {
		s := pn.readSyncSettings()
		s["load_mode"] = pn.syncLoadModeLabel()
		writeJSON(w, 200, s)
	})
	auth("POST /api/rule-sync-settings", pn.handleRuleSyncSettingsPost)
	auth("POST /api/rule-sync-test", pn.handleRuleSyncTest)
	mux.HandleFunc("POST /api/rule-sync", pn.handleRuleSync)
	auth("GET /api/rules/{id}", pn.handleRulesGet)
	auth("POST /api/rules/{id}", pn.handleRulesPost)
	auth("GET /api/rule-sync-jobs/{id}", pn.handleSyncJob)
	auth("GET /api/settings", pn.handleSettingsGet)
	auth("POST /api/settings", pn.handleSettingsPost)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ServeMux answers "/a/../b" with a redirect to "/b"; Flask/werkzeug
		// just 404s such paths, so do the same.
		p := r.URL.Path
		if strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") || strings.Contains(p, "/./") || strings.HasSuffix(p, "/.") {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (pn *Panel) siteName() string { return pn.ReadEnv()["SITE_NAME"] }

func (pn *Panel) handleLoginGet(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	if c.session["logged_in"] == true {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	pn.render(w, "login.html", 200, map[string]string{"site_name": pn.siteName()})
}

func (pn *Panel) handleLoginPost(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxContentLength)
	if err := r.ParseForm(); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			tooLarge(w)
			return
		}
	}
	ip := clientIP(r)
	if wait := pn.loginLocked(ip); wait > 0 {
		pn.render(w, "login.html", 429, map[string]string{"site_name": pn.siteName(), "error": fmt.Sprintf("登录失败次数过多，请 %d 秒后再试", wait)})
		return
	}
	if pn.CheckCreds(r.PostForm.Get("username"), r.PostForm.Get("password")) {
		pn.clearLoginFailures(ip)
		c.session["logged_in"] = true
		c.session["_permanent"] = true
		pn.writeSession(w, c.session)
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	failures := pn.recordLoginFailure(ip)
	pn.logf("WARNING", "登录失败 ip=%s 连续失败 %d 次", ip, failures)
	pn.render(w, "login.html", 401, map[string]string{"site_name": pn.siteName(), "error": "用户名或密码错误"})
}

func (pn *Panel) handleLogout(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	delete(c.session, "logged_in")
	pn.writeSession(w, c.session)
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (pn *Panel) handleIndex(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	if c.session["logged_in"] == true {
		pn.render(w, "index.html", 200, map[string]string{"panel_version": PanelVersion, "site_name": pn.siteName()})
		return
	}
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (pn *Panel) handleSiteInfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, 200, M{"site_name": pn.siteName()})
}

func (pn *Panel) handleStatic(w http.ResponseWriter, r *http.Request) {
	root := filepath.Join(pn.P.ManagerDir, "static")
	rel := strings.TrimPrefix(r.URL.Path, "/static/")
	clean := filepath.Clean("/" + rel)
	if rel == "" || strings.Contains(rel, "\x00") || clean == "/" {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(root, clean)
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, full)
}

func (pn *Panel) handleStatus(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	writeJSON(w, 200, M{"running": pn.isServiceActive("mihomo"), "panel_version": PanelVersion})
}

func (pn *Panel) handleDevicesReset(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	if err := pn.resetDeviceTotals(); err != nil {
		writeJSON(w, 200, M{"success": false, "message": "清零失败：" + err.Error()})
		return
	}
	writeJSON(w, 200, M{"success": true, "message": "设备流量统计已清零"})
}

func (pn *Panel) handleDeviceNote(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	raw, has := body["note"]
	if !has {
		raw = ""
	}
	note, ok := raw.(string)
	if !ok {
		writeJSON(w, 400, M{"success": false, "message": "备注必须是文本"})
		return
	}
	okSave, msg, err := pn.setDeviceNote(r.PathValue("ip"), note)
	if err != nil {
		writeJSON(w, 200, M{"success": false, "message": "保存备注失败：" + err.Error()})
		return
	}
	writeJSON(w, 200, M{"success": okSave, "message": msg})
}

func (pn *Panel) handleIkuaiSettingsPost(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	ok, msg := pn.saveIkuaiSettings(body)
	out := pn.ikuaiSettingsPayload()
	out["success"], out["message"] = ok, msg
	writeJSON(w, 200, out)
}

func (pn *Panel) handleIkuaiTest(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	ok, msg := pn.testIkuaiConnection(body)
	writeJSON(w, 200, M{"success": ok, "message": msg})
}

func (pn *Panel) handleAutoUpdateSettings(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	ok, msg, s := validateAutoUpdateSettings(body)
	if !ok {
		writeJSON(w, 200, M{"success": false, "message": msg})
		return
	}
	if !pn.tryConfigLock() {
		writeJSON(w, 200, M{"success": false, "message": BusyMessage})
		return
	}
	updates, order := autoUpdateEnvUpdates(s)
	werr := pn.WriteEnv(updates, order...)
	cronOK, cronMsg := false, ""
	if werr == nil {
		cronOK, cronMsg = pn.applyAutoUpdateCron(s)
	}
	pn.configUnlock()
	if werr != nil {
		writeJSON(w, 500, M{"success": false, "message": werr.Error()})
		return
	}
	if !cronOK {
		writeJSON(w, 200, M{"success": false, "message": "设置已写入 .env，但定时任务更新失败：\n" + cronMsg})
		return
	}
	state := "已关闭自动更新"
	if s.Enabled {
		state = fmt.Sprintf("每天 %s（服务器时间）自动检查", s.Time)
	}
	writeJSON(w, 200, M{"success": true, "message": "自动更新设置已保存：" + state, "settings": s})
}

func (pn *Panel) handleAutoUpdateCheck(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	if AutoUpdateLockBusy("") {
		writeJSON(w, 200, M{"success": false, "message": "自动更新正在运行中，请稍后再检查。"})
		return
	}
	ok, report := pn.runAutoUpdateDryRun()
	if _, isMap := report.(map[string]any); !isMap {
		writeJSON(w, 200, M{"success": false, "message": report})
		return
	}
	msg := "检查未全部成功"
	if ok {
		msg = "检查完成（未安装任何东西）"
	}
	writeJSON(w, 200, M{"success": ok, "message": msg, "report": report})
}

func (pn *Panel) handleAutoUpdateRun(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	if !pn.tryConfigLock() {
		writeJSON(w, 200, M{"success": false, "message": BusyMessage})
		return
	}
	defer pn.configUnlock()
	if AutoUpdateLockBusy("") {
		writeJSON(w, 200, M{"success": false, "message": "自动更新已经在运行中。"})
		return
	}
	started := unixNow()
	ok, msg := pn.spawnAutoUpdate()
	writeJSON(w, 200, M{"success": ok, "message": msg, "started_at": started})
}

func (pn *Panel) handleControl(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	action, _ := body["action"].(string)
	actions := map[string][]string{
		"start":       {"systemctl", "start", "mihomo"},
		"stop":        {"systemctl", "stop", "mihomo"},
		"restart":     {"systemctl", "restart", "mihomo"},
		"fix_logs":    {"systemctl", "restart", "mihomo"},
		"update_sub":  {"bash", filepath.Join(pn.P.ScriptDir, "update_subscription.sh")},
		"update_geo":  {"bash", filepath.Join(pn.P.ScriptDir, "update_geo.sh")},
		"net_init":    {"bash", filepath.Join(pn.P.ScriptDir, "gateway_init.sh")},
		"test_notify": {"bash", filepath.Join(pn.P.ScriptDir, "notify.sh"), "--event", "info", "通知测试", "通知通道正常"},
	}
	cmd, known := actions[action]
	if action != "upgrade_panel" && !known {
		writeJSON(w, 200, M{"success": false, "message": "未知指令"})
		return
	}
	if !pn.tryConfigLock() {
		writeJSON(w, 200, M{"success": false, "message": BusyMessage})
		return
	}
	defer pn.configUnlock()
	if action == "upgrade_panel" {
		ok, msg, reload := pn.UpgradePanel()
		after := 0
		if reload {
			after = 5
		}
		writeJSON(w, 200, M{"success": ok, "message": msg, "reload_after": after})
		return
	}
	ok, out := pn.runArgs(180*time.Second, cmd...)
	if action == "test_notify" {
		ok = ok && strings.Contains(out, "已发送") && !strings.Contains(out, "发送失败")
	}
	writeJSON(w, 200, M{"success": ok, "message": out})
}

func (pn *Panel) handleConfigGet(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	content := ""
	if data, err := os.ReadFile(pn.P.ConfigFile); err == nil {
		content = string(data)
	}
	writeJSON(w, 200, M{"content": content})
}

func (pn *Panel) handleConfigPost(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	raw := body["content"]
	if !pyTruthy(raw) {
		raw = ""
	}
	content, ok := raw.(string)
	if !ok {
		writeJSON(w, 400, M{"success": false, "message": "配置内容必须是文本"})
		return
	}
	if !pn.tryConfigLock() {
		writeJSON(w, 200, M{"success": false, "message": BusyMessage})
		return
	}
	defer pn.configUnlock()
	exists := fileExists(pn.P.ConfigFile)
	if exists && configTextKey(content) == configTextKey(pn.readConfigText()) {
		writeJSON(w, 200, M{"success": true, "unchanged": true, "message": ConfigUnchangedMsg})
		return
	}
	tmp, err := pn.writeTmpConfig(content, ".webcheck")
	if err != nil {
		writeJSON(w, 200, M{"success": false, "message": err.Error()})
		return
	}
	defer func() {
		if tmp != "" {
			removeQuietly(tmp)
		}
	}()
	if ok, msg := pn.validateConfig(tmp); !ok {
		writeJSON(w, 200, M{"success": false, "message": "配置校验失败，未保存：\n" + msg})
		return
	}
	oldText := ""
	if exists {
		if err := os.MkdirAll(pn.P.BackupDir, 0o755); err != nil {
			writeJSON(w, 200, M{"success": false, "message": err.Error()})
			return
		}
		if err := copyFile2(pn.P.ConfigFile, filepath.Join(pn.P.BackupDir, "config_"+stamp()+".yaml")); err != nil {
			writeJSON(w, 200, M{"success": false, "message": err.Error()})
			return
		}
		pn.pruneConfigBackups(0)
		oldText = pn.readConfigText()
	}
	if err := os.Rename(tmp, pn.P.ConfigFile); err != nil {
		writeJSON(w, 200, M{"success": false, "message": err.Error()})
		return
	}
	tmp = ""
	okApply, msg, action := pn.ApplyConfigChange(oldText, content)
	if !okApply {
		msg = "配置已保存，但" + msg
	}
	writeJSON(w, 200, M{"success": okApply, "message": msg, "action": action})
}

func (pn *Panel) handleLogs(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	q := r.URL.Query()
	source := "core"
	if q.Has("source") {
		source = q.Get("source")
	}
	level := q.Get("level")
	switch level {
	case "error", "warn", "info", "debug":
	default:
		level = ""
	}
	query := strings.TrimSpace(truncRunes(q.Get("q"), 100))
	logs, note := pn.readLogView(source, level, query, logViewLines)
	writeJSON(w, 200, M{"logs": logs, "note": note, "source": source})
}

func (pn *Panel) handleAccount(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	data, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	pn.EnsureWebSecretHashed()
	_, validPass := pn.webCredentials()
	if validPass == "" {
		writeJSON(w, 200, M{"success": false, "message": "服务端未配置 WEB_SECRET，请先在 .env 里设置账号。"})
		return
	}
	current := strOr(data["current_password"])
	newUser := strings.TrimSpace(strOr(data["web_user"]))
	newPass := strOr(data["web_secret"])
	confirm := strOr(data["web_secret_confirm"])
	if !CheckPasswordValue(validPass, current) {
		writeJSON(w, 200, M{"success": false, "message": "当前密码不正确。"})
		return
	}
	if !IsValidWebUsername(newUser) {
		writeJSON(w, 200, M{"success": false, "message": "用户名只能使用 3-32 位字母、数字、下划线、点或短横线。"})
		return
	}
	updates := map[string]string{"WEB_USER": newUser}
	order := []string{"WEB_USER"}
	if newPass != "" {
		if runeLen(newPass) < 6 {
			writeJSON(w, 200, M{"success": false, "message": "新密码至少需要 6 位。"})
			return
		}
		if newPass != confirm {
			writeJSON(w, 200, M{"success": false, "message": "两次输入的新密码不一致。"})
			return
		}
		hashed, err := HashPassword(newPass)
		if err != nil || !PasswordIsHashed(hashed) {
			writeJSON(w, 200, M{"success": false, "message": "无法安全保存新密码，原密码未修改。"})
			return
		}
		strong := "false"
		if PasswordIsStrong(newPass) {
			strong = "true"
		}
		updates["WEB_SECRET"], updates["WEB_PASSWORD_STRONG"] = hashed, strong
		order = append(order, "WEB_SECRET", "WEB_PASSWORD_STRONG")
	}
	if err := pn.WriteEnv(updates, order...); err != nil {
		writeJSON(w, 500, M{"success": false, "message": err.Error()})
		return
	}
	os.Setenv("WEB_USER", newUser)
	if v, ok := updates["WEB_SECRET"]; ok {
		os.Setenv("WEB_SECRET", v)
	}
	if _, err := pn.RotateSessionSecret(); err != nil {
		pn.logf("WARNING", "轮换会话密钥失败：%v", err)
	}
	pn.writeSession(w, map[string]any{})
	writeJSON(w, 200, M{"success": true, "message": "账号已更新，请使用新凭据重新登录。", "reload_after": 1})
}

func (pn *Panel) handleRuleSyncSettingsPost(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	ok, msg := pn.writeSyncSettings(body)
	out := pn.readSyncSettings()
	out["success"], out["message"], out["load_mode"] = ok, msg, pn.syncLoadModeLabel()
	writeJSON(w, 200, out)
}

func (pn *Panel) handleRuleSyncTest(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	ok, msg, results := pn.testSyncPeers(body, hostURL(r))
	writeJSON(w, 200, M{"success": ok, "message": msg, "results": results})
}

func syncTokenMatches(provided, expected string) bool {
	if expected == "" || provided == "" {
		return false
	}
	return hmacEqual(provided, expected)
}

func (pn *Panel) handleRuleSync(w http.ResponseWriter, r *http.Request) {
	expected := pn.ReadEnv()["RULE_SYNC_TOKEN"]
	header := r.Header.Get("X-Mosdns-Sync-Token")
	if header != "" && !syncTokenMatches(header, expected) {
		writeJSON(w, 403, M{"success": false, "message": "同步密钥错误"})
		return
	}
	v, err := getJSON(r)
	if err != nil {
		tooLarge(w)
		return
	}
	data, ok := v.(map[string]any)
	if !ok {
		writeJSON(w, 400, M{"success": false, "message": "请求体必须是 JSON 对象"})
		return
	}
	provided := header
	if provided == "" {
		provided = strOr(data["token"])
	}
	if !syncTokenMatches(provided, expected) {
		writeJSON(w, 403, M{"success": false, "message": "同步密钥错误"})
		return
	}
	okApply, msg := pn.ApplySyncedRules(data["rules"])
	writeJSON(w, 200, M{"success": okApply, "message": msg})
}

var ruleSummaries = map[string]string{
	"force-cn":   "这些域名会写入 mihomo 规则顶部并强制 DIRECT。",
	"force-home": "这些域名会写入 mihomo 规则顶部并强制走「🏠 家宽」策略组。",
	"force-nocn": "这些域名会写入 mihomo 规则顶部并强制走代理策略组。",
}

func (pn *Panel) handleRulesGet(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	id := r.PathValue("id")
	if !isSyncableRule(id) {
		writeJSON(w, 404, M{"success": false, "message": "未知规则文件"})
		return
	}
	writeJSON(w, 200, M{
		"id": id, "label": RuleLabels[id], "summary": ruleSummaries[id], "format": "每行一个域名，例如 example.com",
		"examples": []string{"example.com", "full.example.com"}, "content": pn.readMihomoSyncRules(nil)[id],
	})
}

func (pn *Panel) handleRulesPost(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	id := r.PathValue("id")
	if !isSyncableRule(id) {
		writeJSON(w, 404, M{"success": false, "message": "未知规则文件"})
		return
	}
	body, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	content, has := body["content"]
	if !has {
		content = ""
	}
	if !pn.tryConfigLock() {
		writeJSON(w, 200, M{"success": false, "message": BusyMessage})
		return
	}
	saved, saveMsg, action := pn.saveRuleContentLocked(id, content)
	var ok bool
	var message string
	switch {
	case !saved:
		pn.configUnlock()
		writeJSON(w, 200, M{"success": false, "message": saveMsg})
		return
	case action == "restart":
		var out string
		ok, out = pn.restartMihomo()
		if ok {
			message = "规则已保存并重启 mihomo"
			if saveMsg != "已写入规则集配置（本次需重启 mihomo）" {
				message += "（" + saveMsg + "）"
			}
		} else {
			message = "规则已保存，但 mihomo 重启失败：\n" + out
		}
	case action == "unchanged":
		ok, message = true, saveMsg
	default:
		ok, message = true, "规则已保存，"+saveMsg
	}
	pn.configUnlock()
	var job any
	if ok {
		jobID, syncMsg := pn.startBroadcast(id, content, hostURL(r))
		if jobID != "" {
			job = jobID
			message += "；" + syncMsg
		} else if syncMsg != "" {
			message += "\n\n" + syncMsg
		}
	}
	writeJSON(w, 200, M{"success": ok, "message": message, "sync_job": job})
}

func (pn *Panel) handleSyncJob(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	id := r.PathValue("id")
	job := pn.findSyncJob(id)
	if job == nil && id != "latest" {
		writeJSON(w, 404, M{"success": false, "message": "同步任务不存在或已过期"})
		return
	}
	writeJSON(w, 200, M{"success": true, "job": job})
}

func envDefault(env map[string]string, key, def string) string {
	if v, ok := env[key]; ok {
		return v
	}
	return def
}

func (pn *Panel) handleSettingsGet(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	e := pn.ReadEnv()
	subSched := CronToMode(envDefault(e, "CRON_SUB_SCHED", "0 5 * * *"), "05:00")
	geoSched := CronToMode(envDefault(e, "CRON_GEO_SCHED", "0 4 * * *"), "04:00")
	localEff, localAuto, _ := pn.effectiveLocalNetworks(e["LOCAL_CIDR"])
	webUser := os.Getenv("WEB_USER")
	if webUser == "" {
		webUser = e["WEB_USER"]
	}
	writeJSON(w, 200, M{
		"web_user": webUser, "web_port": envDefault(e, "WEB_PORT", "7838"),
		"config_mode": envDefault(e, "CONFIG_MODE", "airport"), "sub_url_raw": e["SUB_URL_RAW"],
		"sub_url_airport": strings.ReplaceAll(e["SUB_URL_AIRPORT"], `\n`, "\n"),
		"notify_api":      e["NOTIFY_API"] == "true", "api_url": e["NOTIFY_API_URL"], "notify_api_url": e["NOTIFY_API_URL"],
		"site_name": e["SITE_NAME"], "site_name_default": notify.DefaultSiteName,
		"local_cidr": e["LOCAL_CIDR"], "local_networks_effective": localEff, "local_networks_auto": localAuto,
		"cron_sub_enabled": e["CRON_SUB_ENABLED"] == "true",
		"cron_sub_sched":   envDefault(e, "CRON_SUB_SCHED", "0 5 * * *"), "cron_sub_schedule": envDefault(e, "CRON_SUB_SCHED", "0 5 * * *"),
		"cron_sub_mode": envDefault(e, "CRON_SUB_MODE", subSched["mode"].(string)), "cron_sub_time": envDefault(e, "CRON_SUB_TIME", subSched["time"].(string)),
		"cron_geo_enabled": e["CRON_GEO_ENABLED"] == "true",
		"cron_geo_sched":   envDefault(e, "CRON_GEO_SCHED", "0 4 * * *"), "cron_geo_schedule": envDefault(e, "CRON_GEO_SCHED", "0 4 * * *"),
		"cron_geo_mode": envDefault(e, "CRON_GEO_MODE", geoSched["mode"].(string)), "cron_geo_time": envDefault(e, "CRON_GEO_TIME", geoSched["time"].(string)),
		"timezone": ServerTimezoneInfo(time.Now()),
	})
}

func (pn *Panel) handleSettingsPost(w http.ResponseWriter, r *http.Request, c *reqCtx) {
	d, err := jsonBody(r)
	if err != nil {
		tooLarge(w)
		return
	}
	current := pn.ReadEnv()
	updates := map[string]string{}
	var order []string
	set := func(k, v string) {
		if _, ok := updates[k]; !ok {
			order = append(order, k)
		}
		updates[k] = v
	}
	if v, ok := d["config_mode"]; ok {
		mode := "airport"
		if v == "raw" || v == "airport" {
			mode = v.(string)
		}
		set("CONFIG_MODE", mode)
	}
	if v, ok := d["sub_url_raw"]; ok {
		set("SUB_URL_RAW", strOr(v))
	}
	if v, ok := d["sub_url_airport"]; ok {
		text := strOr(v)
		if l, isList := v.([]any); isList {
			parts := make([]string, len(l))
			for i, it := range l {
				parts[i] = str(it)
			}
			text = strings.Join(parts, "\n")
		}
		set("SUB_URL_AIRPORT", strings.ReplaceAll(text, "\n", `\n`))
	}
	if v, ok := d["notify_api"]; ok {
		set("NOTIFY_API", strings.ToLower(fmt.Sprint(isTrue(v))))
	}
	_, a1 := d["api_url"]
	_, a2 := d["notify_api_url"]
	if a1 || a2 {
		set("NOTIFY_API_URL", strOr(firstTruthy(d, "api_url", "notify_api_url")))
	}
	if v, ok := d["site_name"]; ok {
		okName, name, msg := notify.ValidateSiteName(strOr(v))
		if !okName {
			writeJSON(w, 400, M{"success": false, "message": msg})
			return
		}
		set("SITE_NAME", name)
	}
	if v, ok := d["local_cidr"]; ok {
		nets, msg := normalizeLocalNetworksAny(v)
		if msg != "" {
			writeJSON(w, 400, M{"success": false, "message": "本地直连网段：" + msg})
			return
		}
		set("LOCAL_CIDR", strings.Join(nets, ","))
	}
	type cronJob struct {
		id, schedule, script, log string
		enabled                   bool
	}
	var jobs []cronJob
	for _, spec := range []struct{ kind, id, defCron, defTime, script, log string }{
		{"sub", "# JOB_SUB", "0 5 * * *", "05:00", "update_subscription.sh", pn.P.SubscriptionLog},
		{"geo", "# JOB_GEO", "0 4 * * *", "04:00", "update_geo.sh", pn.P.GeoLog},
	} {
		any := false
		for _, name := range []string{"enabled", "mode", "time", "sched", "schedule"} {
			if _, ok := d["cron_"+spec.kind+"_"+name]; ok {
				any = true
			}
		}
		if !any {
			continue
		}
		prefix := "CRON_" + strings.ToUpper(spec.kind) + "_"
		enabled := current[prefix+"ENABLED"] == "true"
		if v, ok := d["cron_"+spec.kind+"_enabled"]; ok {
			enabled = isTrue(v)
		}
		mode := envDefault(current, prefix+"MODE", "daily")
		if v, ok := d["cron_"+spec.kind+"_mode"]; ok {
			mode = str(v)
		}
		timeValue := envDefault(current, prefix+"TIME", spec.defTime)
		if v, ok := d["cron_"+spec.kind+"_time"]; ok {
			timeValue = str(v)
		}
		advanced := strOr(firstTruthy(d, "cron_"+spec.kind+"_sched", "cron_"+spec.kind+"_schedule"))
		if advanced == "" {
			advanced = current[prefix+"SCHED"]
		}
		if advanced == "" {
			advanced = spec.defCron
		}
		schedule := BuildSchedule(mode, timeValue, advanced, spec.defCron)
		set(prefix+"ENABLED", strings.ToLower(fmt.Sprint(enabled)))
		set(prefix+"SCHED", schedule)
		set(prefix+"MODE", mode)
		set(prefix+"TIME", timeValue)
		jobs = append(jobs, cronJob{spec.id, schedule, spec.script, spec.log, enabled})
	}
	if len(updates) > 0 {
		if err := pn.WriteEnv(updates, order...); err != nil {
			writeJSON(w, 500, M{"success": false, "message": err.Error()})
			return
		}
	}
	var cronErrors []string
	for _, j := range jobs {
		cmd := fmt.Sprintf("bash %s/%s >> %s 2>&1", pn.P.ScriptDir, j.script, j.log)
		if ok, msg := pn.UpdateCron(j.id, j.schedule, cmd, j.enabled); !ok {
			cronErrors = append(cronErrors, msg)
		}
	}
	if ok, msg := pn.EnsureAutoUpdateCron(); !ok {
		cronErrors = append(cronErrors, msg)
	}
	if len(cronErrors) > 0 {
		writeJSON(w, 200, M{"success": false, "message": "设置已写入 .env，但定时任务更新失败：\n" + strings.Join(cronErrors, "\n")})
		return
	}
	writeJSON(w, 200, M{"success": true, "message": "配置已成功保存！"})
}

func hmacEqual(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
