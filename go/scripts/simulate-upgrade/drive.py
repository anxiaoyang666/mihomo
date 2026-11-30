#!/usr/bin/env python3
"""本地完整模拟面板在线升级，不需要 root，不碰本机的 /etc、/usr、/var、crontab 和 systemd。

场景 A（正常路径）：
  1. Python 版 0.1.x 在跑 → 面板里点「升级面板」（HTTP /api/control upgrade_panel）→ Python→Go 桥接到 Go 0.2.0
  2. Go 0.2.0 → 自动更新（mihomo-manager auto-update --only panel）→ Go 0.3.0
  3. Go 0.3.0 → 点「升级面板」到一个启动就崩的 0.4.0 → 健康检查失败 → 换回 .bak（0.3.0）+ 通知
场景 B（桥接失败）：
  Python 版 → 自动更新桥接到启动就崩的 Go 0.2.0 → 健康检查失败 → 回退到 Python 版 + 通知；
  下一次自动更新不再重试同一版本。

模拟和真机的区别：
- 二进制是本机（GOOS=宿主）编译的，加 `-tags simgithub`，请求 api.github.com / github.com 时改到本地假 GitHub；
  发布页上的资产名仍是 mihomo-manager-linux-<arch>。
- systemctl / crontab 是 fakebin/ 里的脚本；路径用 MIHOMO_DIR / MIHOMO_SYSROOT / MIHOMO_LOG_DIR 挪到沙箱。
- macOS 没有 /proc，健康检查「等旧进程退出」这一步立即通过（Linux 上会真的等）。

用法：python3 go/scripts/simulate-upgrade/drive.py WORKDIR    （需要 Go 1.26+、Flask、PyYAML）
"""
import hashlib
import http.cookiejar
import json
import os
import platform
import shutil
import socket
import subprocess
import sys
import tarfile
import time
import urllib.parse
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[2]
ARCH = {"x86_64": "amd64", "amd64": "amd64", "arm64": "arm64", "aarch64": "arm64"}[platform.machine().lower()]
BIN_ASSET = f"mihomo-manager-linux-{ARCH}"
WEB_PORT = 17838
NOTIFY_RECORDER = '#!/usr/bin/env bash\n# 模拟：只记录通知\nprintf "%s\\n" "$*" >> "$SIM_STATE/notices.log"\n'
CURRENT = None


def log(msg):
    print(time.strftime("%H:%M:%S"), msg, flush=True)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def sh(args, env=None, check=True, **kw):
    r = subprocess.run(args, env=env, capture_output=True, text=True, **kw)
    if check and r.returncode != 0:
        raise SystemExit(f"命令失败 {args}:\n{r.stdout}\n{r.stderr}")
    return r


# ---------------------------------------------------------------- build releases
def python_version():
    text = (REPO / "remote-root/etc/mihomo/manager/app.py").read_text(encoding="utf-8")
    return text.split('PANEL_VERSION = "', 1)[1].split('"', 1)[0]


def build_binary(work, version):
    src = work / "src" / version
    if src.exists():
        shutil.rmtree(src)
    shutil.copytree(REPO / "go", src / "go", ignore=shutil.ignore_patterns("dist"))
    paths = src / "go/internal/panel/paths.go"
    text = paths.read_text()
    paths.write_text(text.replace(f'const PanelVersion = "{python_version()}"', f'const PanelVersion = "{version}"'))
    out = work / "build" / f"mihomo-manager-{version}"
    out.parent.mkdir(parents=True, exist_ok=True)
    sh(["go", "build", "-tags", "simgithub", "-o", str(out), "./cmd/mihomo-manager"], cwd=src / "go",
       env=dict(os.environ, CGO_ENABLED="0"))
    got = sh([str(out), "version"]).stdout.strip()
    assert got == version, got
    return out


def broken_binary(work, version):
    out = work / "build" / f"mihomo-manager-{version}-broken"
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(f'#!/bin/sh\n# 模拟一个能通过 version 检查、但 serve 一启动就崩的版本\n'
                   f'if [ "$1" = version ]; then echo {version}; exit 0; fi\n'
                   f'if [ "$1" = ensure-cron ]; then exit 0; fi\necho "boom: broken build" >&2\nexit 1\n')
    out.chmod(0o755)
    return out


def files_tarball(work, version):
    stage = work / "stage" / version
    if stage.exists():
        shutil.rmtree(stage)
    shutil.copytree(REPO / "remote-root", stage / "remote-root", ignore=shutil.ignore_patterns("__pycache__"))
    app = stage / "remote-root/etc/mihomo/manager/app.py"
    app.write_text(app.read_text(encoding="utf-8").replace(f'PANEL_VERSION = "{python_version()}"', f'PANEL_VERSION = "{version}"'), encoding="utf-8")
    (stage / "remote-root/etc/mihomo/scripts/notify.sh").write_text(NOTIFY_RECORDER)
    out = work / "stage" / f"files-{version}.tar.gz"
    with tarfile.open(out, "w:gz") as archive:
        archive.add(stage / "remote-root", arcname="remote-root")
        archive.add(REPO / "go/deploy/mihomo-manager.service", arcname="go/deploy/mihomo-manager.service")
    return out


def publish(releases, version, binary, files):
    folder = releases / f"v{version}"
    folder.mkdir(parents=True, exist_ok=True)
    shutil.copy2(binary, folder / BIN_ASSET)
    shutil.copy2(files, folder / "mihomo-manager-files.tar.gz")
    sums = "".join(f"{hashlib.sha256((folder / n).read_bytes()).hexdigest()}  {n}\n"
                   for n in (BIN_ASSET, "mihomo-manager-files.tar.gz"))
    (folder / "SHA256SUMS").write_text(sums)


def set_latest(releases, version):
    (releases / "latest").write_text(f"v{version}\n")
    log(f"假 GitHub：最新发布 → v{version}")


# ---------------------------------------------------------------- sandbox
class Sandbox:
    def __init__(self, work, name, releases):
        self.base = work / name
        if self.base.exists():
            shutil.rmtree(self.base)
        self.mihomo = self.base / "etc/mihomo"
        self.sysroot = self.base / "sysroot"
        self.logs = self.base / "log"
        self.state = self.base / "state"
        self.releases = releases
        for d in (self.mihomo, self.sysroot, self.logs, self.state):
            d.mkdir(parents=True)
        self.gh_port = free_port()
        self.gh = subprocess.Popen([sys.executable, str(HERE / "fake_github.py"), str(releases), str(self.gh_port)])
        self.env = dict(os.environ,
                        MIHOMO_DIR=str(self.mihomo), MIHOMO_SYSROOT=str(self.sysroot), MIHOMO_LOG_DIR=str(self.logs),
                        MIHOMO_CORE_BIN=str(self.sysroot / "usr/bin/mihomo-core"),
                        MIHOMO_SIM_GITHUB=f"http://127.0.0.1:{self.gh_port}", SIM_STATE=str(self.state),
                        SIM_DIR=str(HERE), SIM_PYTHON=sys.executable,
                        PATH=f"{HERE / 'fakebin'}:{os.environ['PATH']}")
        self.env.pop("MIHOMO_PANEL_IMPL", None)
        self.jar = http.cookiejar.CookieJar()
        self.http = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))

    def install_python(self):
        """照 install.sh 的 copy_payload 把 Python 版装进沙箱。"""
        payload = REPO / "remote-root"
        m = self.mihomo
        shutil.copytree(payload / "etc/mihomo/manager", m / "manager", ignore=shutil.ignore_patterns("__pycache__"))
        shutil.copytree(payload / "etc/mihomo/scripts", m / "scripts")
        shutil.copytree(payload / "etc/mihomo/templates", m / "templates")
        (m / "scripts/notify.sh").write_text(NOTIFY_RECORDER)
        shutil.copy2(payload / "etc/mihomo/config.example.yaml", m / "config.yaml")
        shutil.copy2(payload / "etc/mihomo/config.example.yaml", m / "config.example.yaml")
        (m / "backup").mkdir()
        bin_dir = self.sysroot / "usr/bin"
        unit_dir = self.sysroot / "etc/systemd/system"
        bin_dir.mkdir(parents=True)
        unit_dir.mkdir(parents=True)
        shutil.copy2(payload / "usr/bin/mihomo", bin_dir / "mihomo")
        for unit in ("mihomo.service", "mihomo-manager.service", "force-ip-forward.service"):
            shutil.copy2(payload / "etc/systemd/system" / unit, unit_dir / unit)
        (self.sysroot / "etc/logrotate.d").mkdir(parents=True)
        shutil.copy2(payload / "etc/logrotate.d/mihomo", self.sysroot / "etc/logrotate.d/mihomo")
        (m / ".env").write_text(
            "WEB_USER=admin\nWEB_SECRET=sim-pass\nWEB_SESSION_SECRET=sim-session-secret-0123456789\n"
            f"WEB_PORT={WEB_PORT}\nWEB_HOST=127.0.0.1\nMIHOMO_PANEL_REPO_URL=https://github.com/acme/mihomo\n"
            "MIHOMO_PANEL_BRANCH=main\nAUTO_UPDATE_ENABLED=true\nAUTO_UPDATE_PANEL_MIN_AGE_DAYS=0\nSITE_NAME=模拟网关\n")
        (m / ".env").chmod(0o600)

    def systemctl(self, *args):
        return sh(["systemctl", *args], env=self.env)

    def url(self, path):
        return f"http://127.0.0.1:{WEB_PORT}{path}"

    def get_json(self, path):
        req = urllib.request.Request(self.url(path), headers={"X-Requested-With": "XMLHttpRequest"})
        with self.http.open(req, timeout=10) as resp:
            return json.loads(resp.read())

    def post_json(self, path, body):
        req = urllib.request.Request(self.url(path), data=json.dumps(body).encode(), method="POST",
                                     headers={"X-Requested-With": "XMLHttpRequest", "Content-Type": "application/json"})
        with self.http.open(req, timeout=120) as resp:
            return json.loads(resp.read())

    def login(self):
        data = urllib.parse.urlencode({"username": "admin", "password": "sim-pass"}).encode()
        with self.http.open(urllib.request.Request(self.url("/login"), data=data), timeout=10) as resp:
            assert resp.status == 200

    def running(self):
        """(实现, 版本)：实现看 pid 的命令行，版本看登录后的 /api/status（重新登录，顺便验证密码哈希/会话兼容）。"""
        pid = (self.state / "mihomo-manager.pid").read_text().strip()
        cmd = sh(["ps", "-o", "command=", "-p", pid], check=False).stdout.strip()
        impl = "go" if "mihomo-manager serve" in cmd else "python" if "python_panel.py" in cmd else f"? ({cmd})"
        self.jar.clear()
        self.login()
        return impl, self.get_json("/api/status").get("panel_version")

    def wait_up(self, timeout=30):
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                with urllib.request.urlopen(self.url("/login"), timeout=2) as resp:
                    if resp.status == 200:
                        return
            except Exception:
                pass
            time.sleep(0.3)
        raise SystemExit("面板没有起来：\n" + (self.state / "panel.out").read_text()[-3000:])

    def health_log(self):
        path = self.logs / "mihomo-panel-upgrade-health.log"
        return path.read_text(encoding="utf-8") if path.exists() else ""

    def wait_health(self, before, timeout=90):
        """等这一轮健康检查给出结论（保留或回滚）。"""
        deadline = time.time() + timeout
        while time.time() < deadline:
            new = self.health_log()[len(before):]
            if "保留新版本" in new or "已回滚到升级前的备份" in new or "回滚失败" in new:
                time.sleep(1.5)
                return new.strip()
            time.sleep(0.5)
        raise SystemExit("健康检查没有结论：\n" + self.health_log())

    def notices(self):
        path = self.state / "notices.log"
        return path.read_text(encoding="utf-8") if path.exists() else ""

    def crontab(self):
        path = self.state / "crontab"
        return path.read_text() if path.exists() else ""

    def unit(self):
        return (self.sysroot / "etc/systemd/system/mihomo-manager.service").read_text()

    def auto_update_state(self):
        return json.loads((self.mihomo / "auto_update_state.json").read_text())["items"]["panel"]

    def close(self):
        try:
            self.systemctl("stop", "mihomo-manager")
        finally:
            self.gh.terminate()


def check(cond, msg):
    if not cond:
        raise SystemExit("❌ " + msg)
    log("✅ " + msg)


def cron_auto_update_line(sb):
    return next((l for l in sb.crontab().splitlines() if "# MIHOMO_AUTO_UPDATE" in l), "")


# ---------------------------------------------------------------- scenarios
def scenario_a(work, py_version, bins, files):
    log("==== 场景 A：Python → Go 0.2.0（按钮）→ Go 0.3.0（自动更新）→ 坏的 0.4.0（按钮，回滚）")
    releases = work / "releases-a"
    for v in ("0.2.0", "0.3.0"):
        publish(releases, v, bins[v], files[v])
    publish(releases, "0.4.0", bins["0.4.0-broken"], files["0.4.0"])
    sb = Sandbox(work, "sandbox-a", releases)
    try:
        sb.install_python()
        sb.systemctl("start", "mihomo-manager")
        sb.wait_up()
        check(sb.running() == ("python", py_version), f"起点：Python 版 v{py_version} 在跑")
        check("auto_update.py" in cron_auto_update_line(sb), "起点：自动更新 cron 指向 auto_update.py")

        # 1. Python → Go 0.2.0，面板按钮
        set_latest(releases, "0.2.0")
        sb.login()
        state = sb.get_json("/api/panel-upgrade-source")
        log(f"面板检查更新：latest={state['latest_version']} update_available={state['update_available']} target={state.get('target_implementation')}")
        check(state["update_available"] and state.get("target_implementation") == "go", "Python 面板发现 Go 版 v0.2.0")
        before = sb.health_log()
        res = sb.post_json("/api/control", {"action": "upgrade_panel"})
        log("「升级面板」返回：\n    " + res["message"].replace("\n", "\n    "))
        check(res["success"] and res["reload_after"] == 5, "Python→Go 桥接已安装，等待重启")
        log("健康检查：" + sb.wait_health(before))
        sb.wait_up()
        check(sb.running() == ("go", "0.2.0"), "现在跑的是 Go 版 v0.2.0")
        check("ExecStart=/usr/bin/mihomo-manager serve" in sb.unit(), "systemd 单元已换成 Go 版")
        line = cron_auto_update_line(sb)
        check("mihomo-manager auto-update" in line and "auto_update.py" not in line, f"cron 行已换成 Go 版：{line}")
        check((sb.mihomo / "manager/app.py").exists(), "Python 文件仍在 /etc/mihomo/manager（可回退）")
        check(sh([str(sb.sysroot / "usr/bin/mihomo-manager"), "version"]).stdout.strip() == "0.2.0", "/usr/bin/mihomo-manager version = 0.2.0")

        # 2. Go 0.2.0 → 0.3.0，自动更新
        set_latest(releases, "0.3.0")
        before = sb.health_log()
        r = sh([str(sb.sysroot / "usr/bin/mihomo-manager"), "auto-update", "--only", "panel", "--manual", "--json"], env=sb.env, check=False)
        report = json.loads(r.stdout)
        log(f"auto-update 退出码 {r.returncode}：{json.dumps(report['items'], ensure_ascii=False)}")
        check(report["items"][0]["result"] == "started", "自动更新：Go 版面板升级已开始")
        log("健康检查：" + sb.wait_health(before))
        sb.wait_up()
        time.sleep(1)
        check(sb.running() == ("go", "0.3.0"), "现在跑的是 Go 版 v0.3.0")
        check(sh([str(sb.sysroot / "usr/bin/mihomo-manager.bak"), "version"]).stdout.strip() == "0.2.0", "mihomo-manager.bak 是 v0.2.0")
        item = sb.auto_update_state()
        check(item.get("last_result") == "updated", f"新版本启动后把自动更新结果记为 updated：{item.get('message')}")
        check("管理面板已更新" in sb.notices(), "发了「管理面板已更新」通知")

        # 3. Go 0.3.0 → 坏的 0.4.0，面板按钮 → 回滚到 .bak
        set_latest(releases, "0.4.0")
        sb.jar.clear()
        sb.login()
        before = sb.health_log()
        notices_before = sb.notices()
        res = sb.post_json("/api/control", {"action": "upgrade_panel"})
        log("「升级面板」返回：\n    " + res["message"].replace("\n", "\n    "))
        check(res["success"], "0.4.0 通过下载校验并已安装（version 检查能过，serve 会崩）")
        log("健康检查：" + sb.wait_health(before))
        sb.wait_up()
        check(sb.running() == ("go", "0.3.0"), "健康检查失败后已换回 .bak：跑的是 Go 版 v0.3.0")
        check(sh([str(sb.sysroot / "usr/bin/mihomo-manager"), "version"]).stdout.strip() == "0.3.0", "/usr/bin/mihomo-manager 已恢复成 v0.3.0")
        failed = json.loads((sb.mihomo / "backup/go-upgrade-failed.json").read_text())
        check(failed["version"] == "0.4.0", "记录了 0.4.0 升级失败，不再自动重试")
        new_notices = sb.notices()[len(notices_before):]
        check("管理面板更新失败，已回滚" in new_notices, "发了「管理面板更新失败，已回滚」通知")
        state = sb.get_json("/api/panel-upgrade-source")
        check(not state["update_available"] and "上次升级失败" in state["message"], f"面板不再提示升级 0.4.0：{state['message']}")
    finally:
        sb.close()
    return sb


def scenario_b(work, py_version, bins, files):
    log("==== 场景 B：Python → 坏的 Go 0.2.0（自动更新）→ 回退到 Python")
    releases = work / "releases-b"
    publish(releases, "0.2.0", bins["0.2.0-broken"], files["0.2.0"])
    sb = Sandbox(work, "sandbox-b", releases)
    try:
        sb.install_python()
        sb.systemctl("start", "mihomo-manager")
        sb.wait_up()
        check(sb.running() == ("python", py_version), f"起点：Python 版 v{py_version} 在跑")
        set_latest(releases, "0.2.0")
        before = sb.health_log()
        r = sh([sys.executable, str(HERE / "python_panel.py"), "auto-update", "--only", "panel", "--manual", "--json"], env=sb.env, check=False)
        report = json.loads(r.stdout)
        log(f"auto_update.py 退出码 {r.returncode}：{json.dumps(report['items'], ensure_ascii=False)}")
        check(report["items"][0]["result"] == "started", "自动更新：开始切换到 Go 版")
        log("健康检查：" + sb.wait_health(before))
        sb.wait_up()
        check(sb.running() == ("python", py_version), f"回退成功：仍是 Python 版 v{py_version}")
        check("ExecStart=/usr/bin/python3" in sb.unit(), "systemd 单元已恢复成 Python 版")
        check(not (sb.sysroot / "usr/bin/mihomo-manager").exists(), "Go 二进制已删除（升级前不存在）")
        check("auto_update.py" in cron_auto_update_line(sb), "cron 行回到 auto_update.py（Python 版启动时改回）")
        check("管理面板切换到 Go 版失败，已回退" in sb.notices(), "发了「管理面板切换到 Go 版失败，已回退」通知")
        r = sh([sys.executable, str(HERE / "python_panel.py"), "auto-update", "--only", "panel", "--manual", "--json"], env=sb.env, check=False)
        report = json.loads(r.stdout)
        log(f"再跑一次 auto_update.py：{json.dumps(report['items'], ensure_ascii=False)}")
        check(report["items"][0]["result"] != "started", "同一个坏版本不会再自动切换")
    finally:
        sb.close()


def main():
    work = Path(sys.argv[1]).resolve() if len(sys.argv) > 1 else Path("sim-work").resolve()
    work.mkdir(parents=True, exist_ok=True)
    py_version = python_version()
    log(f"工作目录 {work}；Python 版 v{py_version}；本机架构 {ARCH}")
    bins = {v: build_binary(work, v) for v in ("0.2.0", "0.3.0")}
    bins["0.4.0-broken"] = broken_binary(work, "0.4.0")
    bins["0.2.0-broken"] = broken_binary(work, "0.2.0")
    files = {v: files_tarball(work, v) for v in ("0.2.0", "0.3.0", "0.4.0")}
    scenario_a(work, py_version, bins, files)
    scenario_b(work, py_version, bins, files)
    log("全部场景通过")


if __name__ == "__main__":
    main()
