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

// InstallHint is the exact command that enables the sidecar here.
func InstallHint() string {
	if os.Getenv("PREFIX") != "" || fileExists("/data/data/com.termux") {
		// Android/Termux: curl_cffi ships no stable Android wheel;
		// the beta (--pre) build is the supported route.
		return "pkg install python && pip install --pre curl_cffi"
	}
	return "pip install curl_cffi"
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
		if healthy(explicit) {
			return explicit, "", noop
		}
		return "", "Sidecar configured at " + explicit + " but not answering; continuing direct. Start it: python3 lib/impersonate_proxy.py", noop
	}
	if os.Getenv("CLAUDE_IMPERSONATE_URL") == "off" {
		return "", "", noop
	}
	if healthy(DefaultURL) {
		os.Setenv("CLAUDE_IMPERSONATE_URL", DefaultURL)
		return DefaultURL, "", noop
	}
	script := ScriptPath()
	if script == "" {
		return "", "Sidecar script not found next to the binary; continuing direct. Reinstall to restore lib/impersonate_proxy.py.", noop
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		return "", "Sidecar off (no python3); continuing direct. Enable it: " + InstallHint(), noop
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	check := exec.CommandContext(ctx, py, "-c", "import curl_cffi")
	checkErr := check.Run()
	cancel()
	if checkErr != nil {
		return "", "Sidecar off (curl_cffi missing); continuing direct. Enable it: " + InstallHint(), noop
	}
	cmd := exec.Command(py, script, "--port", "8790")
	cmd.Stdout, cmd.Stderr = nil, nil
	if err := cmd.Start(); err != nil {
		return "", fmt.Sprintf("Sidecar failed to start (%v); continuing direct.", err), noop
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if healthy(DefaultURL) {
			os.Setenv("CLAUDE_IMPERSONATE_URL", DefaultURL)
			return DefaultURL, "", func() {
				if cmd.Process != nil {
					cmd.Process.Kill()
					cmd.Wait()
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	cmd.Process.Kill()
	cmd.Wait()
	return "", "Sidecar did not come up on " + DefaultURL + "; continuing direct. Check: python3 " + script, noop
}

var _ = strings.TrimSpace
