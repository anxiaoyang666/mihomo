package panel

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/scrypt"
)

// ---------------------------------------------------------------- session key

// RotateSessionSecret writes a new WEB_SESSION_SECRET; every session dies.
func (pn *Panel) RotateSessionSecret() (string, error) {
	secret := tokenURLSafe(48)
	if err := pn.WriteEnv(map[string]string{"WEB_SESSION_SECRET": secret}); err != nil {
		return "", err
	}
	pn.sessionMu.Lock()
	pn.secretKey = secret
	pn.sessionMu.Unlock()
	return secret, nil
}

func (pn *Panel) EnsureSessionSecret() {
	env := pn.ReadEnv()
	secret := pn.envOverride(env, "WEB_SESSION_SECRET")
	if secret == "" || secret == "mihomo-manager-secret" {
		var err error
		secret, err = pn.RotateSessionSecret()
		if err != nil {
			pn.logf("WARNING", "写入 WEB_SESSION_SECRET 失败：%v", err)
			secret = tokenURLSafe(48)
		}
	}
	pn.sessionMu.Lock()
	pn.secretKey = secret
	pn.sessionMu.Unlock()
}

func (pn *Panel) sessionKey() string {
	pn.sessionMu.RLock()
	defer pn.sessionMu.RUnlock()
	return pn.secretKey
}

// MigrateCronCommands rewrites old >/dev/null cron lines to log files.
func (pn *Panel) MigrateCronCommands() bool {
	rewrites := [][2]string{
		{"update_subscription.sh >/dev/null 2>&1 # JOB_SUB", "update_subscription.sh >> " + pn.P.SubscriptionLog + " 2>&1 # JOB_SUB"},
		{"update_geo.sh >/dev/null 2>&1 # JOB_GEO", "update_geo.sh >> " + pn.P.GeoLog + " 2>&1 # JOB_GEO"},
	}
	res := pn.Run([]string{"crontab", "-l"}, "", 15*time.Second)
	out := res.Stdout
	if !res.OK || out == "" {
		return false
	}
	updated := out
	for _, r := range rewrites {
		updated = strings.ReplaceAll(updated, r[0], r[1])
	}
	if updated == out {
		return false
	}
	pn.Run([]string{"crontab", "-"}, updated, 15*time.Second)
	pn.logf("INFO", "已把订阅/Geo 定时任务的输出改为写入日志")
	return true
}

// ---------------------------------------------------------------- passwords

func (pn *Panel) webCredentials() (string, string) {
	env := pn.ReadEnv()
	return pn.envOverride(env, "WEB_USER"), pn.envOverride(env, "WEB_SECRET")
}

var hashDigestRE = regexp.MustCompile(`^[0-9a-f]{32,256}$`)

// PasswordIsHashed recognises werkzeug method$salt$hex hashes.
func PasswordIsHashed(value string) bool {
	parts := strings.Split(value, "$")
	if len(parts) != 3 {
		return false
	}
	method, salt, digest := parts[0], parts[1], parts[2]
	if salt == "" || !hashDigestRE.MatchString(digest) {
		return false
	}
	return strings.HasPrefix(method, "scrypt:") || strings.HasPrefix(method, "pbkdf2:")
}

func PasswordIsStrong(password string) bool {
	if runeLen(password) < 10 {
		return false
	}
	return !isAllDigits(password)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

var errUnsupportedHash = errors.New("unsupported password hash method")

// hashWithMethod reproduces werkzeug.security._hash_internal.
func hashWithMethod(method, salt, password string) (string, error) {
	parts := strings.Split(method, ":")
	name, args := parts[0], parts[1:]
	switch name {
	case "scrypt":
		n, r, p := 1<<15, 8, 1
		if len(args) == 3 {
			var err error
			if n, err = strconv.Atoi(args[0]); err != nil {
				return "", err
			}
			if r, err = strconv.Atoi(args[1]); err != nil {
				return "", err
			}
			if p, err = strconv.Atoi(args[2]); err != nil {
				return "", err
			}
		}
		key, err := scrypt.Key([]byte(password), []byte(salt), n, r, p, 64)
		if err != nil {
			return "", err
		}
		return hex.EncodeToString(key), nil
	case "pbkdf2":
		hashName := "sha256"
		if len(args) > 0 {
			hashName = args[0]
		}
		iterations := 600000
		if len(args) > 1 {
			var err error
			if iterations, err = strconv.Atoi(args[1]); err != nil {
				return "", err
			}
		}
		var h func() hash.Hash
		var size int
		switch hashName {
		case "sha256":
			h, size = sha256.New, 32
		case "sha512":
			h, size = sha512.New, 64
		case "sha1":
			h, size = sha1.New, 20
		default:
			return "", errUnsupportedHash
		}
		key, err := pbkdf2.Key(h, password, []byte(salt), iterations, size)
		if err != nil {
			return "", err
		}
		return hex.EncodeToString(key), nil
	}
	return "", errUnsupportedHash
}

const saltChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func genSalt(n int) string {
	b := make([]byte, n)
	for i := range b {
		idx, _ := rand.Int(rand.Reader, big.NewInt(int64(len(saltChars))))
		b[i] = saltChars[idx.Int64()]
	}
	return string(b)
}

// HashPassword is werkzeug generate_password_hash's default (scrypt:32768:8:1, 16-char salt).
func HashPassword(password string) (string, error) {
	method := "scrypt:32768:8:1"
	salt := genSalt(16)
	digest, err := hashWithMethod(method, salt, password)
	if err != nil {
		return "", err
	}
	return method + "$" + salt + "$" + digest, nil
}

// CheckPasswordValue compares in constant time; hashes go through the KDF.
func CheckPasswordValue(stored, provided string) bool {
	if PasswordIsHashed(stored) {
		parts := strings.SplitN(stored, "$", 3)
		actual, err := hashWithMethod(parts[0], parts[1], provided)
		if err != nil {
			return false
		}
		return hmac.Equal([]byte(actual), []byte(parts[2]))
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(stored)) == 1
}

// EnsureWebSecretHashed migrates a plaintext WEB_SECRET in .env to a hash.
func (pn *Panel) EnsureWebSecretHashed() bool {
	env := pn.ReadEnv()
	stored := env["WEB_SECRET"]
	if stored == "" || PasswordIsHashed(stored) {
		if stored != "" {
			pn.dropMatchingPlaintextFromEnviron(stored)
		}
		return false
	}
	hashed, err := HashPassword(stored)
	if err == nil && !PasswordIsHashed(hashed) {
		err = errors.New("password hash format was not recognized")
	}
	if err == nil {
		strong := "false"
		if PasswordIsStrong(stored) {
			strong = "true"
		}
		err = pn.WriteEnv(map[string]string{"WEB_SECRET": hashed, "WEB_PASSWORD_STRONG": strong}, "WEB_SECRET", "WEB_PASSWORD_STRONG")
	}
	if err != nil {
		pn.logf("WARNING", "WEB_SECRET 哈希迁移失败，继续按明文校验，登录不受影响：%v", err)
		return false
	}
	if os.Getenv("WEB_SECRET") == stored {
		os.Setenv("WEB_SECRET", hashed)
	}
	pn.logf("INFO", "已将 .env 中的 WEB_SECRET 迁移为加盐密码哈希")
	return true
}

func (pn *Panel) dropMatchingPlaintextFromEnviron(storedHash string) {
	plain := os.Getenv("WEB_SECRET")
	if plain == "" || PasswordIsHashed(plain) {
		return
	}
	if CheckPasswordValue(storedHash, plain) {
		os.Setenv("WEB_SECRET", storedHash)
	}
}

func (pn *Panel) CheckCreds(username, password string) bool {
	pn.EnsureWebSecretHashed()
	user, pass := pn.webCredentials()
	if user == "" || pass == "" {
		pn.logf("ERROR", "登录被拒绝：%s 缺少 WEB_USER / WEB_SECRET，请先在 .env 里配置账号。", pn.P.EnvFile)
		return false
	}
	userOK := subtle.ConstantTimeCompare([]byte(username), []byte(user)) == 1
	passOK := CheckPasswordValue(pass, password)
	return userOK && passOK
}

func (pn *Panel) passwordStrengthReported(password string) bool {
	if PasswordIsHashed(password) {
		flag := strings.ToLower(strings.TrimSpace(pn.ReadEnv()["WEB_PASSWORD_STRONG"]))
		return flag != "false"
	}
	return PasswordIsStrong(password)
}

var usernameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{3,32}$`)

func IsValidWebUsername(v string) bool { return usernameRE.MatchString(v) }

// ---------------------------------------------------------------- web host/port

func EnvFlag(value string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

var hostnameRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

func (pn *Panel) normalizeWebHost(value string) string {
	host := strings.TrimSpace(value)
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return "0.0.0.0"
	}
	if net.ParseIP(host) != nil {
		return host
	}
	if hostnameRE.MatchString(host) {
		return host
	}
	pn.logf("WARNING", "WEB_HOST 无效（%s），改用 0.0.0.0", host)
	return "0.0.0.0"
}

func (pn *Panel) WebBindHost(env map[string]string) string {
	raw := strings.TrimSpace(os.Getenv("WEB_HOST"))
	if raw == "" {
		raw = env["WEB_HOST"]
	}
	return pn.normalizeWebHost(raw)
}

func (pn *Panel) cookieSecureEnabled(env map[string]string) bool {
	raw := os.Getenv("WEB_COOKIE_SECURE")
	if strings.TrimSpace(raw) == "" {
		raw = env["WEB_COOKIE_SECURE"]
	}
	return EnvFlag(raw, false)
}

func (pn *Panel) ApplySessionCookieSecure() bool {
	v := pn.cookieSecureEnabled(pn.ReadEnv())
	pn.sessionMu.Lock()
	pn.cookieSecure = v
	pn.sessionMu.Unlock()
	return v
}

func (pn *Panel) WebPort(env map[string]string) int {
	raw, ok := env["WEB_PORT"]
	if !ok {
		return DefaultWebPort
	}
	port, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		pn.logf("WARNING", "WEB_PORT 不是整数，改用 7838")
		return DefaultWebPort
	}
	if port <= 0 || port >= 65536 {
		pn.logf("WARNING", "WEB_PORT %d 超出范围，改用 7838", port)
		return DefaultWebPort
	}
	return port
}

func bracketHost(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

func (pn *Panel) PanelProbeURL(env map[string]string) string {
	host := pn.WebBindHost(env)
	if host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%d/login", bracketHost(host), pn.WebPort(env))
}

// ---------------------------------------------------------------- login limit

type loginEntry struct {
	failures  int
	lockUntil float64
}

func (pn *Panel) loginLocked(ip string) int {
	now := pn.Now()
	pn.loginMu.Lock()
	defer pn.loginMu.Unlock()
	e, ok := pn.loginFailures[ip]
	if !ok {
		return 0
	}
	if e.lockUntil > now {
		return int(e.lockUntil-now) + 1
	}
	if e.failures >= LoginMaxFailures {
		delete(pn.loginFailures, ip)
	}
	return 0
}

func (pn *Panel) recordLoginFailure(ip string) int {
	now := pn.Now()
	pn.loginMu.Lock()
	defer pn.loginMu.Unlock()
	for k, e := range pn.loginFailures {
		if e.lockUntil != 0 && e.lockUntil < now-LoginLockoutSeconds {
			delete(pn.loginFailures, k)
		}
	}
	e := pn.loginFailures[ip]
	e.failures++
	e.lockUntil = 0
	if e.failures >= LoginMaxFailures {
		e.lockUntil = now + LoginLockoutSeconds
	}
	pn.loginFailures[ip] = e
	return e.failures
}

func (pn *Panel) clearLoginFailures(ip string) {
	pn.loginMu.Lock()
	delete(pn.loginFailures, ip)
	pn.loginMu.Unlock()
}
