"""模拟用：从沙箱里的 $MIHOMO_DIR/manager/app.py 启动 Python 版面板（serve）或跑 auto_update.py。

和真机唯一的区别：/etc/mihomo、/var/log、/usr/bin、/etc/systemd 这些写死的路径替换成沙箱路径，
以及 urllib 请求 api.github.com / github.com 时改到本地的假 GitHub（$MIHOMO_SIM_GITHUB）。
"""
import os
import sys
import types
from urllib import request as urlrequest

MIHOMO_DIR = os.environ["MIHOMO_DIR"]
SYSROOT = os.environ["MIHOMO_SYSROOT"]
LOG_DIR = os.environ["MIHOMO_LOG_DIR"]
GITHUB = os.environ["MIHOMO_SIM_GITHUB"].rstrip("/")
MANAGER = os.path.join(MIHOMO_DIR, "manager")


def patch_paths(source):
    source = source.replace('"/etc/mihomo', f'"{MIHOMO_DIR}')
    source = source.replace('"/var/log/', f'"{LOG_DIR}/')
    source = source.replace('USR_BIN_DIR = "/usr/bin"', f'USR_BIN_DIR = "{SYSROOT}/usr/bin"')
    source = source.replace('SYSTEMD_DIR = "/etc/systemd/system"', f'SYSTEMD_DIR = "{SYSROOT}/etc/systemd/system"')
    source = source.replace('LOGROTATE_FILE = "/etc/logrotate.d/mihomo"', f'LOGROTATE_FILE = "{SYSROOT}/etc/logrotate.d/mihomo"')
    return source


_urlopen = urlrequest.urlopen


def urlopen(req, *args, **kwargs):
    url = req.full_url if isinstance(req, urlrequest.Request) else str(req)
    for prefix, local in (("https://api.github.com/", GITHUB + "/api/"), ("https://github.com/", GITHUB + "/gh/")):
        if url.startswith(prefix):
            url = local + url[len(prefix):]
            if isinstance(req, urlrequest.Request):
                req.full_url = url
            else:
                req = url
    return _urlopen(req, *args, **kwargs)


urlrequest.urlopen = urlopen
sys.path.insert(0, MANAGER)


def load(path, name):
    with open(path, encoding="utf-8") as handle:
        code = compile(patch_paths(handle.read()), path, "exec")
    module = types.ModuleType(name)
    module.__file__ = path
    sys.modules[name] = module
    if name == "__main__":
        sys.modules["app"] = module
    exec(code, module.__dict__)
    return module


if __name__ == "__main__":
    mode = sys.argv[1] if len(sys.argv) > 1 else "serve"
    if mode == "serve":
        load(os.path.join(MANAGER, "app.py"), "__main__")
    elif mode == "auto-update":
        load(os.path.join(MANAGER, "app.py"), "app")
        auto_update = load(os.path.join(MANAGER, "auto_update.py"), "auto_update")
        sys.exit(auto_update.main(sys.argv[2:]))
