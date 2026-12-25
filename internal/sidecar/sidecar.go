// Package sidecar auto-starts the browser-fingerprint sidecar
// (lib/impersonate_proxy.py, curl_cffi) when it is installed, so
// chat/accounts/serve use it without a second terminal. When it
// cannot run (no python3 / no curl_cffi / script missing) it
// returns a plain note with the exact install command instead of
// failing silently; callers continue direct with bounded timeouts.
package sidecar

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"claude/internal/transport"
)

const DefaultURL = "http://127.0.0.1:8790"

// WarpURL is the second sidecar instance whose egress goes
// through the local WARP proxy (auto mode fallback).
const WarpURL = "http://127.0.0.1:8791"

// InstallHint is the exact command that enables the sidecar here.
func InstallHint() string {
	if os.Getenv("PREFIX") != "" || fileExists("/data/data/com.termux") {
		// Android/Termux: curl_cffi ships no stable Android wheel;
		// the beta (--pre) build is the supported route.
		return "pkg install python && pip install 'curl_cffi==0.13.0'"
	}
	return "pip install 'curl_cffi==0.13.0'"
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// ScriptPath finds impersonate_proxy.py next to the binary.
func ScriptPath() string {
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		dirs = append(dirs, filepath.Dir(exe))
	}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	for _, d := range dirs {
		for _, cand := range []string{
			filepath.Join(d, "lib", "impersonate_proxy.py"),
			filepath.Join(d, "impersonate_proxy.py"),
		} {
			if fileExists(cand) {
				return cand
			}
		}
	}
	return ""
}

// explicitWaitTimeout bounds how long Ensure waits for an
// explicitly configured sidecar to start answering before
// giving up on it for this run. A var so tests can shrink it.
var explicitWaitTimeout = 10 * time.Second

// waitHealthy polls url/health until it answers or timeout
// expires. Account validation / serve must not race a sidecar
// that is still booting (watchdog restart, second terminal).
func waitHealthy(url string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if healthy(url) {
			return true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		wait := 200 * time.Millisecond
		if remaining < wait {
			wait = remaining
		}
		time.Sleep(wait)
	}
}

func healthy(url string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// Ensure makes the sidecar usable and points the transport at it.
// Returns (url, note, stop): url "" means direct mode and note
// explains why plus the exact fix. stop kills a sidecar we spawned
// (never one that was already running).
func Ensure() (string, string, func()) {
	noop := func() {}
	if explicit := transport.ResolveImpersonate(""); explicit != "" {
		if waitHealthy(explicit, explicitWaitTimeout) {
			return explicit, "", noop
		}
		return "", "Sidecar configured at " + explicit + " but not answering after waiting; requests through it will fail until it starts. Start it: python3 lib/impersonate_proxy.py", noop
	}
	if os.Getenv("CLAUDE_IMPERSONATE_URL") == "off" {
		return "", "", noop
	}
	if healthy(DefaultURL) {
		os.Setenv("CLAUDE_IMPERSONATE_URL", DefaultURL)
		return DefaultURL, "", noop
	}
	url, note, stop := ensureInstance("8790", "")
	if url != "" {
		os.Setenv("CLAUDE_IMPERSONATE_URL", url)
	}
	return url, note, stop
}

// ensureInstance spawns one sidecar on port with an optional
// upstream proxy (the WARP endpoint for the warp instance).
func ensureInstance(port, upstream string) (string, string, func()) {
	noop := func() {}
	url := "http://127.0.0.1:" + port
	if healthy(url) {
		return url, "", noop
	}
	script := ScriptPath()
	if script == "" {
		return "", "Sidecar script not found next to the binary; continuing direct. Reinstall to restore lib/impersonate_proxy.py.", noop
	}
	py := findPython(script)
	if py == "" {
		return "", "Sidecar off (no python3); continuing direct. Enable it: " + InstallHint(), noop
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	check := exec.CommandContext(ctx, py, "-c", "import curl_cffi")
	checkErr := check.Run()
	cancel()
	if checkErr != nil {
		return "", "Sidecar off (curl_cffi missing); continuing direct. Enable it: " + InstallHint(), noop
	}
	cmd := exec.Command(py, script, "--port", port)
	if upstream != "" {
		cmd.Env = append(os.Environ(), "IMPERSONATE_PROXY="+upstream)
	}
	cmd.Stdout, cmd.Stderr = nil, nil
	if err := cmd.Start(); err != nil {
		return "", fmt.Sprintf("Sidecar failed to start (%v); continuing direct.", err), noop
	}
	if waitHealthy(url, 8*time.Second) {
		return url, "", func() {
			if cmd.Process != nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		}
	}
	cmd.Process.Kill()
	cmd.Wait()
	return "", "Sidecar did not come up on " + url + "; continuing direct. Check: python3 " + script, noop
}

// EnsureWarp is Ensure plus WARP egress:
//   - off:  plain Ensure.
//   - on:   the sidecar itself egresses through the WARP proxy.
//   - auto: direct sidecar first, plus a second warp-routed
//     sidecar the transport retries through only after a
//     Cloudflare block.
//
// When the sidecar cannot run, notes say so plainly and the
// transport falls back to the WARP proxy directly (on/auto).
func EnsureWarp(mode, warpProxy string) (string, string, func()) {
	if mode == transport.WarpOff {
		return Ensure()
	}
	noop := func() {}
	if explicit := transport.ResolveImpersonate(""); explicit != "" {
		// A manually started sidecar keeps its own upstream;
		// we cannot reroute it. The transport then guarantees
		// WARP egress directly (on) or on block retry (auto).
		note := "WARP " + mode + ": sidecar already configured at " + explicit + "; its upstream is unchanged (set IMPERSONATE_PROXY=" + warpProxy + " on it for sidecar+WARP)."
		if waitHealthy(explicit, explicitWaitTimeout) {
			return explicit, note, noop
		}
		return "", note + " It is not answering after waiting; requests through it will fail until it starts.", noop
	}
	if os.Getenv("CLAUDE_IMPERSONATE_URL") == "off" {
		return "", "WARP " + mode + " via " + transport.MaskProxy(warpProxy) + " (sidecar off).", noop
	}
	if mode == transport.WarpOn {
		url, note, stop := ensureInstance("8790", warpProxy)
		if url != "" {
			os.Setenv("CLAUDE_IMPERSONATE_URL", url)
			os.Setenv("CLAUDE_WARP_IMPERSONATE_URL", url)
			return url, "WARP on: egress via " + transport.MaskProxy(warpProxy) + " (sidecar).", stop
		}
		return "", "WARP on via " + transport.MaskProxy(warpProxy) + " direct. " + note, stop
	}
	// auto
	url, note, stop := Ensure()
	wurl, wnote, wstop := ensureInstance("8791", warpProxy)
	combined := func() { wstop(); stop() }
	if wurl != "" {
		os.Setenv("CLAUDE_WARP_IMPERSONATE_URL", wurl)
		note = strings.TrimSpace(note + " WARP auto: direct first; Cloudflare block retries via " + transport.MaskProxy(warpProxy) + ".")
		return url, note, combined
	}
	note = strings.TrimSpace(note + " WARP auto: direct first; Cloudflare block retries via " + transport.MaskProxy(warpProxy) + " direct (warp sidecar unavailable: " + wnote + ").")
	return url, note, combined
}

// findPython prefers a venv next to the binary or script (server
// installs keep curl_cffi there, not in system python3), then
// falls back to python3 on PATH.
func findPython(script string) string {
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		dirs = append(dirs, filepath.Dir(exe))
	}
	if script != "" {
		d := filepath.Dir(script)
		dirs = append(dirs, d, filepath.Dir(d))
	}
	for _, d := range dirs {
		for _, cand := range []string{
			filepath.Join(d, "venv", "bin", "python"),
			filepath.Join(d, "venv", "bin", "python3"),
		} {
			if fileExists(cand) {
				return cand
			}
		}
	}
	if py, err := exec.LookPath("python3"); err == nil {
		return py
	}
	return ""
}
