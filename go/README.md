# mihomo-manager（Go 实验版）

`remote-root/etc/mihomo/manager/` 下的 Python 面板（`app.py`）、自动更新（`auto_update.py`）
和几个辅助脚本（`notify_format.py`、`panel_healthcheck.py`、`scripts/verify_github_asset.py`）的 Go 重写，
编译成一个静态二进制 `mihomo-manager`。**这是实验分支**：Python 版没有删、没有改，线上默认仍然是 Python 版。

- 同一个 `/etc/mihomo/.env`、`config.yaml`、`rules/`、`devices.json`、`traffic_daily.json`、
  `auto_update_state.json`、`notify_state.json`，格式完全相同，可以随时在两个实现之间来回切换。
- 同一个端口（`WEB_PORT`，默认 7838）、同一套页面（继续读 `/etc/mihomo/manager/templates` 和 `static`）、
  同样的 JSON API。
- 登录 cookie 与 Flask 兼容（同一个 `WEB_SESSION_SECRET` 签名），切换后浏览器不用重新登录；
  密码哈希与 werkzeug 兼容（`scrypt:32768:8:1$…`、`pbkdf2:sha256:…`）。
- 依赖：标准库 + `gopkg.in/yaml.v3` + `golang.org/x/crypto`（scrypt）。

## 子命令

| 子命令 | 对应的 Python / shell |
| --- | --- |
| `mihomo-manager serve`（默认） | `python3 /etc/mihomo/manager/app.py` |
| `mihomo-manager auto-update [--dry-run] [--only core\|ui\|panel] [--json] [--manual]` | `python3 auto_update.py …`（退出码相同：0 成功 / 1 有失败 / 3 已有实例在跑） |
| `mihomo-manager notify-format --level L [--site S] [--key K] [--state-file F] [--now T] -- 主题 行…` | `python3 notify_format.py …`（输出 `send\n标题\n正文` 或 `skip`） |
| `mihomo-manager verify-asset FILE META_JSON ASSET_NAME VIA_PROXY` | `python3 scripts/verify_github_asset.py …` |
| `mihomo-manager panel-healthcheck PLAN.json` | `python3 panel_healthcheck.py PLAN.json` |
| `mihomo-manager env get KEY` / `env set KEY VALUE` | `envutil.sh` 的 `get_env` / `upsert_env`（`ENV_FILE` 环境变量同样生效） |
| `mihomo-manager reapply-sync-blocks OLD NEW` | `update_subscription.sh` 里 `import app; app.reapply_sync_blocks(...)` |
| `mihomo-manager apply-config-change OLD NEW` | `update_subscription.sh` 里 `app.apply_config_change(...)`；stdout 输出 `动作<TAB>原因`，说明写 stderr |
| `mihomo-manager version` | `PANEL_VERSION` |

测试/本地运行时可以用 `MIHOMO_DIR`（默认 `/etc/mihomo`）、`MIHOMO_LOG_DIR`（默认 `/var/log`）、
`MIHOMO_CORE_BIN`（默认 `/usr/bin/mihomo-core`）改路径。

## 构建

需要 Go 1.26+。

```bash
cd go
go vet ./... && go test ./...

# 服务器用的静态二进制（无 cgo，不依赖 glibc 版本）
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/mihomo-manager-linux-amd64 ./cmd/mihomo-manager
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/mihomo-manager-linux-arm64 ./cmd/mihomo-manager
```

体积（Go 1.27，`-s -w`）：linux/amd64 约 8.6 MiB，linux/arm64 约 7.9 MiB；不加 `-s -w` 分别约 12.5 / 11.6 MiB。

## 和 Python 版对照

- `go test ./...` 会回放 `testdata/golden.json`：245 个用例由 `testdata/gen_golden.py` 直接调用
  Python 版函数生成（.env 解析/写入、通知格式与去重、cron、规则解析与同步块渲染、本地网段、
  配置是否需要重启、werkzeug 密码哈希、Flask cookie、设备流量累加、今日流量、自动更新的选版/
  健康检查目标/通知文案……），Go 的输出必须逐字节一致。修改 Python 逻辑后重新生成：
  `python3 go/testdata/gen_golden.py`（需要 Flask、PyYAML，Python 的 hashlib 要支持 scrypt）。
- `scripts/compare_cli.sh BIN` 对同一输入运行 `envutil.sh` / `notify_format.py` / `verify_github_asset.py`
  和 Go 子命令，比较输出和生成的文件。
- `scripts/compare_http.py BIN` 用 Flask test client 和真实运行的 Go 服务各跑一遍同样的 53 个请求
  （登录、鉴权、XHR 校验、设置保存、规则保存/同步、配置、日志、账号……），比较响应和留下的
  `.env`、`config.yaml`、`rules/*.yaml`、crontab。`crontab`、`systemctl`、`mihomo-core` 都用 PATH 上的假脚本，
  不会碰本机。
- `deploy/ci-go-job.yml` 是跑上面全部内容的 CI job（gofmt、vet、`test -race`、交叉编译、两边对照），需要有 workflow 权限的人把它加进 `.github/workflows/ci.yml`。

## 替换部署（手动，逐台）

> 先在一台不重要的机器上试。整个过程不需要改 `.env` 和配置，随时可以退回。

```bash
# 1. 拷二进制（按架构选 amd64 / arm64）
install -m 0755 mihomo-manager-linux-amd64 /usr/bin/mihomo-manager
/usr/bin/mihomo-manager version            # 应输出 0.1.64

# 2. 先用 dry-run 检查自动更新能正常读到配置（不会安装任何东西）
/usr/bin/mihomo-manager auto-update --dry-run --manual

# 3. 换 systemd 单元（先备份原来的）
cp /etc/systemd/system/mihomo-manager.service /etc/systemd/system/mihomo-manager.service.python
install -m 0644 go/deploy/mihomo-manager.service /etc/systemd/system/mihomo-manager.service
systemctl daemon-reload
systemctl restart mihomo-manager
systemctl status mihomo-manager            # 日志：journalctl -u mihomo-manager
```

Go 版启动时会把 crontab 里 `# MIHOMO_AUTO_UPDATE` 那一行改成 `/usr/bin/mihomo-manager auto-update …`
（订阅 / Geo 的 cron 行不变，仍然调用 shell 脚本）。

**回退**：

```bash
cp /etc/systemd/system/mihomo-manager.service.python /etc/systemd/system/mihomo-manager.service
systemctl daemon-reload && systemctl restart mihomo-manager
```

Python 版启动时同样会把自动更新的 cron 行改回 `python3 /etc/mihomo/manager/auto_update.py`。

## 与 Python 版的差异 / 没有迁移的部分

- **面板在线升级不可用**：「升级面板」按钮和自动更新的 panel 项只做版本检查，发现新版本时报告
  「已跳过」并说明原因，不发失败通知。原因是 Python 的升级流程从 git 归档覆盖 `app.py` 并重装
  python3 的 systemd 单元，会把 Go 版换回 Python 版；仓库也还没有发布预编译的 Go 二进制。
  Go 版升级需要按上面的步骤手动换二进制。
- **shell 脚本没有改**：`update_subscription.sh`、`update_geo.sh`、`notify.sh`、`envutil.sh`、
  `install_kernel.sh`、`install.sh` 仍然调用 python3（`update_subscription.sh` 还会 `import app`），
  所以服务器上仍需保留 python3 + PyYAML + Flask 和 `/etc/mihomo/manager/app.py`。这些脚本可以之后
  逐个改成调用上表里的 Go 子命令。
- 重新运行 `install.sh`，或者回到 Python 版后在面板里点「升级面板」，都会装回 Python 版的 systemd 单元
  （等于自动回退到 Python 版）。`mihomo` CLI 的卸载会删掉 systemd 单元，但不会删 `/usr/bin/mihomo-manager`，需要手动删。
- YAML 比较（决定热加载还是重启）用 yaml.v3：YAML 1.1 的 `yes/no/on/off` 在 Go 里是字符串、
  重复键在 Go 里是解析错误；这两种情况 Go 版会保守地重启而不是热加载。
- 网络错误的提示文字来自 Go 的 HTTP 客户端，和 Python urllib 的措辞不同（例如
  `dial tcp …: connect: connection refused` 对 `<urlopen error [Errno 61] Connection refused>`）。
- 404 页面等框架自带的错误页文字不同；状态码相同。
- Python 版 `coerce_device_record` / `load_device_state` 调用 `source_kind(key)` 少传一个参数，
  异常被吞掉，结果是旧记录的类型总是 `lan`、公网 IP 的旧记录不会被丢弃。Go 版保留了这个实际行为
  （代码里有注释），以免切换后设备列表变化；修 bug 应该两边一起修。
