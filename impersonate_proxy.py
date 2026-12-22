#!/usr/bin/env python3
"""Browser-fingerprint sidecar for the Claude pool gateway.

Plain Go requests to claude.ai get Cloudflare-blocked from datacenter
IPs. This tiny local proxy replays the gateway's requests with
curl_cffi browser impersonation (real Chrome TLS/HTTP fingerprint),
which reaches the API from the same server.

Security:
- Binds 127.0.0.1 only. Never expose it on a network interface:
  cookie headers pass through it.
- Requires a local token (X-Impersonate-Token) shared with the Go
  tool via ~/.claude_impersonate_token (chmod 600) or the
  CLAUDE_IMPERSONATE_TOKEN environment variable.
- Only forwards to https://claude.ai. Anything else is refused.
- Never logs headers, cookies or bodies. Request logs carry only
  method, masked path and status: organization/conversation ids and
  any other non-literal path segment are replaced with "*".
- Log files it creates itself (--log-file) are opened chmod 600;
  if you redirect stdout to a file instead, chmod 600 that file,
  it is operational metadata about your accounts.

Usage:
    pip install curl_cffi
    python3 impersonate_proxy.py [--port 8790] [--impersonate chrome]

Then run the gateway with the sidecar enabled:
    ./claude serve --impersonate http://127.0.0.1:8790
    ./claude setup --account test --impersonate http://127.0.0.1:8790

Optional upstream proxy: IMPERSONATE_PROXY=socks5h://host:port
Optional upstream timeout: IMPERSONATE_TIMEOUT_SECONDS (default 600).
Optional private log file: --log-file PATH (created chmod 600).
"""

import argparse
import base64
import hmac
import json
import os
import secrets
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

ALLOWED_HOST = "claude.ai"
TOKEN_PATH = os.path.expanduser("~/.claude_impersonate_token")
DROP_HEADERS = {"host", "content-length", "connection", "accept-encoding",
                # Gateway correlation id: logged here, never forwarded.
                "x-claude-gateway-request-id", "x-impersonate-token"}

# Literal path segments that may appear in logs. Everything else
# (organization ids, conversation ids, any future identifier) is
# masked, so logs never carry account-identifying values.
KNOWN_SEGMENTS = {
    "api", "organizations", "chat_conversations",
    "chat_conversations_v2", "completion", "usage", "bootstrap",
    "account", "settings", "models", "health", "forward",
}

_LOG_FH = None
_LOG_PATH = None


def _log_max_bytes():
    try:
        return max(1024, int(os.environ.get(
            "IMPERSONATE_LOG_MAX_BYTES", str(5 << 20))))
    except ValueError:
        return 5 << 20


def mask_path(path):
    """Replace every non-literal path segment with '*'."""
    parts = []
    for seg in str(path).split("/"):
        if seg == "" or seg in KNOWN_SEGMENTS:
            parts.append(seg)
        else:
            parts.append("*")
    return "/".join(parts) or "/"


def open_log_file(path):
    """Open (append) a log file with 0600 permissions."""
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
    os.chmod(path, 0o600)
    return os.fdopen(fd, "a", encoding="utf-8")


def log_line(message, err=False):
    """Write one timestamped log line; message must be secret-free.

    A --log-file is size-capped (IMPERSONATE_LOG_MAX_BYTES, default
    5 MiB) with one .1 copy kept, both chmod 600. When stdout is
    redirected instead, the watchdog rotates that file.
    """
    line = "%s %s" % (time.strftime("%Y-%m-%dT%H:%M:%S%z"), message)
    global _LOG_FH
    if _LOG_FH is not None:
        try:
            if _LOG_FH.tell() > _log_max_bytes():
                _LOG_FH.close()
                os.rename(_LOG_PATH, _LOG_PATH + ".1")
                os.chmod(_LOG_PATH + ".1", 0o600)
                _LOG_FH = open_log_file(_LOG_PATH)
        except OSError:
            pass
        _LOG_FH.write(line + "\n")
        _LOG_FH.flush()
    else:
        print(line, file=sys.stderr if err else sys.stdout, flush=True)


def load_or_create_token(path=TOKEN_PATH):
    env = os.environ.get("CLAUDE_IMPERSONATE_TOKEN", "")
    if env:
        return env
    try:
        with open(path, "r", encoding="utf-8") as fh:
            token = fh.read().strip()
        if token:
            return token
    except OSError:
        pass
    token = secrets.token_hex(24)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        fh.write(token + "\n")
    os.chmod(path, 0o600)
    return token


def target_allowed(url):
    try:
        u = urlparse(url)
    except ValueError:
        return False
    return (u.scheme == "https" and u.hostname == ALLOWED_HOST
            and u.port in (None, 443) and not u.username and not u.password)


def make_session(impersonate):
    from curl_cffi import requests as curl_requests

    return curl_requests.Session(impersonate=impersonate)


def forward(session, method, url, headers, body):
    """Run one upstream request; returns the streaming response."""
    clean = {k: v for k, v in headers.items() if k.lower() not in DROP_HEADERS}
    try:
        timeout = int(os.environ.get("IMPERSONATE_TIMEOUT_SECONDS", "600"))
    except ValueError:
        timeout = 600
    kwargs = {"headers": clean, "stream": True, "timeout": max(1, timeout),
              "allow_redirects": False}
    proxy = os.environ.get("IMPERSONATE_PROXY", "")
    if proxy:
        kwargs["proxies"] = {"http": proxy, "https": proxy}
    if body:
        kwargs["data"] = body
    return session.request(method, url, **kwargs)


def make_handler(token, session_factory):
    # session_factory: callable returning a fresh session per request
    # (no shared cookie jar across accounts), or a session for tests.
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt, *args):  # keep logs free of details
            pass

        def _fail(self, status, message):
            body = json.dumps({"error": message}).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("X-Impersonate-Error", "1")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def do_GET(self):
            if self.path == "/health":
                body = b'{"ok":true}'
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            self._fail(404, "not found")

        def do_POST(self):
            if self.path != "/forward":
                self._fail(404, "not found")
                return
            given = self.headers.get("X-Impersonate-Token", "")
            if not token or not hmac.compare_digest(given, token):
                self._fail(401, "bad local token")
                return
            try:
                length = int(self.headers.get("Content-Length", "0"))
                if length < 0 or length > 32 * 1024 * 1024:
                    self._fail(413, "envelope too large")
                    return
                envelope = json.loads(self.rfile.read(length) or b"{}")
                method = str(envelope["method"]).upper()
                url = str(envelope["url"])
                headers = dict(envelope.get("headers") or {})
                body = base64.b64decode(envelope.get("body_b64") or "")
            except (ValueError, KeyError, TypeError):
                self._fail(400, "bad envelope")
                return
            if method not in ("GET", "POST", "PUT", "DELETE", "PATCH"):
                self._fail(400, "bad method")
                return
            if not target_allowed(url):
                self._fail(403, "target not allowed")
                return
            request_id = "-"
            for key, value in headers.items():
                if key.lower() == "x-claude-gateway-request-id":
                    # Hex id from the gateway; keep only safe chars.
                    cleaned = "".join(
                        c for c in str(value) if c.isalnum() or c in "-_")
                    request_id = cleaned[:32] or "-"
            started = time.time()
            try:
                session = session_factory() if callable(session_factory) else session_factory
                resp = forward(session, method, url, headers, body)
            except Exception as exc:  # upstream network failure
                # Exception type only: messages can embed URLs/ids.
                log_line("event=upstream_error request_id=%s method=%s "
                         "path=%s error=%s duration_ms=%d"
                         % (request_id, method,
                            mask_path(urlparse(url).path),
                            type(exc).__name__,
                            int((time.time() - started) * 1000)),
                         err=True)
                self._fail(502, "upstream request failed")
                return
            log_line("event=forward request_id=%s method=%s path=%s "
                     "status=%d duration_ms=%d"
                     % (request_id, method, mask_path(urlparse(url).path),
                        resp.status_code,
                        int((time.time() - started) * 1000)))
            self.send_response(resp.status_code)
            for key, value in resp.headers.items():
                lk = key.lower()
                if lk == "content-type" or lk == "retry-after" \
                        or "ratelimit" in lk or "rate-limit" in lk:
                    self.send_header(key, value)
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            try:
                for chunk in resp.iter_content(chunk_size=8192):
                    if not chunk:
                        continue
                    self.wfile.write(b"%x\r\n" % len(chunk))
                    self.wfile.write(chunk)
                    self.wfile.write(b"\r\n")
                    self.wfile.flush()
                self.wfile.write(b"0\r\n\r\n")
                self.wfile.flush()
            except (BrokenPipeError, ConnectionResetError):
                pass
            finally:
                resp.close()

    return Handler


class SidecarServer(ThreadingHTTPServer):
    daemon_threads = True

    def handle_error(self, request, client_address):
        # Client disconnects (health probes, gateway timeouts) are
        # routine: one masked line, no traceback with addresses.
        exc = sys.exc_info()[1]
        log_line("event=client_disconnect error=%s"
                 % type(exc).__name__, err=True)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--port", type=int, default=8790)
    parser.add_argument("--impersonate", default="chrome",
                        help="curl_cffi impersonate target (chrome, safari, edge)")
    parser.add_argument("--log-file", default="",
                        help="append logs to this file (created chmod 600) "
                             "instead of stdout/stderr")
    args = parser.parse_args(argv)
    if args.log_file:
        global _LOG_FH, _LOG_PATH
        _LOG_PATH = os.path.expanduser(args.log_file)
        _LOG_FH = open_log_file(_LOG_PATH)
    try:
        make_session(args.impersonate)  # fail early if curl_cffi missing
    except ImportError:
        log_line("curl_cffi is not installed. Run: pip install curl_cffi",
                 err=True)
        return 1
    token = load_or_create_token()
    server = SidecarServer(("127.0.0.1", args.port),
                           make_handler(token, lambda: make_session(args.impersonate)))
    log_line("Impersonate sidecar on http://127.0.0.1:%d (impersonate=%s)"
             % (args.port, args.impersonate))
    log_line("Local token file: %s" % TOKEN_PATH)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
