#!/usr/bin/env python3
"""Unit tests for impersonate_proxy.py with a fake curl_cffi session.

Run: python3 -m unittest test_impersonate_proxy -v
No network, no real cookie: the upstream session is a stub.
"""

import base64
import contextlib
import io
import json
import os
import sys
import threading
import unittest
import unittest.mock
import urllib.error
import urllib.request
from http.server import ThreadingHTTPServer

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import impersonate_proxy as sidecar


class FakeResponse:
    status_code = 200
    headers = {"Content-Type": "text/event-stream",
               "Retry-After": "0",
               "X-RateLimit-Remaining": "3",
               "Anthropic-Ratelimit-Requests-Reset": "2030-01-01T00:00:00Z",
               "Set-Cookie": "must-not-pass"}

    def iter_content(self, chunk_size=8192):
        yield b'data: {"type":"x"}\n\n'
        yield b'data: {"type":"y"}\n\n'

    def close(self):
        pass


class FakeCurl:
    def __init__(self):
        self.opts = {}

    def setopt(self, opt, value):
        self.opts[int(opt)] = value


class FakeSession:
    def __init__(self):
        self.calls = []
        self.curl = FakeCurl()

    # Explicit signature mirroring curl_cffi Session.request:
    # no **kwargs, so an unsupported kwarg (curl_options) fails
    # here exactly as it did in production instead of being
    # silently swallowed by the fake.
    def request(self, method, url, headers=None, stream=None,
                timeout=None, allow_redirects=None, proxies=None,
                data=None):
        kwargs = {"headers": headers, "stream": stream,
                  "timeout": timeout,
                  "allow_redirects": allow_redirects,
                  "proxies": proxies, "data": data}
        self.calls.append((method, url, kwargs))
        return FakeResponse()


class SidecarTest(unittest.TestCase):
    def setUp(self):
        self.session = FakeSession()
        self.server = ThreadingHTTPServer(
            ("127.0.0.1", 0), sidecar.make_handler("test-token", self.session))
        self.port = self.server.server_address[1]
        self.thread = threading.Thread(target=self.server.serve_forever,
                                       daemon=True)
        self.thread.start()

    def tearDown(self):
        self.server.shutdown()
        self.server.server_close()

    def post(self, envelope, token="test-token"):
        req = urllib.request.Request(
            "http://127.0.0.1:%d/forward" % self.port,
            data=json.dumps(envelope).encode(),
            headers={"Content-Type": "application/json",
                     "X-Impersonate-Token": token},
            method="POST")
        return urllib.request.urlopen(req, timeout=5)

    def test_health(self):
        with urllib.request.urlopen(
                "http://127.0.0.1:%d/health" % self.port, timeout=5) as r:
            self.assertEqual(json.load(r), {"ok": True})

    def test_bad_token_rejected(self):
        env = {"method": "GET", "url": "https://claude.ai/api/organizations",
               "headers": {}}
        with self.assertRaises(urllib.error.HTTPError) as cm:
            self.post(env, token="wrong")
        self.assertEqual(cm.exception.code, 401)
        self.assertEqual(cm.exception.headers.get("X-Impersonate-Error"), "1")
        self.assertEqual(self.session.calls, [])

    def test_target_allowlist(self):
        self.assertTrue(sidecar.target_allowed("https://claude.ai/api/x"))
        self.assertFalse(sidecar.target_allowed("https://example.com/api/x"))
        self.assertFalse(sidecar.target_allowed("http://claude.ai/api/x"))
        self.assertFalse(sidecar.target_allowed("https://claude.ai.evil.com/"))
        env = {"method": "GET", "url": "https://example.com/", "headers": {}}
        with self.assertRaises(urllib.error.HTTPError) as cm:
            self.post(env)
        self.assertEqual(cm.exception.code, 403)
        self.assertEqual(self.session.calls, [])

    def test_forward_streams_and_passes_cookie(self):
        env = {
            "method": "POST",
            "url": "https://claude.ai/api/organizations/o/chat_conversations/c/completion",
            "headers": {"Cookie": "sessionKey=fake", "Host": "claude.ai",
                        "Content-Type": "application/json"},
            "body_b64": base64.b64encode(b'{"prompt":"hi"}').decode(),
        }
        with self.post(env) as r:
            body = r.read()
        self.assertIn(b'"type":"x"', body)
        self.assertIn(b'"type":"y"', body)
        method, url, kwargs = self.session.calls[0]
        self.assertEqual(method, "POST")
        self.assertTrue(kwargs["stream"])
        self.assertEqual(kwargs["headers"]["Cookie"], "sessionKey=fake")
        self.assertNotIn("Host", kwargs["headers"])
        self.assertEqual(kwargs["data"], b'{"prompt":"hi"}')

    def test_rate_limit_headers_pass_through(self):
        env = {"method": "GET",
               "url": "https://claude.ai/api/organizations",
               "headers": {}}
        with self.post(env) as r:
            r.read()
            self.assertEqual(r.headers.get("Retry-After"), "0")
            self.assertEqual(r.headers.get("X-RateLimit-Remaining"), "3")
            self.assertEqual(
                r.headers.get("Anthropic-Ratelimit-Requests-Reset"),
                "2030-01-01T00:00:00Z")
            self.assertIsNone(r.headers.get("Set-Cookie"))

    def test_mask_path_hides_ids(self):
        org = "11111111-2222-3333-4444-555555555555"
        conv = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
        masked = sidecar.mask_path(
            "/api/organizations/%s/chat_conversations/%s/completion"
            % (org, conv))
        self.assertEqual(
            masked,
            "/api/organizations/*/chat_conversations/*/completion")
        self.assertNotIn(org, masked)
        self.assertNotIn(conv, masked)
        self.assertEqual(sidecar.mask_path("/api/organizations"),
                         "/api/organizations")
        self.assertEqual(
            sidecar.mask_path("/api/organizations/%s/usage" % org),
            "/api/organizations/*/usage")
        # Unknown future segments are masked too.
        self.assertEqual(sidecar.mask_path("/api/new_thing/secret-id"),
                         "/api/*/*")

    def test_request_log_has_no_ids_cookie_or_body(self):
        org = "11111111-2222-3333-4444-555555555555"
        conv = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
        env = {
            "method": "POST",
            "url": ("https://claude.ai/api/organizations/%s"
                    "/chat_conversations/%s/completion" % (org, conv)),
            "headers": {"Cookie": "sessionKey=fake-secret-value"},
            "body_b64": base64.b64encode(
                b'{"prompt":"my private prompt"}').decode(),
        }
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            with self.post(env) as r:
                r.read()
        log = out.getvalue()
        self.assertIn("event=forward", log)
        self.assertIn("method=POST", log)
        self.assertIn(
            "path=/api/organizations/*/chat_conversations/*/completion", log)
        self.assertIn("status=200", log)
        self.assertIn("duration_ms=", log)
        self.assertIn("request_id=-", log)
        for banned in (org, conv, "fake-secret-value", "sessionKey",
                       "private prompt", "Cookie"):
            self.assertNotIn(banned, log)

    def test_upstream_error_log_has_no_details(self):
        class BoomSession:
            def request(self, method, url, **kwargs):
                raise RuntimeError(
                    "failed for org 11111111-2222 with sessionKey=fake")

        server = ThreadingHTTPServer(
            ("127.0.0.1", 0), sidecar.make_handler("test-token", BoomSession()))
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            env = {"method": "GET",
                   "url": "https://claude.ai/api/organizations",
                   "headers": {"Cookie": "sessionKey=fake-secret-value"}}
            req = urllib.request.Request(
                "http://127.0.0.1:%d/forward" % port,
                data=json.dumps(env).encode(),
                headers={"Content-Type": "application/json",
                         "X-Impersonate-Token": "test-token"},
                method="POST")
            err = io.StringIO()
            with contextlib.redirect_stderr(err):
                with self.assertRaises(urllib.error.HTTPError) as cm:
                    urllib.request.urlopen(req, timeout=5)
            self.assertEqual(cm.exception.code, 502)
            log = err.getvalue()
            self.assertIn("event=upstream_error", log)
            self.assertIn("error=RuntimeError", log)
            for banned in ("11111111", "fake-secret-value", "sessionKey"):
                self.assertNotIn(banned, log)
        finally:
            server.shutdown()
            server.server_close()

    def test_request_id_logged_not_forwarded(self):
        env = {
            "method": "GET",
            "url": "https://claude.ai/api/organizations",
            "headers": {"Cookie": "sessionKey=fake",
                        "X-Claude-Gateway-Request-Id": "abc123def456"},
        }
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            with self.post(env) as r:
                r.read()
        self.assertIn("request_id=abc123def456", out.getvalue())
        sent = self.session.calls[0][2]["headers"]
        self.assertNotIn("X-Claude-Gateway-Request-Id", sent)
        self.assertEqual(sent["Cookie"], "sessionKey=fake")

    def test_log_file_created_private(self):
        import tempfile
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "sidecar.log")
            fh = sidecar.open_log_file(path)
            fh.write("line\n")
            fh.close()
            self.assertEqual(oct(os.stat(path).st_mode & 0o777), "0o600")
            # Reopening an existing loose file tightens it.
            os.chmod(path, 0o644)
            fh = sidecar.open_log_file(path)
            fh.close()
            self.assertEqual(oct(os.stat(path).st_mode & 0o777), "0o600")

    def test_token_file_created_private(self):
        import tempfile
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "token")
            os.environ.pop("CLAUDE_IMPERSONATE_TOKEN", None)
            token = sidecar.load_or_create_token(path)
            self.assertTrue(token)
            self.assertEqual(oct(os.stat(path).st_mode & 0o777), "0o600")
            self.assertEqual(sidecar.load_or_create_token(path), token)


    def test_pinned_target_matches_gateway_ua(self):
        # The "chrome" alias shifts on library upgrade; the pinned
        # target must stay in step with transport.DefaultUA.
        self.assertEqual(sidecar.DEFAULT_IMPERSONATE, "chrome154")

    def test_navigation_default_headers_removed(self):
        env = {"method": "GET",
               "url": "https://claude.ai/api/organizations",
               "headers": {"Cookie": "sessionKey=fake"}}
        with self.post(env) as r:
            r.read()
        sent = self.session.calls[0][2]["headers"]
        for name in sidecar.NAV_ONLY_HEADERS:
            self.assertIsNone(sent[name])

    def test_cf_cookies_captured_and_replayed_per_account(self):
        class CfSession(FakeSession):
            pass
        made = []
        def factory():
            sess = CfSession()
            made.append(sess)
            return sess
        pool = sidecar.SessionPool(factory)
        server = ThreadingHTTPServer(
            ("127.0.0.1", 0), sidecar.make_handler("test-token", pool))
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            def post(cookie):
                env = {"method": "GET",
                       "url": "https://claude.ai/api/organizations",
                       "headers": {"Cookie": cookie}}
                req = urllib.request.Request(
                    "http://127.0.0.1:%d/forward" % port,
                    data=json.dumps(env).encode(),
                    headers={"Content-Type": "application/json",
                             "X-Impersonate-Token": "test-token"},
                    method="POST")
                with urllib.request.urlopen(req, timeout=5) as r:
                    r.read()
            # FakeResponse Set-Cookie has no cf names; seed directly.
            entry = pool.acquire({"Cookie": "sessionKey=aaa"})
            entry["cf"]["__cf_bm"] = "bm-value"
            post("sessionKey=aaa")
            post("sessionKey=bbb")
            self.assertEqual(len(made), 2)  # one session per account
            first = made[0].calls[0][2]["headers"]["Cookie"]
            second = made[1].calls[0][2]["headers"]["Cookie"]
            self.assertIn("__cf_bm=bm-value", first)
            self.assertNotIn("__cf_bm", second)
        finally:
            server.shutdown()
            server.server_close()

    def test_forward_sets_idle_abort_options(self):
        # C-12: a silent upstream must abort via libcurl low-speed
        # options, not hold the per-account lock until the total
        # timeout. Default idle window is 120s at < 1 byte/s.
        with unittest.mock.patch.dict(os.environ, {}, clear=False):
            os.environ.pop("IMPERSONATE_IDLE_TIMEOUT_SECONDS", None)
            opts = sidecar.idle_curl_options()
        self.assertEqual(sorted(opts.values()), [1, 120])
        env = {"method": "GET",
               "url": "https://claude.ai/api/organizations",
               "headers": {}}
        with self.post(env) as r:
            r.read()
        kwargs = self.session.calls[0][2]
        self.assertNotIn("curl_options", kwargs)
        self.assertEqual(sorted(self.session.curl.opts.values()), [1, 120])

    def test_forward_idle_abort_configurable_and_disableable(self):
        with unittest.mock.patch.dict(
                os.environ, {"IMPERSONATE_IDLE_TIMEOUT_SECONDS": "30"}):
            self.assertEqual(
                sorted(sidecar.idle_curl_options().values()), [1, 30])
        with unittest.mock.patch.dict(
                os.environ, {"IMPERSONATE_IDLE_TIMEOUT_SECONDS": "0"}):
            self.assertEqual(sidecar.idle_curl_options(), {})
        with unittest.mock.patch.dict(
                os.environ, {"IMPERSONATE_IDLE_TIMEOUT_SECONDS": "junk"}):
            self.assertEqual(
                sorted(sidecar.idle_curl_options().values()), [1, 120])
        # Disabled clears a value an earlier request set on the
        # pooled session's Curl handle.
        self.session.curl.opts[20] = 120
        with unittest.mock.patch.dict(
                os.environ, {"IMPERSONATE_IDLE_TIMEOUT_SECONDS": "0"}):
            sidecar.forward(self.session, "GET",
                            "https://claude.ai/api/organizations",
                            {}, b"")
        self.assertEqual(self.session.curl.opts[20], 0)

    def test_handler_socket_timeout_set(self):
        # A client stalling mid-envelope must not pin a thread.
        handler = sidecar.make_handler("test-token", self.session)
        self.assertGreater(handler.timeout, 120)

    def test_capture_cf_cookies_parses_set_cookie(self):
        cf = sidecar.capture_cf_cookies(
            {"Set-Cookie": "__cf_bm=abc123; Secure; Path=/, "
                           "_cfuvid=xyz; Secure"}, {})
        self.assertEqual(cf, {"__cf_bm": "abc123", "_cfuvid": "xyz"})


if __name__ == "__main__":
    unittest.main()


class SecurityTest(unittest.TestCase):
    def test_valid_proxy_allowlist(self):
        for ok in ("", "socks5h://127.0.0.1:1080",
                   "socks5://user:pass@proxy.example.com:1080",
                   "http://proxy.example.com:8080",
                   "https://proxy.example.com:443"):
            self.assertTrue(sidecar.valid_proxy(ok), ok)
        for bad in ("ftp://proxy.example.com:21",
                    "socks5h://proxy.example.com",          # no port
                    "socks5h://proxy.example.com:99999",    # bad port
                    "socks5h://proxy.example.com:1080/path",
                    "socks5h://proxy.example.com:1080?x=1",
                    "://nonsense", "socks5h://:1080"):
            self.assertFalse(sidecar.valid_proxy(bad), bad)
        self.assertNotIn("pass", sidecar.mask_proxy(
            "socks5://user:pass@proxy.example.com:1080"))

    def test_forward_refuses_invalid_proxy(self):
        session = FakeSession()
        with unittest.mock.patch.dict(
                os.environ, {"IMPERSONATE_PROXY": "ftp://evil.example.com:21"}):
            with self.assertRaises(ValueError):
                sidecar.forward(session, "GET", "https://claude.ai/api/x",
                                {}, b"")
        self.assertEqual(session.calls, [])

    def test_host_check_refuses_rebinding(self):
        session = FakeSession()
        server = ThreadingHTTPServer(
            ("127.0.0.1", 0), sidecar.make_handler("test-token", session))
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            req = urllib.request.Request(
                "http://127.0.0.1:%d/health" % port,
                headers={"Host": "evil.example.com"})
            with self.assertRaises(urllib.error.HTTPError) as cm:
                urllib.request.urlopen(req, timeout=5)
            self.assertEqual(cm.exception.code, 403)
            with urllib.request.urlopen(
                    "http://127.0.0.1:%d/health" % port, timeout=5) as r:
                self.assertEqual(json.load(r), {"ok": True})
        finally:
            server.shutdown()
            server.server_close()

    def test_token_file_perms_tightened(self):
        import tempfile
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "token")
            with open(path, "w", encoding="utf-8") as fh:
                fh.write("existing-token\n")
            os.chmod(path, 0o644)
            os.environ.pop("CLAUDE_IMPERSONATE_TOKEN", None)
            self.assertEqual(sidecar.load_or_create_token(path),
                             "existing-token")
            self.assertEqual(oct(os.stat(path).st_mode & 0o777), "0o600")

    def test_target_bad_port_refused(self):
        self.assertFalse(sidecar.target_allowed("https://claude.ai:99999/"))
        self.assertTrue(sidecar.target_allowed("https://claude.ai:443/api"))
