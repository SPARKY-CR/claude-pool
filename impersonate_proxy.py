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
    pip install 'curl_cffi==0.13.0'  (pinned; see SECURITY.md on hashes)
    python3 impersonate_proxy.py [--port 8790] [--impersonate chrome154]

Then run the gateway with the sidecar enabled:
    ./claude serve --impersonate http://127.0.0.1:8790
    ./claude setup --account test --impersonate http://127.0.0.1:8790

Optional upstream proxy: IMPERSONATE_PROXY=socks5h://host:port
Optional upstream timeout: IMPERSONATE_TIMEOUT_SECONDS (default 600).
Optional upstream idle timeout: IMPERSONATE_IDLE_TIMEOUT_SECONDS
(default 120; 0 disables). A stream that sends nothing for that
long is aborted instead of holding its per-account lock forever.
Optional private log file: --log-file PATH (created chmod 600).
"""

import argparse
import base64
import hmac
import json
import os
import hashlib
import re
import secrets
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

ALLOWED_HOST = "claude.ai"
TOKEN_PATH = os.path.expanduser("~/.claude_impersonate_token")
DROP_HEADERS = {"host", "content-length", "connection", "accept-encoding",
                # Gateway correlation id: logged here, never forwarded.
                "x-claude-gateway-request-id", "x-impersonate-token"}

# Pinned, not the "chrome" alias: the alias silently moves to a
# newer fingerprint on library upgrade (0.17.1: chrome -> chrome154)
# while the gateway kept claiming Chrome/131 in User-Agent and
# Sec-CH-UA, a version/platform mismatch Cloudflare can score.
# Keep this in step with transport.DefaultUA in the Go tool.
DEFAULT_IMPERSONATE = "chrome154"
FALLBACK_IMPERSONATE = ("chrome131", "chrome")

# curl_cffi default_headers are navigation headers. A real browser
# fetch() to an API does not send these; sending them is a tell.
# Setting them to None removes the preset defaults while keeping
# the preset Accept-Encoding (gzip, deflate, br, zstd).
NAV_ONLY_HEADERS = ("Cache-Control", "Upgrade-Insecure-Requests",
                    "Sec-Fetch-User")

# Cloudflare bot-management cookies a real browser keeps and
# rotates across requests. Dropping them made every request look
# like a first visit. Stored per account (keyed by cookie hash,
# never logged) and replayed on the next request.
CF_COOKIES = ("__cf_bm", "_cfuvid")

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
    if os.path.islink(path):
        raise OSError("refusing symlinked log file: %s" % path)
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
    if os.path.islink(path):
        raise OSError("refusing symlinked token file: %s" % path)
    try:
        # Tighten a loosened token file before trusting it (L3).
        if os.path.exists(path):
            os.chmod(path, 0o600)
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


PROXY_SCHEMES = {"socks5h", "socks5", "http", "https"}


def valid_proxy(raw):
    """IMPERSONATE_PROXY allowlist: known scheme, host and port,
    no path/query/fragment. Cookie headers egress through this
    proxy, so a typo'd or injected value must fail closed instead
    of silently routing credentials somewhere unexpected."""
    if not raw:
        return True
    try:
        u = urlparse(raw)
        port = u.port
    except ValueError:
        return False
    return (u.scheme in PROXY_SCHEMES and bool(u.hostname)
            and port is not None and 1 <= port <= 65535
            and u.path in ("", "/") and not u.query and not u.fragment)


def mask_proxy(raw):
    try:
        u = urlparse(raw)
        return "%s://%s:%s" % (u.scheme, u.hostname, u.port)
    except ValueError:
        return "<invalid proxy>"


def target_allowed(url):
    try:
        u = urlparse(url)
    except ValueError:
        return False
    try:
        port = u.port
    except ValueError:
        return False
    return (u.scheme == "https" and u.hostname == ALLOWED_HOST
            and port in (None, 443) and not u.username and not u.password)


def make_session(impersonate):
    from curl_cffi import requests as curl_requests

    try:
        return curl_requests.Session(impersonate=impersonate)
    except Exception:
        # Older curl_cffi without this target: fall back rather
        # than fail, newest known first.
        for target in FALLBACK_IMPERSONATE:
            if target == impersonate:
                continue
            try:
                return curl_requests.Session(impersonate=target)
            except Exception:
                continue
        raise


def curl_cffi_version():
    try:
        import curl_cffi
        return getattr(curl_cffi, "__version__", "unknown")
    except Exception:
        return "missing"


class SessionPool:
    """One reused session per account.

    A real browser reuses its connection and keeps Cloudflare's
    rotating cookies. A fresh session per request meant a new TLS
    handshake and no __cf_bm on every call. Sessions are keyed by
    a hash of the Cookie header (the value itself is never stored
    as a key or logged), capped, and locked per account because a
    curl session is not thread-safe.
    """

    def __init__(self, factory, cap=8):
        self._factory = factory
        self._cap = cap
        self._entries = {}
        self._lock = threading.Lock()

    def acquire(self, headers):
        cookie = ""
        for k, v in headers.items():
            if k.lower() == "cookie":
                cookie = v
                break
        key = hashlib.sha256(cookie.encode()).hexdigest()[:16]
        with self._lock:
            entry = self._entries.get(key)
            if entry is None:
                if len(self._entries) >= self._cap:
                    oldest = min(self._entries,
                                 key=lambda k: self._entries[k]["used"])
                    del self._entries[oldest]
                entry = {"session": self._factory(),
                         "lock": threading.Lock(), "cf": {},
                         "used": time.time()}
                self._entries[key] = entry
            entry["used"] = time.time()
            return entry


def apply_cf_cookies(headers, cf):
    """Append stored Cloudflare cookies the caller did not send."""
    if not cf:
        return headers
    out = dict(headers)
    key = next((k for k in out if k.lower() == "cookie"), "Cookie")
    existing = out.get(key, "")
    names = {part.split("=", 1)[0].strip()
             for part in existing.split(";") if "=" in part}
    extra = ["%s=%s" % (n, cf[n]) for n in CF_COOKIES
             if n in cf and n not in names]
    if extra:
        out[key] = (existing + "; " if existing else "") + "; ".join(extra)
    return out


def capture_cf_cookies(resp_headers, cf):
    """Store rotated __cf_bm/_cfuvid from Set-Cookie, if present."""
    raw = ""
    for k, v in resp_headers.items():
        if k.lower() == "set-cookie":
            raw = v
            break
    for name in CF_COOKIES:
        m = re.search(r"(?:^|[,;]\s*)" + re.escape(name) + r"=([^;,\s]+)",
                      raw)
        if m:
            cf[name] = m.group(1)
    return cf


def _env_seconds(name, default):
    try:
        return int(os.environ.get(name, str(default)))
    except ValueError:
        return default


def idle_curl_options():
    """libcurl low-speed abort: < 1 byte/s for the idle window.

    The total timeout alone lets a stalled stream hold its
    per-account session lock until it fires (600s by default);
    the Go side aborts its read sooner, but this thread stays
    blocked in iter_content. LOW_SPEED_LIMIT/TIME make curl
    itself give up on silence while a flowing stream of any
    length is untouched. Returns {} when disabled.
    """
    idle = _env_seconds("IMPERSONATE_IDLE_TIMEOUT_SECONDS", 120)
    if idle <= 0:
        return {}
    try:
        from curl_cffi.const import CurlOpt
        limit_opt, time_opt = CurlOpt.LOW_SPEED_LIMIT, CurlOpt.LOW_SPEED_TIME
    except Exception:
        # libcurl option numbers (stable C API): the same values
        # CurlOpt carries, for environments without curl_cffi.
        limit_opt, time_opt = 19, 20
    return {limit_opt: 1, time_opt: idle}


def forward(session, method, url, headers, body):
    """Run one upstream request; returns the streaming response."""
    clean = {k: v for k, v in headers.items() if k.lower() not in DROP_HEADERS}
    present = {k.lower() for k in clean}
    for name in NAV_ONLY_HEADERS:
        if name.lower() not in present:
            clean[name] = None  # drop curl_cffi navigation default
    timeout = _env_seconds("IMPERSONATE_TIMEOUT_SECONDS", 600)
    kwargs = {"headers": clean, "stream": True, "timeout": max(1, timeout),
              "allow_redirects": False}
    # curl_cffi Session.request() has no curl_options kwarg (that
    # is only on the module-level helpers); passing it raised
    # TypeError on every request. Set the low-speed options on
    # this thread's Curl handle instead. Sessions are locked per
    # account, so this cannot race another request. A disabled
    # idle window clears any value a previous request set.
    idle_options = idle_curl_options()
    curl = getattr(session, "curl", None)
    if curl is not None:
        try:
            if idle_options:
                for opt, value in idle_options.items():
                    curl.setopt(opt, value)
            else:
                curl.setopt(20, 0)  # LOW_SPEED_TIME off
        except Exception:
            pass  # idle abort is best-effort; never break the request
    proxy = os.environ.get("IMPERSONATE_PROXY", "")
    if proxy:
        if not valid_proxy(proxy):
            raise ValueError("invalid IMPERSONATE_PROXY")
        kwargs["proxies"] = {"http": proxy, "https": proxy}
    if body:
        kwargs["data"] = body
    return session.request(method, url, **kwargs)


def make_handler(token, session_factory):
    # session_factory: callable returning a fresh session per request
    # (no shared cookie jar across accounts), or a session for tests.
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"
        timeout = 180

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

        def _host_ok(self):
            # DNS-rebinding defence: binds loopback, so only a
            # loopback Host header is legitimate.
            host = (self.headers.get("Host") or "").strip().lower()
            if host.startswith("["):
                host = host[1:].split("]", 1)[0]
            else:
                host = host.split(":", 1)[0]
            return host in ("127.0.0.1", "localhost", "::1", "") or \
                host.endswith(".localhost")

        def do_GET(self):
            if not self._host_ok():
                self._fail(403, "host not allowed")
                return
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
            if not self._host_ok():
                self._fail(403, "host not allowed")
                return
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
                if not all(isinstance(k, str) and isinstance(v, str)
                           for k, v in headers.items()):
                    raise TypeError("headers must be strings")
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
            entry = None
            lock = None
            try:
                if hasattr(session_factory, "acquire"):
                    entry = session_factory.acquire(headers)
                    session = entry["session"]
                    lock = entry["lock"]
                    lock.acquire()
                    headers = apply_cf_cookies(headers, entry["cf"])
                elif callable(session_factory):
                    session = session_factory()
                else:
                    session = session_factory
                resp = forward(session, method, url, headers, body)
                if entry is not None:
                    capture_cf_cookies(resp.headers, entry["cf"])
                    # The jar would re-send cookies merged with a
                    # comma into the explicit Cookie header; we
                    # replay Cloudflare cookies ourselves instead.
                    try:
                        session.cookies.clear()
                    except Exception:
                        pass
            except Exception as exc:  # upstream network failure
                if lock is not None:
                    lock.release()
                    lock = None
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
                if lock is not None:
                    lock.release()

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
    parser.add_argument("--impersonate", default=DEFAULT_IMPERSONATE,
                        help="curl_cffi impersonate target (pinned chrome154; "
                             "must match the gateway User-Agent version)")
    parser.add_argument("--log-file", default="",
                        help="append logs to this file (created chmod 600) "
                             "instead of stdout/stderr")
    args = parser.parse_args(argv)
    proxy = os.environ.get("IMPERSONATE_PROXY", "")
    if proxy and not valid_proxy(proxy):
        log_line("invalid IMPERSONATE_PROXY %s; use "
                 "socks5h://host:port (credentials are masked here)"
                 % mask_proxy(proxy), err=True)
        return 2
    if args.log_file:
        global _LOG_FH, _LOG_PATH
        _LOG_PATH = os.path.expanduser(args.log_file)
        _LOG_FH = open_log_file(_LOG_PATH)
    try:
        make_session(args.impersonate)  # fail early if curl_cffi missing
    except ImportError:
        log_line("curl_cffi is not installed. Run: pip install 'curl_cffi==0.13.0'",
                 err=True)
        return 1
    token = load_or_create_token()
    pool = SessionPool(lambda: make_session(args.impersonate))
    server = SidecarServer(("127.0.0.1", args.port),
                           make_handler(token, pool))
    log_line("Impersonate sidecar on http://127.0.0.1:%d "
             "(impersonate=%s curl_cffi=%s)"
             % (args.port, args.impersonate, curl_cffi_version()))
    log_line("Local token file: %s" % TOKEN_PATH)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
