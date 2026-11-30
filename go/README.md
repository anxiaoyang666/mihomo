# mihomo-manager（Go 实验版）

`remote-root/etc/mihomo/manager/` 下的 Python 面板（`app.py`）、自动更新（`auto_update.py`）
和几个辅助脚本（`notify_format.py`、`panel_healthcheck.py`、`scripts/verify_github_asset.py`）的 Go 重写，
编译成一个静态二进制 `mihomo-manager`。Python 版没有删，仍是默认安装；发布了 Go 版（GitHub Releases）以后，
已经在跑 Python 版的设备可以在面板里点「升级面板」（或等每天的自动更新）一次性切换到 Go 版，之后 Go 版自己在线升级。
见下面的「在线升级」「回退」「发布流程」。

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
| `mihomo-manager ensure-cron` | `ensure_auto_update_cron()`：按 .env 写自动更新的 cron 行（Python→Go 切换时调用） |
| `mihomo-manager version` | `PANEL_VERSION` |

测试/本地运行时可以用 `MIHOMO_DIR`（默认 `/etc/mihomo`）、`MIHOMO_LOG_DIR`（默认 `/var/log`）、
`MIHOMO_CORE_BIN`（默认 `/usr/bin/mihomo-core`）、`MIHOMO_SYSROOT`（`/usr/bin`、`/etc/systemd/system`、
`/etc/logrotate.d` 的前缀，默认空）改路径。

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

## 在线升级

### 发布包（GitHub Releases）

设备只认 **最新的正式发布**（`releases/latest`，不含草稿和预发布），tag 必须是 `vX.Y.Z`，且等于这次提交里
`app.py` 的 `PANEL_VERSION` 和 `internal/panel/paths.go` 的 `PanelVersion`。每个发布有 4 个资产：

| 资产 | 内容 |
| --- | --- |
| `mihomo-manager-linux-amd64`、`mihomo-manager-linux-arm64` | 静态二进制（`CGO_ENABLED=0 -trimpath -ldflags="-s -w"`） |
| `mihomo-manager-files.tar.gz` | 同一提交的 `remote-root/` 和 `go/deploy/mihomo-manager.service`（模板、静态文件、shell 脚本、`app.py` 等） |
| `SHA256SUMS` | 上面三个文件的 `sha256sum` 输出 |

Go 二进制读 `/etc/mihomo/manager/templates`、`static`，shell 脚本还会 `import app`，所以二进制必须和同一提交的
面板文件一起装，文件包就是为此准备的。

### 校验（Python 桥接和 Go 自我升级相同）

1. 发布信息只从 `api.github.com` **直连**读取（不走 `GH_PROXY`）；资产下载地址必须是
   `https://github.com/<owner>/<repo>/releases/download/<tag>/<资产名>`。
2. 下载走现有逻辑：先直连 github.com；只有 `GH_PROXY_BINARIES=true` 才退到 `GH_PROXY`。
3. 每个文件按 API 给的 size / `digest` 校验（`verify_github_asset`）：**经代理下载而 API 没有 sha256 digest 的直接拒绝**；
   然后二进制和文件包再对 `SHA256SUMS`。
4. 新二进制必须能在本机执行 `mihomo-manager version` 且输出等于 tag 的版本（顺带证明架构对）。
5. 文件包只解出普通文件和目录，路径只能在 `remote-root/` 或 `go/deploy/mihomo-manager.service`（拒绝符号链接、
   硬链接、`..`、绝对路径）；其中 `app.py` 的版本必须等于 tag，单元必须是 `ExecStart=/usr/bin/mihomo-manager serve`。

任何一步不通过：**不改动任何文件**，继续用当前版本，报告原因（手动点按钮时还发失败通知；自动更新由它自己的通知发）。
下载/校验失败下次还会重试。

### Python → Go（一次性桥接）

Python 版的「升级面板」和自动更新的 panel 项会先看发布页：有**不比当前 `PANEL_VERSION` 旧**（同版本也算，
这是换实现）、而且本机架构有二进制的 Go 发布，就走桥接（面板「版本」弹窗里的 `target_implementation` 是 `go`）；否则仍是原来从 git 归档升级 Python 版。

1. 下载 + 校验（见上）。
2. 备份（`/etc/mihomo/backup/mihomo-panel.<时间>/`，和 Python 升级同一套清单，多记一项 `/usr/bin/mihomo-manager`，
   升级前不存在）。
3. 按 Python 升级的方式装文件包里的 `remote-root` 文件（`.env`、`config.yaml`、`ui/` 不动；**Python 文件全部保留**，
   `app.py` 换成同一版本）；`/usr/bin/mihomo-manager` 和 Go 版 systemd 单元都先写临时文件再 rename；
   `systemctl daemon-reload`；`mihomo-manager ensure-cron` 把自动更新的 cron 行换成 Go 版。
4. 任何一步出错：从备份恢复（Go 二进制删掉、单元换回 Python 版），恢复 Python 的 cron 行，记下这个版本，发通知。
5. 和 Python 升级一样：先启动独立的 `panel_healthcheck.py`（读进内存的那份），再重启服务。`/login` 在约 26 秒内
   没有连续两次正常响应 → 停服务、从备份恢复、启动 Python 版、记下这个版本、发通知
   「管理面板切换到 Go 版失败，已回退」。

**开关** `MIHOMO_PANEL_IMPL`（`.env` 或环境变量，环境变量优先）：`auto`（默认）/`go`：有 Go 发布就切换；
`python`：留在 Python 版，不自动切换。

### Go → Go 新版

Go 版的「升级面板」和自动更新的 panel 项只看发布页（自动更新的等待天数 `AUTO_UPDATE_PANEL_MIN_AGE_DAYS`
从发布时间算）：

1. 下载 + 校验（见上），备份面板文件（清单格式和 Python 版相同）。
2. 先把正在运行的 `/usr/bin/mihomo-manager` 复制成 `/usr/bin/mihomo-manager.bak`（临时文件 + rename），
   再装文件包、新二进制（临时文件 + rename）和单元，`daemon-reload`。出错就把 `.bak` 和备份换回来、记下版本、发通知。
3. 用 **`.bak`（旧的、已知能用的二进制）** 跑 `panel-healthcheck`（有 `systemd-run` 就用它，和 Python 版一样），
   然后重启服务。`/login` 起不来 → 停服务、把 `.bak` 原子地换回 `/usr/bin/mihomo-manager`、恢复面板文件、
   启动、记下版本、发通知「管理面板更新失败，已回滚」。
4. 自动更新触发的升级，新版本启动后把结果记为 `updated` 并发「管理面板已更新」。

升级失败并回滚的版本记在 `/etc/mihomo/backup/go-upgrade-failed.json`，**同一版本不再自动重试**（面板提示
「上次升级失败并已回滚，等下一个版本」）；发下一个版本即可，或者删掉这个文件再点「升级面板」重试。

### install.sh 重跑

`install.sh` 检测到已装 Go 版（`/usr/bin/mihomo-manager` 可执行且单元的 `ExecStart` 指向它）时**保留 Go 版单元**，
其余文件照常更新（注意：这样装上的是仓库分支上的面板文件，可能比 Go 二进制新；之后在面板里点一次「升级面板」
即可对齐）。`MIHOMO_PANEL_IMPL=python bash install.sh` 换回 Python 版，并把 `MIHOMO_PANEL_IMPL=python` 写进 `.env`，
之后面板也不会再自动切到 Go 版。

## 回退

- **自动**：见上，重启后健康检查失败会自动回退/回滚并通知。
- **Go → Python（手动）**，任选其一：
  - `MIHOMO_PANEL_IMPL=python bash install.sh`（重新跑安装脚本，换回 Python 单元并写入开关）；
  - 或者不重装：
    ```bash
    mihomo-manager env set MIHOMO_PANEL_IMPL python    # 以后不再自动切到 Go 版
    # 写回 Python 版单元（和 remote-root/etc/systemd/system/mihomo-manager.service 相同）
    cat > /etc/systemd/system/mihomo-manager.service <<'UNIT'
    [Unit]
    Description=Mihomo Web Manager
    After=network.target
    [Service]
    Type=simple
    User=root
    ExecStart=/usr/bin/python3 /etc/mihomo/manager/app.py
    Restart=always
    RestartSec=3
    [Install]
    WantedBy=multi-user.target
    UNIT
    systemctl daemon-reload && systemctl restart mihomo-manager
    ```
    Python 版启动时会把自动更新的 cron 行改回 `python3 /etc/mihomo/manager/auto_update.py`。
    `/etc/mihomo/manager` 里的 Python 文件一直保留，`/usr/bin/mihomo-manager` 可以留着也可以删。
- **Go 新版 → Go 旧版（手动）**：
  ```bash
  install -m 0755 /usr/bin/mihomo-manager.bak /usr/bin/mihomo-manager.tmp && mv /usr/bin/mihomo-manager.tmp /usr/bin/mihomo-manager
  systemctl restart mihomo-manager
  ```
  面板文件要一起退回时，用 `/etc/mihomo/backup/mihomo-panel.<时间>/` 里的备份（按 `manifest.json` 拷回）。

## 发布流程

1. 把 `deploy/release-go.yml` 挪到 `.github/workflows/release-go.yml`（需要 workflow 权限，所以暂时放在 deploy/）。
   顺便把 `deploy/ci-go-job.yml` 的 job 加进 `.github/workflows/ci.yml`。
2. 升版本：`remote-root/etc/mihomo/manager/app.py` 的 `PANEL_VERSION`、`go/internal/panel/paths.go` 的 `PanelVersion`
   （以及 `tests/test_panel_upgrade_contract.py` 里写死的版本号）改成同一个 `X.Y.Z`，合并到 main。
3. 在 main 上打 tag 并推送：`git tag vX.Y.Z && git push origin vX.Y.Z`。workflow 会检查 tag 和两处版本一致、
   跑 `go vet`/`go test`、编译两个架构、确认二进制 `version` 输出、打文件包、写 `SHA256SUMS`，
   然后 `gh release create` 发布正式版。
4. 想先试：打 `vX.Y.Z-rc1` 这样带后缀的 tag，会发成**预发布**，设备不会自动升级到它；可以手动下载到测试机按下面
   「手动部署」装。
5. 现有设备跑的是没有桥接代码的 Python 0.1.64：它们先按原来的流程（git 归档）升级到这次合并的 Python 版本，
   之后才认识 Go 发布。Go 发布和这个 Python 版本同号也会切换，所以合并后马上打同号 tag 即可：
   第一次自动更新/点按钮 → Python 新版本；第二次 → 切到 Go 版。
6. 发布后，设备上的 Python 面板在下一次打开「版本」弹窗 / 每天的自动更新时就会看到它。**第一个 Go 发布一旦是
   「最新正式发布」，所有 `MIHOMO_PANEL_IMPL` 不是 `python` 的设备都会在自动更新时切换到 Go 版**
   （`AUTO_UPDATE_PANEL_MIN_AGE_DAYS` 可以让它晚几天）。想先小范围试，就先发预发布，或者在不想切换的设备上设
   `MIHOMO_PANEL_IMPL=python`。

## 本地模拟

`scripts/simulate-upgrade/drive.py WORKDIR` 在临时目录里把整个流程真跑一遍（不需要 root，不碰本机 `/etc`、
`/usr`、`/var`、crontab、systemd）：本地假 GitHub 发布、`fakebin/` 里的假 `systemctl`/`crontab`、用 `-tags simgithub`
编译的二进制（只有这种构建会把 api.github.com / github.com 改到本地；发布构建不含这段代码）。场景：

- A：Python 0.1.64 在跑 → 面板按钮切到 Go 0.2.0 → 自动更新到 Go 0.3.0 → 按钮升级到一个 `serve` 就崩的 0.4.0 →
  健康检查失败，换回 `.bak`（0.3.0）并通知，之后不再提示 0.4.0。
- B：Python 在跑 → 自动更新切到一个会崩的 Go 0.2.0 → 健康检查失败，回退到 Python（单元、cron、Go 二进制都恢复）并通知，
  下一次自动更新不再切换。

最近一次运行的完整输出在 `scripts/simulate-upgrade/last-run.log`（28 项检查全部通过）。

## 手动部署（逐台，不经过发布页）

> 先在一台不重要的机器上试。整个过程不需要改 `.env` 和配置，随时可以退回。

```bash
# 1. 拷二进制（按架构选 amd64 / arm64）
install -m 0755 mihomo-manager-linux-amd64 /usr/bin/mihomo-manager
/usr/bin/mihomo-manager version

# 2. 先用 dry-run 检查自动更新能正常读到配置（不会安装任何东西）
/usr/bin/mihomo-manager auto-update --dry-run --manual

# 3. 换 systemd 单元（先备份原来的）
cp /etc/systemd/system/mihomo-manager.service /etc/systemd/system/mihomo-manager.service.python
install -m 0644 go/deploy/mihomo-manager.service /etc/systemd/system/mihomo-manager.service
systemctl daemon-reload
systemctl restart mihomo-manager
systemctl status mihomo-manager            # 日志：journalctl -u mihomo-manager
```

手动部署时二进制和 `/etc/mihomo/manager` 下的面板文件版本要一致（同一个提交）。Go 版启动时会把 crontab 里
`# MIHOMO_AUTO_UPDATE` 那一行改成 `/usr/bin/mihomo-manager auto-update …`（订阅 / Geo 的 cron 行不变，仍然调用 shell 脚本）。

## 与 Python 版的差异 / 没有迁移的部分

- **shell 脚本没有改**：`update_subscription.sh`、`update_geo.sh`、`notify.sh`、`envutil.sh`、
  `install_kernel.sh`、`install.sh` 仍然调用 python3（`update_subscription.sh` 还会 `import app`），
  所以服务器上仍需保留 python3 + PyYAML + Flask 和 `/etc/mihomo/manager/app.py`。这些脚本可以之后
  逐个改成调用上表里的 Go 子命令。
- `mihomo` CLI 的卸载会删掉 systemd 单元，但不会删 `/usr/bin/mihomo-manager` 和 `.bak`，需要手动删。
- YAML 比较（决定热加载还是重启）用 yaml.v3：YAML 1.1 的 `yes/no/on/off` 在 Go 里是字符串、
  重复键在 Go 里是解析错误；这两种情况 Go 版会保守地重启而不是热加载。
- 网络错误的提示文字来自 Go 的 HTTP 客户端，和 Python urllib 的措辞不同（例如
  `dial tcp …: connect: connection refused` 对 `<urlopen error [Errno 61] Connection refused>`）。
- 404 页面等框架自带的错误页文字不同；状态码相同。
- Python 版 `coerce_device_record` / `load_device_state` 调用 `source_kind(key)` 少传一个参数，
  异常被吞掉，结果是旧记录的类型总是 `lan`、公网 IP 的旧记录不会被丢弃。Go 版保留了这个实际行为
  （代码里有注释），以免切换后设备列表变化；修 bug 应该两边一起修。
