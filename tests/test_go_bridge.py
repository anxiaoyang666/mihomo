"""Python → Go 一次性桥接（app.upgrade_panel 发现 GitHub Releases 上有更新的 Go 版时）的功能测试。

网络（api.github.com / github.com 下载）、systemctl、重启和健康检查进程都换成假的；
/etc/mihomo、/usr/bin、/etc/systemd/system 指到临时目录。假的 Go 二进制是一个 shell 脚本，
`version` 输出版本号，`ensure-cron` 什么也不做。
"""
from pathlib import Path
import hashlib
import io
import json
import os
import sys
import tarfile
import tempfile
import types
import unittest


ROOT = Path(__file__).resolve().parents[1]
APP = ROOT / "remote-root" / "etc" / "mihomo" / "manager" / "app.py"
HEALTH = ROOT / "remote-root" / "etc" / "mihomo" / "manager" / "panel_healthcheck.py"
AUTO_UPDATE = ROOT / "remote-root" / "etc" / "mihomo" / "manager" / "auto_update.py"
REPO = "https://github.com/acme/mihomo"
GO_UNIT = "[Service]\nExecStart=/usr/bin/mihomo-manager serve\n"
PY_UNIT = "[Service]\nExecStart=/usr/bin/python3 /etc/mihomo/manager/app.py\n"


def load_app(tmp_dir):
    flask = types.ModuleType("flask")

    class FakeFlask:
        permanent_session_lifetime = None
        secret_key = None

        def __init__(self, *args, **kwargs):
            self.config = {}

        def route(self, *args, **kwargs):
            return lambda func: func

    for name in ("render_template", "request", "jsonify", "Response", "redirect", "session"):
        setattr(flask, name, None)
    flask.Flask = FakeFlask
    sys.modules["flask"] = flask
    source = APP.read_text(encoding="utf-8").replace('MIHOMO_DIR = "/etc/mihomo"', f'MIHOMO_DIR = "{tmp_dir}"')
    module = types.ModuleType("mihomo_app_under_test_go_bridge")
    exec(compile(source, str(APP), "exec"), module.__dict__)
    return module


def load_module(path, name):
    import importlib.util
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def fake_binary(version):
    return f'#!/bin/sh\nif [ "$1" = version ]; then echo {version}; fi\nexit 0\n'.encode()


def make_tar(entries):
    """entries: [(name, bytes|None(dir)|('symlink', target), mode)]"""
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as archive:
        for name, body, mode in entries:
            info = tarfile.TarInfo(name)
            info.mode = mode
            if body is None:
                info.type = tarfile.DIRTYPE
                archive.addfile(info)
            elif isinstance(body, tuple):
                info.type = tarfile.SYMTYPE if body[0] == "symlink" else tarfile.LNKTYPE
                info.linkname = body[1]
                archive.addfile(info)
            else:
                info.size = len(body)
                archive.addfile(info, io.BytesIO(body))
    return buf.getvalue()


def release_files(version):
    return make_tar([
        ("remote-root", None, 0o755),
        ("remote-root/etc/mihomo/manager/app.py", f'PANEL_VERSION = "{version}"\n'.encode(), 0o644),
        ("remote-root/etc/mihomo/manager/templates/index.html", f"<form>new {version}</form>".encode(), 0o644),
        ("remote-root/etc/mihomo/scripts/notify.sh", b"echo new notify\n", 0o755),
        ("remote-root/usr/bin/mihomo", f"#!/bin/sh\necho cli {version}\n".encode(), 0o755),
        ("remote-root/etc/systemd/system/mihomo-manager.service", PY_UNIT.encode(), 0o644),
        ("go/deploy/mihomo-manager.service", GO_UNIT.encode(), 0o644),
    ])


def sha(data):
    return hashlib.sha256(data).hexdigest()


class FakeGitHub:
    def __init__(self, version, arch="amd64"):
        self.tag = "v" + version
        self.arch = arch
        self.files = {f"mihomo-manager-linux-{arch}": fake_binary(version),
                      "mihomo-manager-files.tar.gz": release_files(version)}
        self.digests = True
        self.direct_ok = True
        self.sums = None
        self.prerelease = False
        self.downloads = []

    def sums_text(self):
        if self.sums is not None:
            return self.sums
        return "".join(f"{sha(data)}  {name}\n" for name, data in sorted(self.files.items()))

    def all_files(self):
        files = dict(self.files)
        files["SHA256SUMS"] = self.sums_text().encode()
        return files

    def document(self):
        assets = []
        for name, data in self.all_files().items():
            asset = {"name": name, "size": len(data),
                     "browser_download_url": f"{REPO}/releases/download/{self.tag}/{name}"}
            if self.digests:
                asset["digest"] = "sha256:" + sha(data)
            assets.append(asset)
        return {"tag_name": self.tag, "prerelease": self.prerelease, "published_at": "2026-11-01T00:00:00Z", "assets": assets}

    def read_github_api_json(self, url, timeout=20):
        if url == "https://api.github.com/repos/acme/mihomo/releases/latest":
            return self.document(), ""
        return None, "HTTP Error 404: Not Found"

    def download_file(self, urls, output, timeout=30, max_bytes=0):
        last = ""
        for url in urls:
            self.downloads.append(url)
            if url.startswith(REPO + "/releases/download/") and not self.direct_ok:
                last = "HTTP Error 502: Bad Gateway"
                continue
            name = url.rsplit("/", 1)[1]
            data = self.all_files().get(name)
            if data is None:
                last = "HTTP Error 404: Not Found"
                continue
            Path(output).write_bytes(data)
            return True, url
        return False, last


class GoBridgeTestBase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        for key in ("MIHOMO_PANEL_IMPL", "GH_PROXY_BINARIES"):
            os.environ.pop(key, None)
        app = self.app = load_app(self.tmp.name)
        self.sysroot = self.dir / "sysroot"
        app.USR_BIN_DIR = str(self.sysroot / "usr/bin")
        app.SYSTEMD_DIR = str(self.sysroot / "etc/systemd/system")
        app.LOGROTATE_FILE = str(self.sysroot / "etc/logrotate.d/mihomo")
        app.SCRIPT_DIR = str(self.dir / "scripts")
        # 当前安装：Python 版
        (self.dir / "manager/templates").mkdir(parents=True)
        (self.dir / "manager/app.py").write_text(f'PANEL_VERSION = "{app.PANEL_VERSION}"\n')
        (self.dir / "manager/templates/index.html").write_text("<form>old</form>")
        (self.dir / "scripts").mkdir()
        (self.dir / "scripts/notify.sh").write_text("echo old notify\n")
        Path(app.SYSTEMD_DIR).mkdir(parents=True)
        Path(app.panel_unit_file()).write_text(PY_UNIT)
        Path(app.USR_BIN_DIR).mkdir(parents=True)
        Path(app.USR_BIN_DIR, "mihomo").write_text("old cli")
        (self.dir / ".env").write_text(f"MIHOMO_PANEL_REPO_URL={REPO}\nWEB_PORT=17838\n")
        self.env_before = (self.dir / ".env").read_text()

        self.gh = FakeGitHub("9.0.0")
        app.read_github_api_json = self.gh.read_github_api_json
        app.download_file = self.gh.download_file
        self.ran = []
        self.ensure_cron_ok = True
        real_run_args = app.run_args

        def run_args(args, timeout=30):
            self.ran.append(list(args))
            if args[0] == "systemctl":
                return True, ""
            if args[0] == app.go_panel_bin() and args[1:] == ["ensure-cron"]:
                return (True, "") if self.ensure_cron_ok else (False, "crontab: boom")
            return real_run_args(args, timeout)

        app.run_args = run_args
        self.scheduled = []
        app.schedule_panel_upgrade_restart = lambda root, extra=None: self.scheduled.append((root, extra)) or "已安排健康检查"
        self.notices = []
        app.notify_event = lambda level, subject, lines, **kw: self.notices.append((level, subject, list(lines)))
        self.python_cron_restored = []
        app.ensure_auto_update_cron = lambda settings=None: self.python_cron_restored.append(True) or (True, "")
        self.machine = "x86_64"
        real_candidate = app.go_bridge_candidate
        app.go_bridge_candidate = lambda settings=None, env=None, machine=None: real_candidate(settings, env, machine or self.machine)

    def tearDown(self):
        self.tmp.cleanup()

    def unchanged(self):
        app = self.app
        self.assertFalse(os.path.exists(app.go_panel_bin()))
        self.assertEqual(Path(app.panel_unit_file()).read_text(), PY_UNIT)
        self.assertEqual((self.dir / "manager/templates/index.html").read_text(), "<form>old</form>")
        self.assertEqual((self.dir / ".env").read_text(), self.env_before)


class ReleaseParsingTest(GoBridgeTestBase):
    def test_candidate_is_offered_for_newer_complete_release(self):
        release, reason = self.app.go_bridge_candidate()
        self.assertEqual(reason, "")
        self.assertEqual((release["version"], release["tag"], release["arch"]), ("9.0.0", "v9.0.0", "amd64"))
        self.assertTrue(release["assets"]["binary"]["url"].endswith("/v9.0.0/mihomo-manager-linux-amd64"))

    def test_arm64_machine_picks_arm64_asset(self):
        self.gh = FakeGitHub("9.0.0", arch="arm64")
        self.app.read_github_api_json = self.gh.read_github_api_json
        self.machine = "aarch64"
        release, _ = self.app.go_bridge_candidate()
        self.assertEqual(release["assets"]["binary"]["name"], "mihomo-manager-linux-arm64")
        self.machine = "x86_64"
        release, reason = self.app.go_bridge_candidate()
        self.assertIsNone(release)
        self.assertIn("mihomo-manager-linux-amd64", reason)

    def test_unsupported_machine(self):
        self.machine = "mips"
        release, reason = self.app.go_bridge_candidate()
        self.assertIsNone(release)
        self.assertIn("没有对应的 Go 版二进制", reason)

    def test_python_switch_keeps_python(self):
        with open(self.dir / ".env", "a") as f:
            f.write("MIHOMO_PANEL_IMPL=python\n")
        self.assertEqual(self.app.go_bridge_candidate()[0], None)
        os.environ["MIHOMO_PANEL_IMPL"] = "auto"  # 进程环境优先
        try:
            self.assertIsNotNone(self.app.go_bridge_candidate()[0])
        finally:
            os.environ.pop("MIHOMO_PANEL_IMPL")

    def test_not_newer_prerelease_bad_tag_foreign_url_are_rejected(self):
        app = self.app
        doc = self.gh.document()
        cases = {
            "预发布": dict(doc, prerelease=True),
            "不是 vX.Y.Z": dict(doc, tag_name="v9.0.0-rc1"),
            "没有 SHA256SUMS": dict(doc, assets=[a for a in doc["assets"] if a["name"] != "SHA256SUMS"]),
            "不是本仓库": dict(doc, assets=[dict(a, browser_download_url="https://evil.example/" + a["name"]) for a in doc["assets"]]),
        }
        for expected, document in cases.items():
            with self.subTest(expected):
                release, reason = app.parse_go_release(document, "acme", "mihomo", "amd64")
                self.assertIsNone(release)
                self.assertIn(expected, reason)
        old = FakeGitHub("0.0.1")
        app.read_github_api_json = old.read_github_api_json
        release, reason = app.go_bridge_candidate()
        self.assertIsNone(release)
        self.assertIn("比当前 v", reason)

    def test_same_version_go_release_is_still_a_switch(self):
        # 现有设备先按原流程升级到带桥接代码的 Python vX，再切到同为 vX 的 Go 发布
        same = FakeGitHub(self.app.PANEL_VERSION)
        self.app.read_github_api_json = same.read_github_api_json
        release, reason = self.app.go_bridge_candidate()
        self.assertEqual((release or {}).get("version"), self.app.PANEL_VERSION, reason)

    def test_failed_version_is_not_retried_but_next_one_is(self):
        self.app.mark_go_upgrade_failed("9.0.0", "boom")
        release, reason = self.app.go_bridge_candidate()
        self.assertIsNone(release)
        self.assertIn("上次切换失败", reason)
        self.gh.tag = "v9.0.1"
        self.gh.files["mihomo-manager-linux-amd64"] = fake_binary("9.0.1")
        self.assertEqual(self.app.go_bridge_candidate()[0]["version"], "9.0.1")

    def test_panel_upgrade_state_reports_go_target(self):
        self.app.remote_panel_version = lambda settings=None: {"success": False, "latest_version": "", "source": "", "message": "x"}
        state = self.app.panel_upgrade_state()
        self.assertEqual((state["update_available"], state["latest_version"], state["target_implementation"]), (True, "9.0.0", "go"))

    def test_sha256sums_parser(self):
        h = "a" * 64
        self.assertEqual(self.app.parse_sha256sums(f"{h}  one\n{h.upper()} *two\nnoise\n"), {"one": h, "two": h})


class BridgeInstallTest(GoBridgeTestBase):
    def test_successful_bridge_installs_go_and_arms_rollback(self):
        app = self.app
        ok, message, reload = app.upgrade_panel()
        self.assertTrue(ok, message)
        self.assertTrue(reload)
        self.assertIn("切换到 Go 版", message)
        binary = Path(app.go_panel_bin())
        self.assertEqual(binary.read_bytes(), fake_binary("9.0.0"))
        self.assertTrue(os.access(binary, os.X_OK))
        self.assertEqual(Path(app.panel_unit_file()).read_text(), GO_UNIT)
        self.assertIn("new 9.0.0", (self.dir / "manager/templates/index.html").read_text())
        # Python 文件保留（换成同一版本的 app.py），方便回退
        self.assertIn('PANEL_VERSION = "9.0.0"', (self.dir / "manager/app.py").read_text())
        self.assertIn("cli 9.0.0", Path(app.USR_BIN_DIR, "mihomo").read_text())
        self.assertEqual((self.dir / ".env").read_text(), self.env_before)
        self.assertEqual([name for name in os.listdir(app.USR_BIN_DIR) if name.endswith(".new")], [])
        # cron 由 Go 版写；daemon-reload 在 ensure-cron 之前
        self.assertIn([app.go_panel_bin(), "ensure-cron"], self.ran)
        self.assertLess(self.ran.index(["systemctl", "daemon-reload"]), self.ran.index([app.go_panel_bin(), "ensure-cron"]))
        # 备份 + 健康检查计划
        (backup_root, extra), = self.scheduled
        manifest = json.loads(Path(backup_root, "manifest.json").read_text())
        go_entry = next(item for item in manifest if item["target"] == app.go_panel_bin())
        self.assertFalse(go_entry["existed"])
        self.assertEqual(Path(backup_root, app.panel_unit_file().lstrip("/")).read_text(), PY_UNIT)
        self.assertEqual(extra["rollback_marker"]["path"], app.go_upgrade_failed_path())
        self.assertIn('"version": "9.0.0"', extra["rollback_marker"]["content"])
        self.assertEqual(extra["rollback_notify"][:2], ["bash", f"{app.SCRIPT_DIR}/notify.sh"])
        self.assertIn("已回退", extra["rollback_notify"][2])
        self.assertEqual(self.notices, [])
        # 下载全部走直连
        self.assertTrue(all(url.startswith(REPO) for url in self.gh.downloads))

    def test_install_failure_restores_python_and_notifies(self):
        app = self.app
        self.ensure_cron_ok = False
        ok, message, reload = app.upgrade_panel()
        self.assertFalse(ok)
        self.assertFalse(reload)
        self.assertIn("已自动回退到 Python 版", message)
        self.assertIn("crontab: boom", message)
        self.unchanged()
        self.assertEqual(self.python_cron_restored, [True])
        self.assertEqual(app.go_upgrade_failed_version(), "9.0.0")
        self.assertEqual(self.scheduled, [])
        self.assertEqual(self.notices[0][:2], ("fail", "管理面板切换到 Go 版失败"))

    def test_auto_update_path_does_not_double_notify(self):
        self.ensure_cron_ok = False
        ok, _message, _reload = self.app.upgrade_panel(notify_failure=False)
        self.assertFalse(ok)
        self.assertEqual(self.notices, [])

    def add_env(self, text):
        with open(self.dir / ".env", "a") as f:
            f.write(text)
        self.env_before = (self.dir / ".env").read_text()

    def assert_verify_failure(self, expected):
        ok, message, reload = self.app.upgrade_panel()
        self.assertFalse(ok)
        self.assertFalse(reload)
        self.assertIn("没有改动任何文件", message)
        self.assertIn(expected, message)
        self.unchanged()
        self.assertEqual(self.scheduled, [])
        self.assertEqual(self.app.go_upgrade_failed_version(), "", "下载/校验失败下次还要重试")
        self.assertEqual(len(self.notices), 1)
        return message

    def test_tampered_binary_fails_digest(self):
        doc = self.gh.document()
        self.gh.files["mihomo-manager-linux-amd64"] += b"# tampered\n"
        self.app.read_github_api_json = lambda url, timeout=20: (doc, "")
        self.assert_verify_failure("digest 不一致")

    def test_sha256sums_mismatch_without_api_digest(self):
        self.gh.digests = False
        files = self.gh.files
        self.gh.sums = f"{'0' * 64}  mihomo-manager-linux-amd64\n{sha(files['mihomo-manager-files.tar.gz'])}  mihomo-manager-files.tar.gz\n"
        self.assert_verify_failure("与 SHA256SUMS 不一致")

    def test_proxy_download_without_digest_is_refused(self):
        self.add_env("GH_PROXY=https://proxy.example/\nGH_PROXY_BINARIES=true\n")
        self.gh.digests = False
        self.gh.direct_ok = False
        self.assert_verify_failure("代理")
        self.assertTrue(self.gh.downloads[-1].startswith("https://proxy.example/https://github.com/"))

    def test_proxy_download_with_digest_is_accepted(self):
        self.add_env("GH_PROXY=https://proxy.example/\nGH_PROXY_BINARIES=true\n")
        self.gh.direct_ok = False
        ok, message, _ = self.app.upgrade_panel()
        self.assertTrue(ok, message)

    def test_proxy_is_not_used_without_gh_proxy_binaries(self):
        self.add_env("GH_PROXY=https://proxy.example/\n")
        self.gh.direct_ok = False
        self.assert_verify_failure("下载")
        self.assertFalse(any("proxy.example" in url for url in self.gh.downloads))

    def test_binary_with_wrong_version(self):
        self.gh.files["mihomo-manager-linux-amd64"] = fake_binary("1.0.0")
        self.assert_verify_failure("报告的版本是 1.0.0")

    def test_files_of_another_version(self):
        self.gh.files["mihomo-manager-files.tar.gz"] = release_files("8.0.0")
        self.assert_verify_failure("面板版本 8.0.0")

    def test_unsafe_tar_members(self):
        cases = {
            "symlink": [("remote-root/x", ("symlink", "/etc/passwd"), 0o777)],
            "hardlink": [("remote-root/x", ("hardlink", "remote-root/y"), 0o644)],
            "dotdot": [("remote-root/../../evil", b"x", 0o644)],
            "outside": [("etc/evil", b"x", 0o644)],
            "absolute": [("/remote-root/x", b"x", 0o644)],
            "go other": [("go/internal/x.go", b"x", 0o644)],
        }
        for name, entries in cases.items():
            with self.subTest(name):
                self.notices.clear()
                self.gh.files["mihomo-manager-files.tar.gz"] = make_tar(entries)
                self.assert_verify_failure("无法解压")
                self.assertFalse((self.dir.parent / "evil").exists())


class HealthcheckRollbackTest(GoBridgeTestBase):
    """真的执行 panel_healthcheck.py 的回退：/login 一直打不开 → 恢复 Python 版 + 记录 + 发通知。"""

    def test_failed_probe_restores_python_marks_version_and_notifies(self):
        app = self.app
        ok, message, _ = app.upgrade_panel()
        self.assertTrue(ok, message)
        (backup_root, extra), = self.scheduled
        notice_file = self.dir / "notice.txt"
        plan = app.panel_healthcheck_plan(backup_root, extra)
        plan.update({"control_service": False, "attempts": 2, "interval": 0, "initial_wait": 0, "pid_wait": 0,
                     "url": "http://127.0.0.1:9/login", "log_path": str(self.dir / "health.log"),
                     "armed_path": str(self.dir / "armed")})
        plan["rollback_notify"] = ["sh", "-c", 'printf "%s\\n%s" "$1" "$2" > "$3"', "sh",
                                   extra["rollback_notify"][2], extra["rollback_notify"][3], str(notice_file)]
        health = load_module(HEALTH, "panel_healthcheck_under_test")
        health.probe_once = lambda url: False
        self.assertEqual(health.run(plan), 1)
        self.unchanged()
        self.assertEqual(app.go_upgrade_failed_version(), "9.0.0")
        notice = notice_file.read_text()
        self.assertIn("管理面板切换到 Go 版失败，已回退", notice)
        self.assertIn(f"已回退到 Python 版 v{app.PANEL_VERSION}", notice)
        self.assertIn("已回滚到升级前的备份", (self.dir / "health.log").read_text())


class AutoUpdateBridgeTest(GoBridgeTestBase):
    def setUp(self):
        super().setUp()
        sys.path.insert(0, str(AUTO_UPDATE.parent))
        self.au = load_module(AUTO_UPDATE, "auto_update_under_test_go_bridge")
        self.calls = []
        self.app.upgrade_panel = lambda **kw: self.calls.append(kw) or (True, "ok", True)
        self.app.AUTO_UPDATE_LOG = str(self.dir / "auto-update.log")

    def rt(self, now):
        return self.au.Runtime(self.app, now=lambda: now, notify=lambda t, c: None, echo=lambda *_: None,
                               lock_path=str(self.dir / "lock"))

    def settings(self, **kw):
        values = dict(self.app.AUTO_UPDATE_DEFAULTS)
        values.update(kw)
        return values

    def test_go_release_is_offered_and_upgrade_runs_without_own_notice(self):
        published = self.au.parse_github_time("2026-11-01T00:00:00Z")
        rt = self.rt(published + 86400)
        report = self.au.check_panel(rt, self.settings(panel_min_age_days=2))
        self.assertEqual(report["result"], "skipped")
        self.assertIn("Go 版 v9.0.0 发布距今 1.0 天，不足 2 天", report["message"])
        report = self.au.run_panel_upgrade(rt, self.app.read_auto_update_state(rt.state_file), self.settings(panel_min_age_days=0))
        self.assertEqual((report["result"], report["to"]), ("started", "9.0.0"))
        self.assertEqual(self.calls, [{"notify_failure": False}])

    def test_without_go_release_falls_back_to_python_flow(self):
        self.app.read_github_api_json = lambda url, timeout=20: (None, "HTTP Error 404: Not Found")
        self.app.remote_panel_version = lambda settings=None: {"success": True, "latest_version": self.app.PANEL_VERSION}
        report = self.au.check_panel(self.rt(0), self.settings())
        self.assertEqual(report["result"], "up_to_date")


if __name__ == "__main__":
    unittest.main()


class InstallScriptKeepsGoTest(unittest.TestCase):
    """install.sh 重跑时：已装 Go 版就保持 Go 版；MIHOMO_PANEL_IMPL=python 才换回 Python 版并写进 .env。"""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        (self.dir / "payload/etc/systemd/system").mkdir(parents=True)
        (self.dir / "payload/etc/systemd/system/mihomo-manager.service").write_text(PY_UNIT)
        self.unit = self.dir / "mihomo-manager.service"
        self.bin = self.dir / "mihomo-manager"

    def tearDown(self):
        self.tmp.cleanup()

    def install(self, env=None, dotenv=""):
        (self.dir / ".env").write_text(dotenv)
        # 去掉最后的 main "$@"，只载入函数，再把路径指到临时目录
        script = (ROOT / "install.sh").read_text(encoding="utf-8").rsplit('main "$@"', 1)[0]
        body = (f'{script}\nINSTALL_DIR="{self.dir}"; PANEL_UNIT="{self.unit}"; GO_PANEL_BIN="{self.bin}"\n'
                f'install_panel_unit "{self.dir}/payload"\npersist_panel_impl\n')
        merged = {k: v for k, v in os.environ.items() if k != "MIHOMO_PANEL_IMPL"}
        merged.update(env or {})
        import subprocess
        result = subprocess.run(["bash", "-c", body], capture_output=True, text=True, env=merged, timeout=60)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stderr

    def go_installed(self):
        self.bin.write_bytes(fake_binary("9.0.0"))
        self.bin.chmod(0o755)
        self.unit.write_text(GO_UNIT)

    def test_python_install_gets_python_unit(self):
        self.install()
        self.assertEqual(self.unit.read_text(), PY_UNIT)

    def test_go_install_is_kept(self):
        self.go_installed()
        out = self.install()
        self.assertEqual(self.unit.read_text(), GO_UNIT)
        self.assertIn("保留 Go 版", out)
        self.assertNotIn("MIHOMO_PANEL_IMPL", (self.dir / ".env").read_text())

    def test_env_switch_goes_back_to_python_and_is_persisted(self):
        self.go_installed()
        out = self.install(env={"MIHOMO_PANEL_IMPL": "python"})
        self.assertEqual(self.unit.read_text(), PY_UNIT)
        self.assertIn("换回 Python 版", out)
        self.assertIn("MIHOMO_PANEL_IMPL=python", (self.dir / ".env").read_text())
        self.assertTrue(self.bin.exists(), "Go 二进制留在原处，方便再切回去")

    def test_dotenv_switch_is_honoured(self):
        self.go_installed()
        self.install(dotenv="MIHOMO_PANEL_IMPL=python\n")
        self.assertEqual(self.unit.read_text(), PY_UNIT)
