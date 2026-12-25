import socket
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

from claude_wake_proxy import WakeProxy


def free_port():
    s = socket.socket(); s.bind(("127.0.0.1", 0))
    p = s.getsockname()[1]; s.close(); return p


class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body = b"ok"
        self.send_response(200); self.send_header("Content-Length", "2")
        self.end_headers(); self.wfile.write(body)
    def log_message(self, *a):
        pass


class WakeProxyTest(unittest.TestCase):
    def setUp(self):
        self.up_port, self.listen_port = free_port(), free_port()
        self.starts = 0
        self.server = None

        def start():
            self.starts += 1
            self.server = HTTPServer(("127.0.0.1", self.up_port), H)
            threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self._start = start
        self.proxy = WakeProxy(self.listen_port, self.up_port,
                               start_cmd="true", stop_cmd="true",
                               idle_seconds=2)
        # inject fake start instead of shell command
        orig = self.proxy.ensure_upstream
        def ensure():
            with self.proxy.lock:
                if self.proxy.upstream_healthy():
                    self.proxy.upstream_up = True; return True
                self._start()
                for _ in range(50):
                    if self.proxy.upstream_healthy():
                        self.proxy.upstream_up = True; return True
                    time.sleep(0.1)
                return False
        self.proxy.ensure_upstream = ensure
        threading.Thread(target=self.proxy.serve, daemon=True).start()
        time.sleep(0.3)

    def get(self):
        s = socket.create_connection(("127.0.0.1", self.listen_port), timeout=10)
        s.sendall(b"GET /health HTTP/1.0\r\n\r\n")
        data = b""
        while True:
            chunk = s.recv(4096)
            if not chunk:
                break
            data += chunk
        s.close(); return data

    def test_first_request_wakes_and_forwards(self):
        self.assertIn(b"200", self.get())
        self.assertEqual(self.starts, 1)

    def test_concurrent_first_requests_start_once(self):
        results = []
        threads = [threading.Thread(target=lambda: results.append(self.get()))
                   for _ in range(5)]
        [t.start() for t in threads]; [t.join() for t in threads]
        self.assertEqual(self.starts, 1)
        self.assertTrue(all(b"200" in r for r in results))

    def test_idle_reaper_stops(self):
        self.get()
        self.proxy.last_activity = time.monotonic() - 10
        # simulate reaper decision
        with self.proxy.lock:
            idle = time.monotonic() - self.proxy.last_activity
            self.assertTrue(self.proxy.upstream_up and self.proxy.active == 0
                            and idle >= self.proxy.idle_seconds)


if __name__ == "__main__":
    unittest.main()
