#!/usr/bin/env python3
"""Generate go/testdata/golden.json from the Python implementation.

The Go tests (internal/panel/golden_test.go etc.) replay every case and
require identical output, so the Go port stays behaviour-compatible.

    python3 -m venv /tmp/venv && /tmp/venv/bin/pip install flask pyyaml
    /tmp/venv/bin/python go/testdata/gen_golden.py
"""
import json
import os
import sys
import tempfile
import types
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
MANAGER = ROOT / "remote-root" / "etc" / "mihomo" / "manager"
TEMPLATE = ROOT / "remote-root" / "etc" / "mihomo" / "templates" / "default.yaml"
OUT = Path(__file__).resolve().parent / "golden.json"

TMP = tempfile.mkdtemp(prefix="mihomo-golden.")
sys.path.insert(0, str(MANAGER))


def load_app():
    source = (MANAGER / "app.py").read_text(encoding="utf-8").replace('MIHOMO_DIR = "/etc/mihomo"', f'MIHOMO_DIR = "{TMP}"')
    module = types.ModuleType("app")
    module.__file__ = str(MANAGER / "app.py")
    exec(compile(source, str(MANAGER / "app.py"), "exec"), module.__dict__)
    sys.modules["app"] = module
    return module


app = load_app()
import auto_update  # noqa: E402
import notify_format  # noqa: E402

cases = []


def norm(v):
    if isinstance(v, tuple):
        return [norm(x) for x in v]
    if isinstance(v, list):
        return [norm(x) for x in v]
    if isinstance(v, (set, frozenset)):
        return sorted(norm(x) for x in v)
    if isinstance(v, dict):
        return {str(k): norm(x) for k, x in v.items()}
    if isinstance(v, bytes):
        return v.hex()
    return v


def case(fn, *args, out=None, call=None):
    target = call or fn
    func = target if callable(target) else None
    if func is None:
        mod, _, name = target.partition(".")
        func = getattr({"app": app, "au": auto_update, "nf": notify_format}[mod], name)
    cases.append({"fn": fn, "args": norm(list(args)), "out": norm(func(*args))})


# ------------------------------------------------------------------ .env
ENV_LINES = [
    "KEY=value", "export KEY=value", "  KEY = spaced", "KEY='single quoted'", 'KEY="double quoted"',
    "KEY=$'a\\nb\\tc\\\\d\\'e'", "KEY='unterminated", "KEY=a\\ b", "KEY=  ", "# comment", "", "NOEQUALS",
    "KEY=a#b", "KEY='it'\"'\"'s'", "KEY=\"x\\\"y\"", "1BAD=x", "KEY=$'\\x41\\101'", "KEY=one two",
]
for line in ENV_LINES:
    case("parse_env_line", line, call="app.parse_env_line")
for value in ["", "plain", "has space", "it's", "a\nb", "$HOME", "中文", "a'b\"c", "tab\there"]:
    case("env_line", "K", value, call="app.env_line")

# ------------------------------------------------------------------ notify
for level, subject, site in [("ok", "内核已更新", "上海"), ("bogus", "x", ""), ("fail", "  a   b  ", None), ("warn", "s", "  ")]:
    case("nf.build_title", level, subject, site, call="nf.build_title")
case("nf.build_body", ["a", " ", "b  c", "d", "e", "f", "g"], call="nf.build_body")
case("nf.build_body", [], call="nf.build_body")
for v in ["", "  站点 ", "a\"b", "x" * 21, "上海家里"]:
    case("nf.validate_site_name", v, call="nf.validate_site_name")


def prepare_sequence():
    path = os.path.join(TMP, "notify_state.json")
    seq = [("fail", 1000.0), ("fail", 2000.0), ("fail", 1000.0 + 3 * 86400), ("fail", 1000.0 + 3 * 86400 + 10),
           ("ok", 1000.0 + 4 * 86400), ("ok", 1000.0 + 4 * 86400 + 5), ("warn", 1000.0 + 5 * 86400)]
    out = []
    for level, now in seq:
        r = notify_format.prepare(level, "订阅更新失败", ["line1", "line2", "line3", "line4", "line5"], site="站", key="sub", state_file=path, now=now)
        out.append(norm(r))
    return out


cases.append({"fn": "nf.prepare_sequence", "args": [], "out": prepare_sequence()})

# ------------------------------------------------------------------ cron / misc
for v in ["05:30", "5:3", "25:00", "", "ab:cd", "23:59"]:
    case("parse_daily_time", v, 4, 0, call="app.parse_daily_time")
for v in ["0 5 * * *", "*/5 * * * *", "0 */6 * * *", "7 */6 * * *", "0 5 * * 1", "rm -rf /", "0 5 * * * ; x", "", "15 3 * * *"]:
    case("is_safe_cron", v, call="app.is_safe_cron")
    case("cron_to_mode", v, "05:00", call="app.cron_to_mode")
for mode, t, adv in [("daily", "06:15", ""), ("every6h", "00:20", ""), ("advanced", "", "*/10 * * * *"), ("advanced", "", "bad"), ("other", "1:2", "")]:
    case("build_schedule", mode, t, adv, "0 5 * * *", call="app.build_schedule")
for v in ["admin", "ab", "a" * 33, "user.name-1_x", "中文", "bad space"]:
    case("is_valid_web_username", v, call="app.is_valid_web_username")
for v in ["123456789012", "short", "abcdefghij", "pässwörd123"]:
    case("password_is_strong", v, call="app.password_is_strong")
for v in ["", "a,b", ["http://x:1", "  ", "http://y"], "http://a\nhttp://b，http://c", None, 5]:
    case("parse_peers", v, call="app.parse_peers")
for v in ["", "http://192.168.1.1", "https://10.0.0.1:8443/", "ftp://x", "http://a b", "192.168.1.1", "http://user@host"]:
    case("validate_ikuai_url", v, call="app.validate_ikuai_url")
for v in [0, 1700000000, 1700000000 + 16 * 3600, 1699977600 - 1]:
    case("traffic_day", v, call="app.traffic_day")
for v in ["v1.2.3", "PANEL 0.1.64", "x", "1.2"]:
    case("panel_version_tuple", v, call="app.panel_version_tuple")
case("parse_panel_version", 'x\nPANEL_VERSION = "0.1.64"\n', call="app.parse_panel_version")
case("parse_panel_version", "PANEL_VERSION='1.0.0'  \r\nrest", call="app.parse_panel_version")
case("parse_panel_version", "no version", call="app.parse_panel_version")
for repo, branch in [("https://github.com/a/b", "main"), ("https://github.com/a/b.git", "feat/x y"), ("https://gitlab.com/a/b", "main")]:
    case("github_archive_url", repo, branch, call="app.github_archive_url")

# ------------------------------------------------------------------ rules
RULE_TEXTS = [
    "a.cn\nb.cn\n", "  Example.COM  \n# comment\n\nexample.com\n", "domain:foo.com\nfull:bar.com\nkeyword:x\n",
    "bad domain\n", "*.wild.com\n", "regexp:.*\\.cn$\n", "http://x.com/path\n", "a.cn b.cn\n", "中文.com\n", "",
]
for t in RULE_TEXTS:
    case("normalize_rule_domains", t, call="app.normalize_rule_domains")
    case("rule_content_problem", t, call="app.rule_content_problem")

# ------------------------------------------------------------------ local networks
for v in ["", "192.168.1.0/24", "10.10.20.5", "10.10.20", "192.168.1.7/16,  10.0.0.1；172.16.1.1", "bad", "1.2.3.4/33",
          "fd00::1/64", "192.168.1.0/24\n192.168.1.0/24", "0.0.0.0/0", "8.8.8.8"]:
    case("normalize_local_networks", v, call="app.normalize_local_networks")

# ------------------------------------------------------------------ sync blocks
template = TEMPLATE.read_text(encoding="utf-8")
SYNC_INPUTS = {
    "template": template,
    "minimal": "mixed-port: 7890\nrules:\n  - MATCH,DIRECT\n",
    "empty": "",
    "no-rules": "mixed-port: 7890\ndns:\n  enable: true\n",
    "providers-empty": "rule-providers: {}\nrules:\n- MATCH,DIRECT\n",
    "groups": "proxy-groups:\n  - name: 🚀 节点选择\n    type: select\n  - name: 🏠 家宽\n    type: select\nrules:\n    - MATCH,🚀 节点选择\n",
}
for name, text in SYNC_INPUTS.items():
    rendered = app.render_sync_blocks(text)
    cases.append({"fn": "render_sync_blocks", "args": [text], "out": rendered, "name": name})
    cases.append({"fn": "render_sync_blocks_twice", "args": [text], "out": app.render_sync_blocks(rendered), "name": name})
    case("sync_blocks_mode", rendered, call="app.sync_blocks_mode")
    case("proxy_policy_name", text, call="app.proxy_policy_name")
    case("home_policy_name", text, call="app.home_policy_name")
    case("proxy_group_names", text, call="app.proxy_group_names")
case("sync_blocks_mode", "rules:\n  - MATCH,DIRECT\n", call="app.sync_blocks_mode")

# ------------------------------------------------------------------ config restart decision
OLD = "mixed-port: 7890\nmode: rule\ndns:\n  enable: true\n  listen: 0.0.0.0:53\nrules:\n  - MATCH,DIRECT\n"
RESTART_CASES = [
    (OLD, OLD.replace("MATCH,DIRECT", "MATCH,PROXY")),
    (OLD, OLD.replace("7890", "7891")),
    (OLD, OLD.replace("0.0.0.0:53", "0.0.0.0:5353")),
    (OLD, OLD.replace("mode: rule", "mode: global")),
    (OLD, "not: [valid"),
    (OLD, "- list\n"),
    (OLD, OLD + "tun:\n  enable: true\n"),
    (OLD, OLD.replace("dns:\n", "dns:\n  ipv6: false\n")),
    (OLD, OLD),
]
for a, b in RESTART_CASES:
    case("config_needs_restart", a, b, call="app.config_needs_restart")

# ------------------------------------------------------------------ passwords
werk = __import__("werkzeug.security", fromlist=["generate_password_hash"])
hashes = {
    "scrypt": werk.generate_password_hash("correct horse", method="scrypt"),
    "pbkdf2": werk.generate_password_hash("correct horse", method="pbkdf2:sha256"),
    "stdlib": app._stdlib_password_hash("correct horse"),
}
for kind, h in hashes.items():
    for attempt in ["correct horse", "wrong", ""]:
        cases.append({"fn": "check_password_value", "args": [h, attempt], "out": app.check_password_value(h, attempt), "name": kind})
case("check_password_value", "plain-secret", "plain-secret", call="app.check_password_value")
case("check_password_value", "plain-secret", "plain", call="app.check_password_value")
case("password_is_hashed", hashes["scrypt"], call="app.password_is_hashed")
case("password_is_hashed", "plain", call="app.password_is_hashed")

# ------------------------------------------------------------------ session cookie (real Flask)
from flask import Flask  # noqa: E402
from flask.sessions import SecureCookieSessionInterface  # noqa: E402

flask_app = Flask("golden")
flask_app.secret_key = "golden-secret-key"
serializer = SecureCookieSessionInterface().get_signing_serializer(flask_app)
cookie = serializer.dumps({"logged_in": True, "_permanent": True})
cases.append({"fn": "flask_session", "args": ["golden-secret-key", cookie], "out": {"logged_in": True, "_permanent": True}})
big = {"logged_in": True, "_permanent": True, "pad": "x" * 400}
cases.append({"fn": "flask_session", "args": ["golden-secret-key", serializer.dumps(big)], "out": big})

# ------------------------------------------------------------------ overview
PROXIES = {"proxies": {
    "GLOBAL": {"type": "Selector", "now": "🚀 节点选择", "all": ["🚀 节点选择", "DIRECT"]},
    "🚀 节点选择": {"type": "Selector", "now": "♻️ 自动选择", "all": ["♻️ 自动选择", "HK 01"]},
    "♻️ 自动选择": {"type": "URLTest", "now": "HK 01", "all": ["HK 01", "JP 01"]},
    "HK 01": {"type": "Shadowsocks", "history": [{"delay": 0}, {"delay": 123}]},
    "JP 01": {"type": "Vmess", "history": []},
    "🏠 家宽": {"type": "Selector", "now": "DIRECT", "all": ["DIRECT"]},
    "DIRECT": {"type": "Direct"},
}}
case("proxy_group_summary", PROXIES["proxies"], call="app.proxy_group_summary")

# ------------------------------------------------------------------ neighbours / source ip
NEIGH = """192.168.1.1 dev eth0 lladdr aa:bb:cc:dd:ee:01 REACHABLE
192.168.1.20 dev eth0 lladdr AA:BB:CC:DD:EE:20 STALE
192.168.1.30 dev eth0  FAILED
fe80::1 dev eth0 lladdr aa:bb:cc:dd:ee:02 router REACHABLE
garbage
"""
case("parse_neighbours", NEIGH, call="app.parse_neighbours")
for v in ["192.168.1.2", "::ffff:192.168.1.2", " 10.0.0.1 ", "", None, "not-ip", "fe80::1%eth0"]:
    case("normalize_source_ip", v, call="app.normalize_source_ip")

# ------------------------------------------------------------------ auto_update
NOW = 1_750_000_000.0
DAY = 86400
RELEASES = [
    {"tag_name": "v1.19.10", "published_at": "2025-06-14T00:00:00Z", "draft": False, "prerelease": False},
    {"tag_name": "v1.19.9", "published_at": "2025-06-01T00:00:00Z"},
    {"tag_name": "v1.20.0-alpha", "published_at": "2025-06-15T00:00:00Z"},
    {"tag_name": "Prerelease-Alpha", "published_at": "2025-06-15T00:00:00Z", "prerelease": True},
    {"tag_name": "v1.19.8", "published_at": "bad"},
    {"tag_name": "v1.18.0", "published_at": "2025-01-01T00:00:00Z", "draft": True},
]
for days in [0, 3, 30, 3650]:
    case("au.pick_core_release", RELEASES, days, NOW, call="au.pick_core_release")
case("au.pick_core_release", [], 3, NOW, call="au.pick_core_release")
case("au.pick_core_release", "nope", 3, NOW, call="au.pick_core_release")
for v in ["0.0.0.0:53", "[::]:1053", "127.0.0.1:5353", "':53'", "bad", "", "[fd00::1]:53"]:
    case("au.parse_listen", v, call="au.parse_listen")
FALLBACK = """mixed-port: 7890 # comment
dns:
  enable: true
  listen: 0.0.0.0:1053
  nameserver:
    - enable: false
listeners:
  - name: in1
    port: 10001
  - {name: in2, type: mixed, port: '10002'}
rules:
  - MATCH,DIRECT
"""
case("au.fallback_health_targets", FALLBACK, call="au.fallback_health_targets")
case("au.fallback_health_targets", "dns:\n  enable: false\n", call="au.fallback_health_targets")
PROC = """  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:1ED2 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1
   1: 0100007F:2382 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1
   2: 0100007F:1F90 0100007F:D2F0 01 00000000:00000000 00:00000000 00000000     0        0 1 1
"""
case("au.parse_proc_net_tcp", PROC, call="au.parse_proc_net_tcp")
case("au.build_dns_query", "www.google.com", 0x1234, call="au.build_dns_query")
for data in [bytes.fromhex("1234818000010001"), bytes.fromhex("123481800001000100000000"), bytes.fromhex("123481830001000000000000"),
             bytes.fromhex("432181800001000100000000"), bytes.fromhex("123401000001000100000000")]:
    case("au.parse_dns_answer_count", data, 0x1234, call="au.parse_dns_answer_count")
for tag, m in [("v1.19.10", "x86_64"), ("v1.19.10", "AARCH64"), ("v1.19.10", "mips")]:
    case("au.core_asset", tag, m, call="au.core_asset")
REPORTS = [
    auto_update.make_result("core", "updated", "ok", "v1.19.10", "v1.19.10", "v1.19.9", "v1.19.10", detail_lines=["健康检查通过：服务、DNS"]),
    auto_update.make_result("core", "rolled_back", "bad", "v1.19.9", "v1.19.10", "v1.19.9", "v1.19.10", reason="新版本没通过健康检查：DNS 无法解析", detail_lines=["已换回"]),
    auto_update.make_result("core", "failed", "下载失败 " + "x" * 80, "v1.19.9", "v1.19.10", "v1.19.9", "v1.19.10"),
    auto_update.make_result("ui", "failed", "Dashboard 更新失败", reason="下载新版本失败", detail_lines=["之前没有安装 Dashboard，代理不受影响"]),
    auto_update.make_result("ui", "up_to_date", "nothing"),
    auto_update.make_result("panel", "failed", "x", "0.1.63", "0.1.64", "0.1.63", "0.1.64", reason="升级没有完成"),
]
for r in REPORTS:
    cases.append({"fn": "au.notice_for", "args": [r], "out": norm(auto_update.notice_for(r))})
for v in ["Dashboard", "mihomo 内核", "管理面板"]:
    case("au.subject_of", v, "已更新", call="au.subject_of")
for v in ["  a   b ", "x" * 70, "中" * 61]:
    case("au.short_text", v, 60, call="au.short_text")

# ------------------------------------------------------------------ stateful: devices + traffic
T0 = 1_750_000_000


def conn(cid, src, up, down, host="", chains=None, rule="", typ="HTTPS", dst="1.2.3.4", inbound=""):
    meta = {"sourceIP": src, "host": host, "destinationIP": dst, "type": typ, "network": "tcp"}
    if inbound:
        meta["inboundName"] = inbound
    return {"id": cid, "upload": up, "download": down, "metadata": meta, "chains": chains or ["DIRECT"], "rule": rule, "rulePayload": ""}


SAMPLES = [
    [conn("a", "192.168.1.10", 100, 1000, "example.com", ["HK 01", "🚀 节点选择"], "DOMAIN-SUFFIX"),
     conn("b", "192.168.1.11", 5, 50, "", ["DIRECT"], "GEOIP"),
     conn("c", "::ffff:192.168.1.10", 1, 2, "cdn.example.com", ["DIRECT"], "MATCH"),
     conn("p", "8.8.8.8", 10, 10, "x.com")],
    [conn("a", "192.168.1.10", 300, 5000, "example.com", ["HK 01", "🚀 节点选择"], "DOMAIN-SUFFIX"),
     conn("b", "192.168.1.11", 2, 20, "", ["DIRECT"], "GEOIP"),
     conn("d", "192.168.1.12", 7, 70, "new.example.org", ["JP 01"], "RULE-SET")],
    [conn("a", "192.168.1.10", 310, 5100, "example.com", ["HK 01", "🚀 节点选择"], "DOMAIN-SUFFIX")],
]
dev_out = []
for i, sample in enumerate(SAMPLES):
    dev_out.append(app.apply_connections_sample(sample, now=T0 + 5 * i, local_ips=set()))
snap = app.devices_snapshot(now=T0 + 10)
cases.append({"fn": "devices_sequence", "args": [SAMPLES, T0], "out": {"counts": dev_out, "snapshot": norm(snap),
                                                                       "summary": norm(app.devices_summary(now=T0 + 10))}})

TSAMPLES = [
    {"downloadTotal": 1000, "uploadTotal": 100, "connections": [conn("a", "192.168.1.10", 100, 1000, chains=["HK 01"], rule="MATCH")]},
    {"downloadTotal": 4000, "uploadTotal": 300, "connections": [conn("a", "192.168.1.10", 200, 3000, chains=["HK 01"], rule="MATCH"),
                                                                conn("l", "10.9.0.2", 500, 50, chains=["DIRECT"], rule="IN-NAME", inbound="peer-in")]},
    {"downloadTotal": 4500, "uploadTotal": 900, "connections": [conn("l", "10.9.0.2", 1000, 80, chains=["DIRECT"], rule="IN-NAME", inbound="peer-in")]},
    {"downloadTotal": 10, "uploadTotal": 5, "connections": []},
]
for i, sample in enumerate(TSAMPLES):
    app.record_traffic_sample(sample, now=T0 + 5 * i)
cases.append({"fn": "traffic_sequence", "args": [TSAMPLES, T0], "out": {"summary": norm(app.traffic_daily_summary(now=T0 + 20)),
                                                                        "series": norm(app.traffic_series())}})

# ------------------------------------------------------------------ stateful: iKuai online -> offline -> online
# Replays a scripted iKuai router through poll_ikuai + devices_snapshot. Covers the factory case where a
# device (10.10.30.108) drops offline: its clients-offline record carries iKuai's own cumulative counter
# (12.35 GB) while the online record only has the current session (6.8 KB). The offline list is only
# refreshed every IKUAI_SLOW_INTERVAL seconds, so whether the offline row shows up depends on that phase.
GB = 1024 ** 3


def ik_client(ip, mac, **fields):
    row = {"ip_addr": ip, "mac": mac, "comment": "", "hostname": "", "termname": "", "client_type": "Unknown",
           "client_vendor": "Unknown", "client_model": "", "device_type": "", "upload": 0, "download": 0,
           "uprate": "", "downrate": "", "total_up": 0, "total_down": 0, "today_total": 0, "connect_num": 0,
           "uptime": "2026-11-30 08:00:00", "timestamp": T0, "interface": "lan1", "ssid": "", "signal": 0}
    row.update(fields)
    return row


IK_PC = ik_client("10.10.30.20", "02:00:00:00:30:20", comment="办公电脑", upload=100, download=2000,
                  total_up=3 * GB, total_down=int(67.4 * GB), connect_num=5)
IK_DEV_ON = ik_client("10.10.30.108", "02:00:00:00:31:08", termname="扫码枪", upload=1, download=2,
                      total_up=1000, total_down=6963, connect_num=1)
IK_DEV_OFF = ik_client("10.10.30.108", "02:00:00:00:31:08", termname="扫码枪", total_up=int(0.4 * GB),
                       total_down=int(12.35 * GB), today_total=4096, logout_time=T0 + 15)
IK_OLD = ik_client("10.10.30.200", "02:00:00:00:32:00", termname="旧手机", total_down=12345, logout_time=T0 - 86400)
# (now, force_slow, online, offline, static, fail_paths)
IK_STEPS = [
    (T0, False, [IK_PC, IK_DEV_ON], [IK_OLD], [], []),                # first poll: fast + slow
    (T0 + 20, False, [IK_PC], [IK_DEV_OFF, IK_OLD], [], []),          # went offline, offline list not refreshed yet
    (T0 + 300, False, [IK_PC], [IK_DEV_OFF, IK_OLD], [], []),         # slow refresh: listed offline with iKuai's counter
    (T0 + 310, False, [IK_PC, IK_DEV_ON], [IK_DEV_OFF, IK_OLD], [], []),  # back online, offline list still stale
    (T0 + 600, False, [IK_PC, IK_DEV_ON], [IK_OLD], [], []),          # slow refresh again
    (T0 + 610, False, [IK_PC], [IK_DEV_OFF, IK_OLD], [], ["/clients-offline"]),  # offline fetch fails: keep old list
    (T0 + 900, True, [IK_PC], [IK_DEV_OFF, IK_OLD], [], []),          # forced slow refresh
]


def ikuai_sequence(steps):
    with app.DEVICE_LOCK:
        app.DEVICE_STATE.update({"devices": {}, "notes": {}, "prev": {}, "sampled_at": 0, "controller_error": "",
                                 "controller_error_at": 0, "local_ips": set(app.LOOPBACK_IPS), "macs": {},
                                 "neighbours": {}, "upstream_router": "", "dirty": False})
    with app.IKUAI_LOCK:
        app.IKUAI_TODAY.update({"date": "", "last": {}, "today": {}})
    app.reset_ikuai_state()
    app.write_env({"IKUAI_URL": "https://10.10.30.1", "IKUAI_TOKEN": "tok-golden"})
    current = {}

    def fake(base_url, token, path, params=None, timeout=5):
        if any(path.endswith(f) for f in current["fail"]):
            raise RuntimeError("HTTP 500")
        if path.endswith("/clients-online"):
            return {"code": 0, "results": {"data": current["online"], "total": len(current["online"])}}
        if path.endswith("/clients-offline"):
            return {"code": 0, "results": {"offline_data": current["offline"], "offline_total": len(current["offline"])}}
        if path.endswith("/dhcp/static"):
            return {"code": 0, "results": {"static_data": current["static"], "static_total": len(current["static"])}}
        raise AssertionError(path)

    original = app.ikuai_http_get
    app.ikuai_http_get = fake
    out = []
    try:
        for now, force_slow, online, offline, static, fail in steps:
            current.update({"online": online, "offline": offline, "static": static, "fail": fail})
            app.poll_ikuai(now=now, force_slow=force_slow)
            out.append(norm(app.devices_snapshot(now=now)))
    finally:
        app.ikuai_http_get = original
        app.reset_ikuai_state()
        app.write_env({"IKUAI_URL": "", "IKUAI_TOKEN": ""})
    return out


cases.append({"fn": "ikuai_sequence", "args": [norm(IK_STEPS)], "out": ikuai_sequence(IK_STEPS)})

OUT.write_text(json.dumps(cases, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
print(f"wrote {len(cases)} cases to {OUT}")
import shutil  # noqa: E402
shutil.rmtree(TMP, ignore_errors=True)
