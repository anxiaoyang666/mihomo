// Package panel is the Go port of manager/app.py (the Flask web panel).
package panel

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/anxiaoyang666/mihomo/go/internal/envfile"
)

// Panel holds all process state that app.py keeps in module globals.
type Panel struct {
	P   Paths
	Run Runner
	Log *log.Logger
	// Exe is the absolute path of this binary (cron line / background runs).
	Exe string
	// HTTP is used for controller, GitHub, peers. Tests may replace it.
	HTTP *http.Client
	// IkuaiGet replaces the iKuai HTTP call in tests (ikuai_http_get).
	IkuaiGet func(baseURL, token, path string, params [][2]string) (any, error)
	// Now returns the current time (seconds); tests may pin it.
	Now func() float64
	// Detach starts a process in its own session without waiting (the
	// post-upgrade health check and the delayed restart); tests replace it.
	Detach func(args ...string) error

	configMu sync.Mutex // CONFIG_LOCK (non-blocking acquire only)

	sessionMu    sync.RWMutex
	secretKey    string
	cookieSecure bool

	loginMu       sync.Mutex
	loginFailures map[string]loginEntry

	localNetMu    sync.Mutex
	localNetAt    float64
	localNetValue []string
	localNetSet   bool

	syncMu   sync.Mutex
	syncJobs []*syncJob

	devMu          sync.Mutex
	dev            deviceState
	samplerStarted bool
	stopSampler    chan struct{}
	samplerDone    chan struct{}

	trafficMu sync.Mutex
	traffic   trafficDaily
	series    []M
	prev      trafficPrev

	ikuaiMu    sync.Mutex
	ikuai      ikuaiState
	ikuaiToday ikuaiTodayState

	logSummaryMu    sync.Mutex
	logSummaryKey   [2]int64
	logSummaryAt    float64
	logSummaryValue M
}

// New creates a panel with default side effects.
func New(p Paths) *Panel {
	exe, _ := os.Executable()
	pn := &Panel{
		P:             p,
		Run:           DefaultRunner,
		Log:           log.New(pyLogWriter{os.Stderr}, "", 0),
		Exe:           exe,
		HTTP:          &http.Client{},
		Now:           now,
		Detach:        startDetached,
		loginFailures: map[string]loginEntry{},
	}
	pn.dev = newDeviceState()
	pn.traffic = trafficDaily{ByExit: map[string]*breakdown{}, ByRule: map[string]*breakdown{}}
	pn.ikuai = ikuaiState{AppsCache: map[string]appsCacheEntry{}}
	pn.ikuaiToday = ikuaiTodayState{Last: map[string]int64{}, Today: map[string]int64{}}
	pn.IkuaiGet = pn.ikuaiHTTPGet
	return pn
}

// pyLogWriter prefixes lines like Python logging's default
// "%(asctime)s %(levelname)s %(message)s" ("2006-01-02 15:04:05,000 INFO ...").
type pyLogWriter struct{ w io.Writer }

func (p pyLogWriter) Write(b []byte) (int, error) {
	t := time.Now()
	_, err := fmt.Fprintf(p.w, "%s,%03d %s", t.Format("2006-01-02 15:04:05"), t.Nanosecond()/1e6, b)
	return len(b), err
}

func (pn *Panel) logf(level, format string, args ...any) {
	pn.Log.Printf(level+" "+format, args...)
}

// ReadEnv parses .env.
func (pn *Panel) ReadEnv() map[string]string { return envfile.Read(pn.P.EnvFile) }

// WriteEnv updates keys; order controls the order of appended keys.
func (pn *Panel) WriteEnv(updates map[string]string, order ...string) error {
	if len(order) == 0 {
		order = make([]string, 0, len(updates))
		for k := range updates {
			order = append(order, k)
		}
		sort.Strings(order)
	}
	return envfile.Write(pn.P.EnvFile, updates, order)
}

// envOverride: os.environ.get(key) or env.get(key).
func (pn *Panel) envOverride(env map[string]string, key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return env[key]
}

func (pn *Panel) nowInt() int64 { return int64(pn.Now()) }

// runArgs is app.run_args: (ok, stdout+stderr).
func (pn *Panel) runArgs(timeout time.Duration, args ...string) (bool, string) {
	r := pn.Run(args, "", timeout)
	return r.OK, r.Output()
}

// tryConfigLock is CONFIG_LOCK.acquire(blocking=False).
func (pn *Panel) tryConfigLock() bool { return pn.configMu.TryLock() }
func (pn *Panel) configUnlock()       { pn.configMu.Unlock() }
