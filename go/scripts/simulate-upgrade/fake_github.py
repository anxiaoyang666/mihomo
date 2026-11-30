"""模拟用的 GitHub：api.github.com/repos/acme/mihomo/releases/latest 和 github.com 的发布下载。

发布目录 RELEASES/<tag>/ 里放资产文件；RELEASES/latest 写当前「最新发布」的 tag。
API 文档里的 size / digest 按文件现算，browser_download_url 是真实的 https://github.com/... 形式。
用法：python3 fake_github.py RELEASES PORT
"""
import hashlib
import json
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ROOT = sys.argv[1]
REPO = "acme/mihomo"


def latest_tag():
    try:
        with open(os.path.join(ROOT, "latest"), encoding="utf-8") as handle:
            return handle.read().strip()
    except OSError:
        return ""


def document(tag):
    assets = []
    folder = os.path.join(ROOT, tag)
    for name in sorted(os.listdir(folder)):
        with open(os.path.join(folder, name), "rb") as handle:
            data = handle.read()
        assets.append({"name": name, "size": len(data), "digest": "sha256:" + hashlib.sha256(data).hexdigest(),
                       "browser_download_url": f"https://github.com/{REPO}/releases/download/{tag}/{name}"})
    return {"tag_name": tag, "draft": False, "prerelease": False, "published_at": "2026-11-01T00:00:00Z", "assets": assets}


class Handler(BaseHTTPRequestHandler):
    def send(self, status, body, kind="application/octet-stream"):
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        with open(os.path.join(ROOT, "requests.log"), "a", encoding="utf-8") as log:
            log.write(self.path + "\n")
        if self.path == f"/api/repos/{REPO}/releases/latest":
            tag = latest_tag()
            if not tag:
                return self.send(404, b'{"message": "Not Found"}', "application/json")
            return self.send(200, json.dumps(document(tag)).encode(), "application/json")
        prefix = f"/gh/{REPO}/releases/download/"
        if self.path.startswith(prefix):
            tag, _, name = self.path[len(prefix):].partition("/")
            path = os.path.join(ROOT, tag, name)
            if "/" not in name and ".." not in tag and os.path.isfile(path):
                with open(path, "rb") as handle:
                    return self.send(200, handle.read())
        return self.send(404, b"not found", "text/plain")

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("127.0.0.1", int(sys.argv[2])), Handler).serve_forever()
