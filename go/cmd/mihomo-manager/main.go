// Command mihomo-manager is the Go port of /etc/mihomo/manager (app.py,
// auto_update.py and the helper scripts) as one static binary.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/anxiaoyang666/mihomo/go/internal/asset"
	"github.com/anxiaoyang666/mihomo/go/internal/envfile"
	"github.com/anxiaoyang666/mihomo/go/internal/healthcheck"
	"github.com/anxiaoyang666/mihomo/go/internal/notify"
	"github.com/anxiaoyang666/mihomo/go/internal/panel"
)

const usage = `用法: mihomo-manager [子命令] [参数]

子命令:
  serve                       启动 Web 面板（默认；等价于 python3 app.py）
  auto-update [--dry-run] [--only core|ui|panel] [--json] [--manual]
                              自动更新（等价于 auto_update.py）
  notify-format --level L [--site S] [--key K] [--state-file F] [--now T] [--] 主题 [行...]
                              通知格式化与去重（等价于 notify_format.py）
  verify-asset FILE META_JSON ASSET_NAME VIA_PROXY
                              校验 GitHub release 摘要（等价于 verify_github_asset.py）
  panel-healthcheck PLAN      面板升级后的健康检查/回滚（等价于 panel_healthcheck.py）
  env get KEY | env set KEY VALUE
                              读写 .env（等价于 envutil.sh 的 get_env / upsert_env）
  reapply-sync-blocks OLD NEW 把旧配置里的面板规则块带到新配置
  apply-config-change OLD NEW 热加载或重启 mihomo；stdout 输出 "动作<TAB>原因"
  ensure-cron                 按 .env 写自动更新的 cron 行（指向本程序；Python→Go 切换时调用）
  version                     打印版本

环境变量 MIHOMO_DIR（默认 /etc/mihomo）、MIHOMO_LOG_DIR（默认 /var/log）、
MIHOMO_CORE_BIN（默认 /usr/bin/mihomo-core）、MIHOMO_SYSROOT（/usr/bin、/etc/systemd 等
系统路径的前缀，默认空）可覆盖路径，只用于测试和本地模拟。
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		if err := panel.DefaultPanel().Serve(); err != nil {
			fmt.Fprintln(stderr, "mihomo-manager:", err)
			return 1
		}
		return 0
	case "auto-update":
		return panel.AutoUpdateMain(panel.DefaultPanel(), args, stdout, stderr)
	case "notify-format":
		return notifyFormat(args, stdout, stderr)
	case "verify-asset":
		return asset.Main(args, stdout, stderr)
	case "panel-healthcheck":
		return healthcheck.Main(args, stderr)
	case "env":
		return envCmd(args, stdout, stderr)
	case "reapply-sync-blocks":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "用法: mihomo-manager reapply-sync-blocks OLD NEW")
			return 2
		}
		changed, err := panel.DefaultPanel().ReapplySyncBlocks(args[0], args[1])
		if err != nil {
			fmt.Fprintf(stdout, "⚠️ 同步规则保留失败: %v\n", err)
			return 1
		}
		if changed {
			fmt.Fprintln(stdout, "✅ 已保留面板同步规则。")
		}
		return 0
	case "apply-config-change":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "用法: mihomo-manager apply-config-change OLD NEW")
			return 2
		}
		return panel.DefaultPanel().ApplyConfigChangeCLI(args[0], args[1], stdout, stderr)
	case "ensure-cron":
		if ok, msg := panel.DefaultPanel().EnsureAutoUpdateCron(); !ok {
			fmt.Fprintln(stderr, msg)
			return 1
		}
		return 0
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, panel.PanelVersion)
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "未知子命令: %s\n\n%s", cmd, usage)
	return 2
}

func notifyFormat(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notify-format", flag.ContinueOnError)
	fs.SetOutput(stderr)
	level := fs.String("level", "", "ok|warn|fail|info")
	site := fs.String("site", "", "站点名称")
	key := fs.String("key", "", "去重键")
	defState := os.Getenv("NOTIFY_STATE_FILE")
	if defState == "" {
		defState = notify.StateFile
	}
	stateFile := fs.String("state-file", defState, "去重状态文件")
	nowFlag := fs.String("now", "", "当前时间（epoch 秒，测试用）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if _, ok := notify.LevelIcons[*level]; !ok {
		fmt.Fprintf(stderr, "notify-format: --level 必须是 fail、info、ok、warn 之一\n")
		return 2
	}
	rest := fs.Args()
	if len(rest) < 1 {
		fmt.Fprintln(stderr, "notify-format: 缺少主题")
		return 2
	}
	nowText := *nowFlag
	if nowText == "" {
		nowText = os.Getenv("NOTIFY_NOW")
	}
	var now float64
	if nowText != "" {
		v, err := strconv.ParseFloat(strings.TrimSpace(nowText), 64)
		if err != nil {
			fmt.Fprintf(stderr, "notify-format: 无效的 --now: %s\n", nowText)
			return 2
		}
		now = v
	} else {
		now = float64(time.Now().UnixNano()) / 1e9
	}
	title, body, ok := notify.Prepare(*level, rest[0], rest[1:], *site, *key, *stateFile, now)
	if !ok {
		fmt.Fprint(stdout, "skip\n")
		return 0
	}
	fmt.Fprintf(stdout, "send\n%s\n%s\n", title, body)
	return 0
}

func envCmd(args []string, stdout, stderr io.Writer) int {
	path := panel.PathsFromEnv().EnvFile
	if v := os.Getenv("ENV_FILE"); v != "" {
		path = v
	}
	switch {
	case len(args) == 2 && args[0] == "get":
		fmt.Fprint(stdout, envfile.Get(path, args[1]))
		return 0
	case len(args) == 3 && args[0] == "set":
		if err := envfile.Upsert(path, args[1], args[2]); err != nil {
			fmt.Fprintln(stderr, "env set:", err)
			return 1
		}
		return 0
	}
	fmt.Fprintln(stderr, "用法: mihomo-manager env get KEY | env set KEY VALUE")
	return 2
}
