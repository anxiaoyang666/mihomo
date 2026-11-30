#!/usr/bin/env python3
"""Drive the Python panel (Flask test client) and the Go panel (real HTTP)
with the same requests against two identical temp MIHOMO_DIRs, and diff the
responses and the files they leave behind.

    go build -o /tmp/mihomo-manager ./cmd/mihomo-manager
    python3 go/scripts/compare_http.py /tmp/mihomo-manager      # needs flask + pyyaml

crontab / systemctl / mihomo-core are replaced by shims on PATH, so nothing
on the host is touched.
"""
import http.cookiejar
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import types
import urllib.error
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
REMOTE = ROOT / "remote-root" / "etc" / "mihomo"
BIN = os.path.abspath(sys.argv[1])
WORK = Path(tempfile.mkdtemp(prefix="mihomo-cmp."))
SHIMS = WORK / "shims"

ENV = """WEB_USER=admin
WEB_SECRET=s3cret-pass
WEB_PORT={port}
WEB_HOST=127.0.0.1
SITE_NAME='测试站'
CONFIG_MODE=airport
SUB_URL_AIRPORT='https://a.example/sub\\nhttps://b.example/sub'
NOTIFY_API=false
LOCAL_CIDR=192.168.50.0/24
CRON_SUB_ENABLED=true
CRON_SUB_SCHED='0 5 * * *'
RULE_SYNC_TOKEN=tok-123
RULE_SYNC_PEERS=
MIHOMO_CONTROLLER=127.0.0.1:1
"""


def shim(name, body):
    path = SHIMS / name
    path.write_text("#!/bin/bash\n" + body + "\n")
    path.chmod(0o755)


def make_dir(tag, port):
    d = WORK / tag
    (d / "manager").mkdir(parents=True)
    shutil.copytree(REMOTE / "manager" / "templates", d / "manager" / "templates")
    shutil.copytree(REMOTE / "manager" / "static", d / "manager" / "static")
    shutil.copytree(REMOTE / "scripts", d / "scripts")
    shutil.copy(REMOTE / "templates" / "default.yaml", d / "config.yaml")
    (d / ".env").write_text(ENV.format(port=port))
    (d / "log").mkdir()
    (d / "log" / "mihomo.log").write_text(
        'time="2025-06-01T10:00:00Z" level=info msg="start"\n'
        'time="2025-06-01T10:00:01Z" level=warning msg="dns slow"\n'
        'time="2025-06-01T10:00:02Z" level=error msg="dial failed"\n')
    return d


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


SHIMS.mkdir(parents=True)
shim("crontab", 'f="${CRONTAB_FILE:?}"; if [ "$1" = "-l" ]; then [ -f "$f" ] && cat "$f" || { echo "no crontab" >&2; exit 1; }; else cat > "$f"; fi')
shim("systemctl", 'echo "$@" >> "${SYSTEMCTL_LOG:?}"; [ "$1" = is-active ] && { echo inactive; exit 3; }; exit 0')
shim("mihomo-core", '[ "$1" = -v ] && { echo "Mihomo Meta v1.19.10 linux amd64"; exit 0; }; [ "$1" = -t ] && { echo "configuration file test is successful"; exit 0; }; exit 1')
shim("systemd-run", 'exit 1')
shim("ip", 'exit 1')

go_port = free_port()
py_dir = make_dir("py", go_port)
go_dir = make_dir("go", go_port)
base_env = dict(os.environ, PATH=f"{SHIMS}:{os.environ['PATH']}")

# ------------------------------------------------------------------ python
os.environ.update(PATH=base_env["PATH"], CRONTAB_FILE=str(WORK / "py.crontab"), SYSTEMCTL_LOG=str(WORK / "py.systemctl"))
for k in ("WEB_USER", "WEB_SECRET"):
    os.environ.pop(k, None)
src = (REMOTE / "manager" / "app.py").read_text(encoding="utf-8")
src = src.replace('MIHOMO_DIR = "/etc/mihomo"', f'MIHOMO_DIR = "{py_dir}"').replace('"/etc/mihomo/scripts"', f'"{py_dir}/scripts"')
src = src.replace('"/var/log/', f'"{py_dir}/log/').replace('"/usr/bin/mihomo-core"', f'"{SHIMS}/mihomo-core"')
sys.path.insert(0, str(REMOTE / "manager"))
pyapp = types.ModuleType("app")
pyapp.__file__ = str(REMOTE / "manager" / "app.py")
sys.modules["app"] = pyapp
exec(compile(src, "app.py", "exec"), pyapp.__dict__)
client = pyapp.app.test_client()


def py_req(method, path, body=None, headers=None, form=None):
    h = dict(headers or {})
    kw = {}
    if body is not None:
        kw["json"] = body
    if form is not None:
        kw["data"] = form
    r = client.open(path, method=method, headers=h, **kw)
    return r.status_code, r.get_data().decode("utf-8", "replace"), r.headers


# ------------------------------------------------------------------ go
genv = dict(base_env, MIHOMO_DIR=str(go_dir), MIHOMO_LOG_DIR=str(go_dir / "log"), MIHOMO_CORE_BIN=str(SHIMS / "mihomo-core"),
            CRONTAB_FILE=str(WORK / "go.crontab"), SYSTEMCTL_LOG=str(WORK / "go.systemctl"))
for k in ("WEB_USER", "WEB_SECRET"):
    genv.pop(k, None)
proc = subprocess.Popen([BIN, "serve"], env=genv, stdout=open(WORK / "go.stdout", "w"), stderr=subprocess.STDOUT)
for _ in range(100):
    try:
        socket.create_connection(("127.0.0.1", go_port), timeout=0.2).close()
        break
    except OSError:
        time.sleep(0.1)
jar = http.cookiejar.CookieJar()


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *a, **k):
        return None


opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar), NoRedirect)


def go_req(method, path, body=None, headers=None, form=None):
    h = dict(headers or {})
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        h["Content-Type"] = "application/json"
    if form is not None:
        data = urllib.parse.urlencode(form).encode()
        h["Content-Type"] = "application/x-www-form-urlencoded"
    req = urllib.request.Request(f"http://127.0.0.1:{go_port}{path}", data=data, headers=h, method=method)
    try:
        with opener.open(req, timeout=30) as r:
            return r.status, r.read().decode("utf-8", "replace"), r.headers
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode("utf-8", "replace"), e.headers


# ------------------------------------------------------------------ compare
VOLATILE = {"server_time", "updated_at", "started_at", "now", "mtime", "last_check", "time", "generated_at", "uptime"}
XHR = {"X-Requested-With": "XMLHttpRequest"}
results = []


def scrub(v):
    if isinstance(v, dict):
        return {k: ("<t>" if k in VOLATILE else scrub(x)) for k, x in v.items()}
    if isinstance(v, list):
        return [scrub(x) for x in v]
    return v


def body_of(text):
    try:
        return scrub(json.loads(text))
    except ValueError:
        return text.strip()[:200]


def compare(label, method, path, body=None, headers=None, form=None, keys=None, html=False):
    ps, pt, ph = py_req(method, path, body, headers, form)
    gs, gt, gh = go_req(method, path, body, headers, form)
    pb, gb = body_of(pt), body_of(gt)
    if 300 <= ps < 400 or 300 <= gs < 400:
        pb, gb = "Location: " + str(ph.get("Location", "")).replace("http://localhost", ""), "Location: " + str(gh.get("Location", ""))
    elif html and ps == gs == 404:
        pb = gb = "404"  # error page wording is the framework's
    elif html and path.startswith("/static/"):
        import hashlib
        pb = (hashlib.sha256(pt.encode()).hexdigest()[:16], ph.get("Content-Type"))
        gb = (hashlib.sha256(gt.encode()).hexdigest()[:16], gh.get("Content-Type"))
    elif html:
        pb, gb = ("html" if "<html" in pt.lower() else pt[:80]), ("html" if "<html" in gt.lower() else gt[:80])
    if keys and isinstance(pb, dict) and isinstance(gb, dict):
        pb = {k: pb.get(k) for k in keys}
        gb = {k: gb.get(k) for k in keys}
    same = ps == gs and pb == gb
    results.append(same)
    print(("same " if same else "DIFF ") + f" {label}: status {ps}/{gs}")
    if not same:
        if isinstance(pb, dict) and isinstance(gb, dict):
            for k in sorted(set(pb) | set(gb)):
                if pb.get(k) != gb.get(k):
                    print(f"        {k}: py={json.dumps(pb.get(k), ensure_ascii=False)[:200]} go={json.dumps(gb.get(k), ensure_ascii=False)[:200]}")
        else:
            print("        py:", json.dumps(pb, ensure_ascii=False)[:400])
            print("        go:", json.dumps(gb, ensure_ascii=False)[:400])
    return ph, gh


try:
    compare("unauth api", "GET", "/api/settings")
    compare("unauth page", "GET", "/", html=True)
    compare("site-info (no login)", "GET", "/api/site-info")
    compare("login page", "GET", "/login", html=True)
    compare("login wrong password", "POST", "/login", form={"username": "admin", "password": "nope"}, html=True)
    compare("login ok", "POST", "/login", form={"username": "admin", "password": "s3cret-pass"}, html=True)
    compare("index", "GET", "/", html=True)
    compare("static png", "GET", "/static/logo.png", html=True)
    compare("static traversal", "GET", "/static/../app.py", html=True)
    compare("status", "GET", "/api/status")
    compare("settings", "GET", "/api/settings")
    compare("rule-sync-settings", "GET", "/api/rule-sync-settings")
    compare("rules force-cn", "GET", "/api/rules/force-cn")
    compare("rules unknown", "GET", "/api/rules/bogus")
    compare("config get", "GET", "/api/config")
    compare("security-status", "GET", "/api/security-status")
    compare("ikuai-settings", "GET", "/api/ikuai-settings")
    # Go runs the device sampler (the Flask test client does not), and the
    # connection error text comes from a different HTTP client.
    compare("devices", "GET", "/api/devices", keys=["devices", "neighbours", "summary", "ikuai"])
    compare("logs core", "GET", "/api/logs?source=core")
    compare("logs core error", "GET", "/api/logs?source=core&level=error")
    compare("logs bad source", "GET", "/api/logs?source=nope")
    compare("notify-log", "GET", "/api/notify-log")
    compare("auto-update", "GET", "/api/auto-update", keys=["settings", "running", "panel_version", "labels"])
    compare("sync job latest", "GET", "/api/rule-sync-jobs/latest")
    compare("sync job missing", "GET", "/api/rule-sync-jobs/zzz")
    compare("POST without XHR", "POST", "/api/control", body={"action": "start"})
    compare("control unknown", "POST", "/api/control", body={"action": "rm"}, headers=XHR)
    compare("control start", "POST", "/api/control", body={"action": "start"}, headers=XHR)
    compare("config unchanged", "POST", "/api/config", body={"content": (REMOTE / "templates/default.yaml").read_text()}, headers=XHR)
    compare("config non-text", "POST", "/api/config", body={"content": 5}, headers=XHR)
    compare("rules save force-cn", "POST", "/api/rules/force-cn", body={"content": "a.cn\nb.cn\n"}, headers=XHR)
    compare("rules save same again", "POST", "/api/rules/force-cn", body={"content": "a.cn\nb.cn\n"}, headers=XHR)
    compare("rules save bad", "POST", "/api/rules/force-nocn", body={"content": "bad domain\n"}, headers=XHR)
    compare("rules after save", "GET", "/api/rules/force-cn")
    compare("rule-sync bad token", "POST", "/api/rule-sync", body={"token": "x", "rules": {}})
    compare("rule-sync not object", "POST", "/api/rule-sync", body=[1, 2], headers={"X-Mosdns-Sync-Token": "tok-123"})
    compare("rule-sync ok", "POST", "/api/rule-sync", body={"token": "tok-123", "rules": {"force-nocn": "openai.com\n"}}, keys=["success"])
    compare("settings save", "POST", "/api/settings", body={"site_name": "新站", "local_cidr": "10.0.0.5", "cron_sub_enabled": True, "cron_sub_mode": "daily", "cron_sub_time": "06:30"}, headers=XHR)
    compare("settings bad site", "POST", "/api/settings", body={"site_name": "a\"b"}, headers=XHR)
    compare("settings after save", "GET", "/api/settings")
    compare("auto-update settings", "POST", "/api/auto-update/settings", body={"enabled": True, "time": "03:10", "core_min_age_days": 5, "panel_min_age_days": 0, "ui_interval_days": 7}, headers=XHR)
    compare("auto-update settings bad", "POST", "/api/auto-update/settings", body={"time": "25:00"}, headers=XHR)
    compare("device note bad ip", "POST", "/api/devices/not-an-ip/note", body={"note": "x"}, headers=XHR)
    compare("device note non-text", "POST", "/api/devices/192.168.1.2/note", body={"note": 5}, headers=XHR)
    compare("account wrong current", "POST", "/api/account", body={"current_password": "x", "web_user": "admin"}, headers=XHR)
    compare("account bad user", "POST", "/api/account", body={"current_password": "s3cret-pass", "web_user": "a"}, headers=XHR)
    compare("logout", "POST", "/logout", html=True)
    compare("after logout", "GET", "/api/status")

    # files left behind
    def rel_files(d):
        skip = {"manager", "scripts", "log"}
        out = {}
        for p in sorted(d.rglob("*")):
            r = p.relative_to(d)
            if r.parts[0] in skip or p.is_dir() or r.parts[0] == "backup":
                continue
            out[str(r)] = p.read_text(errors="replace")
        return out

    pf, gf = rel_files(py_dir), rel_files(go_dir)
    ignore = {"devices.json", "traffic_daily.json"}
    for name in sorted(set(pf) | set(gf)):
        if name in ignore:
            continue
        a, b = pf.get(name), gf.get(name)
        if name == ".env":
            strip = lambda t: "\n".join(l for l in (t or "").splitlines() if not l.startswith(("WEB_SESSION_SECRET=", "WEB_SECRET=", "WEB_PORT=")))
            a, b = strip(a), strip(b)
        same = a == b
        results.append(same)
        print(("same " if same else "DIFF ") + f" file {name}" + ("" if same else f" (py {len(a or '')} bytes, go {len(b or '')} bytes)"))
        if not same and a and b:
            import difflib
            for line in list(difflib.unified_diff(a.splitlines(), b.splitlines(), "py", "go", lineterm="", n=1))[:30]:
                print("        " + line)
    pc = (WORK / "py.crontab").read_text() if (WORK / "py.crontab").exists() else ""
    gc = (WORK / "go.crontab").read_text() if (WORK / "go.crontab").exists() else ""
    norm_cron = lambda t, d, exe: t.replace(str(d), "<DIR>").replace(exe, "<EXE>")
    print("py crontab:\n  " + norm_cron(pc, py_dir, "/usr/bin/python3 <DIR>/manager/auto_update.py").replace("\n", "\n  "))
    print("go crontab:\n  " + norm_cron(gc, go_dir, BIN).replace("\n", "\n  "))
finally:
    proc.terminate()
    proc.wait(timeout=10)
    print("go server exit code after SIGTERM:", proc.returncode)
    print("go log:", (WORK / "go.stdout").read_text()[-600:])
print(f"\n{sum(results)}/{len(results)} identical")
if os.environ.get("KEEP_WORK"):
    print("work dir kept:", WORK)
else:
    shutil.rmtree(WORK, ignore_errors=True)
sys.exit(0 if all(results) else 1)
