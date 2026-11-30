package panel

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// Serve runs the panel like `python3 app.py`: startup hooks, the device
// sampler, then the HTTP server until SIGTERM/SIGINT.
func (pn *Panel) Serve() error {
	pn.EnsureSessionSecret()
	if pn.MigrateCronCommands() {
		pn.logf("INFO", "已迁移定时任务命令")
	}
	pn.EnsureWebSecretHashed()
	pn.ApplySessionCookieSecure()
	pn.StartupAutoUpdateHooks()
	pn.StartDeviceSampler()
	defer pn.StopDeviceSampler()

	env := pn.ReadEnv()
	addr := net.JoinHostPort(pn.WebBindHost(env), strconv.Itoa(pn.WebPort(env)))
	srv := &http.Server{
		Addr:              addr,
		Handler:           pn.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		pn.logf("INFO", "mihomo-manager (go) v%s 监听 http://%s", PanelVersion, addr)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		pn.logf("INFO", "收到退出信号，正在关闭")
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

// DefaultPanel builds a panel from MIHOMO_DIR / MIHOMO_LOG_DIR (default /etc/mihomo, /var/log).
func DefaultPanel() *Panel {
	pn := New(PathsFromEnv())
	return pn
}
