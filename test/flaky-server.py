"""A local HTTPS server that fails as a bad network does, for the tests with the real curl.

Usage: flaky-server.py CERT KEY DIR
Writes its port to DIR/port and "<METHOD> <path>" for every request to DIR/requests. DIR/plan has the steps for the
next requests, one per line and taken from the top: ok, drop (no answer), cut (half an answer), hang (an answer that
stops), lost (does what is asked, but doesn't answer) or an HTTP status. Without a step the answer is ok.
"""
import http.server
import json
import os
import ssl
import sys
import threading
import time

cert, key, folder = sys.argv[1:4]
lock = threading.Lock()
tunnels = []


def next_step():
    path = os.path.join(folder, "plan")
    with lock:
        try:
            with open(path) as f:
                steps = f.read().split()
        except FileNotFoundError:
            return "ok"
        with open(path, "w") as f:
            f.write("\n".join(steps[1:]))
    return steps[0] if steps else "ok"


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def answer(self, status, body, send=None):
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body[:send])
        self.wfile.flush()

    def handle_any(self):
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        path = self.path.replace("/api/v1", "", 1).split("?")[0]
        with lock, open(os.path.join(folder, "requests"), "a") as f:
            f.write(f"{self.command} {path}\n")
        step = next_step()
        self.close_connection = True
        if step == "drop":
            return
        if step.isdigit():
            self.answer(int(step), b'{"errors":[{"title":"planned %s"}]}' % step.encode())
            return

        tunnel = {"lport": "20002", "rhost": "127.0.0.1", "rport": "22", "acl": "203.0.113.9"}
        status = 200
        if path == "/":  # checkip.amazonaws.com
            body = b"203.0.113.9\n"
        elif self.command == "PUT":
            tunnels.append(tunnel)
            body = json.dumps({"data": tunnel}).encode()
        elif path == "/clients":
            body = json.dumps({"data": [{"id": "c1", "name": "dev1"}]}).encode()
        elif path == "/clients/c1":
            body = json.dumps({"data": {"id": "c1", "connection_state": "connected", "tunnels": tunnels}}).encode()
        elif path == "/clients/c1/ssh-username":
            body = b'{"data":{"username":"admin"}}'
        elif path == "/cli-login":
            page = f"https://{self.headers['Host']}/cli-login"
            body = json.dumps({"data": {"device_code": "dc", "user_code": "AB", "verification_uri": page, "interval": 1}}).encode()
        elif path == "/cli-login/token":
            body = b'{"data":{"token":"tok","username":"jo","organization":"o1","expires_at":"2099-01-01T00:00:00Z"}}'
        else:
            status, body = 404, b'{"errors":[{"title":"not found"}]}'
        if step == "lost":
            return
        if step in ("cut", "hang"):
            self.answer(status, body, len(body) // 2)
            if step == "hang":
                time.sleep(60)
            return
        self.answer(status, body)

    do_GET = do_PUT = do_POST = do_DELETE = handle_any


context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(cert, key)
server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
server.daemon_threads = True
server.socket = context.wrap_socket(server.socket, server_side=True)
with open(os.path.join(folder, "port.new"), "w") as f:
    f.write(str(server.server_port))
os.rename(os.path.join(folder, "port.new"), os.path.join(folder, "port"))
server.serve_forever()
