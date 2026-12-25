#!/usr/bin/env python3
"""On-demand wake proxy for claude-pool.

Sits on the public gateway port and sleeps in accept() (no polling,
near-zero CPU). The first connection runs the start command, waits for
the upstream gateway health check, then forwards bytes both ways.
After --idle-seconds with no active connection it runs the stop
command so the gateway/sidecar/tunnels do not burn resources.

Example:
  python3 claude_wake_proxy.py --listen 8787 --upstream 8788 \
      --start-cmd ./start.sh --stop-cmd ./stop.sh --idle-seconds 1800
"""
import argparse
import socket
import subprocess
import sys
import threading
import time
import urllib.request


class WakeProxy:
    def __init__(self, listen_port, upstream_port, start_cmd, stop_cmd,
                 idle_seconds, health_path="/health", start_timeout=120):
        self.listen_port = listen_port
        self.upstream_port = upstream_port
        self.start_cmd = start_cmd
        self.stop_cmd = stop_cmd
        self.idle_seconds = idle_seconds
        self.health_path = health_path
        self.start_timeout = start_timeout
        self.lock = threading.Lock()
        self.active = 0
        self.last_activity = time.monotonic()
        self.upstream_up = False
        self._stop = threading.Event()

    def log(self, msg):
        print(f"[wake-proxy] {msg}", flush=True)

    def upstream_healthy(self):
        try:
            with urllib.request.urlopen(
                    f"http://127.0.0.1:{self.upstream_port}{self.health_path}",
                    timeout=2) as r:
                return r.status == 200
        except Exception:
            return False

    def ensure_upstream(self):
        """Start upstream if needed; serialised so concurrent first
        requests trigger exactly one start."""
        with self.lock:
            if self.upstream_healthy():
                self.upstream_up = True
                return True
            self.log("first request: starting gateway")
            t0 = time.monotonic()
            try:
                subprocess.run(self.start_cmd, shell=True, timeout=self.start_timeout)
            except Exception as e:
                self.log(f"start command failed: {e}")
                return False
            deadline = time.monotonic() + self.start_timeout
            while time.monotonic() < deadline:
                if self.upstream_healthy():
                    self.upstream_up = True
                    self.log(f"gateway up in {time.monotonic()-t0:.1f}s")
                    return True
                time.sleep(0.5)
            self.log("gateway did not become healthy in time")
            return False

    def _reaper(self):
        # Only wakes periodically while upstream is up; when down it
        # blocks on the event with a long timeout (no busy polling).
        while not self._stop.wait(30 if self.upstream_up else 3600):
            with self.lock:
                idle = time.monotonic() - self.last_activity
                if (self.upstream_up and self.active == 0
                        and idle >= self.idle_seconds):
                    self.log(f"idle {idle:.0f}s: stopping gateway")
                    self.upstream_up = False
                    stop = self.stop_cmd
                else:
                    stop = None
            if stop:
                try:
                    subprocess.run(stop, shell=True, timeout=60)
                except Exception as e:
                    self.log(f"stop command failed: {e}")

    def _forward(self, src, dst):
        try:
            while True:
                data = src.recv(65536)
                if not data:
                    break
                dst.sendall(data)
                self.last_activity = time.monotonic()
        except OSError:
            pass
        finally:
            for s in (src, dst):
                try:
                    s.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass

    def handle(self, client):
        with self.lock:
            self.active += 1
            self.last_activity = time.monotonic()
        try:
            if not self.ensure_upstream():
                client.close()
                return
            upstream = socket.create_connection(
                ("127.0.0.1", self.upstream_port), timeout=10)
            t = threading.Thread(target=self._forward,
                                 args=(upstream, client), daemon=True)
            t.start()
            self._forward(client, upstream)
            t.join(timeout=5)
        except OSError as e:
            self.log(f"connection error: {e}")
        finally:
            with self.lock:
                self.active -= 1
                self.last_activity = time.monotonic()
            try:
                client.close()
            except OSError:
                pass

    def serve(self):
        srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        srv.bind(("127.0.0.1", self.listen_port))
        srv.listen(64)
        threading.Thread(target=self._reaper, daemon=True).start()
        self.log(f"listening on 127.0.0.1:{self.listen_port} -> "
                 f"127.0.0.1:{self.upstream_port}, idle stop "
                 f"{self.idle_seconds}s (sleeping, no polling)")
        while True:
            client, _ = srv.accept()  # blocks: zero CPU while idle
            threading.Thread(target=self.handle, args=(client,),
                             daemon=True).start()


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--listen", type=int, default=8787)
    p.add_argument("--upstream", type=int, default=8788)
    p.add_argument("--start-cmd", required=True)
    p.add_argument("--stop-cmd", required=True)
    p.add_argument("--idle-seconds", type=int, default=1800)
    a = p.parse_args()
    WakeProxy(a.listen, a.upstream, a.start_cmd, a.stop_cmd,
              a.idle_seconds).serve()


if __name__ == "__main__":
    main()
