package sidecar

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestInstallHintTermux(t *testing.T) {
	t.Setenv("PREFIX", "/data/data/com.termux/files/usr")
	if h := InstallHint(); !strings.Contains(h, "pkg install python") || !strings.Contains(h, "curl_cffi==") {
		t.Fatalf("termux hint = %q", h)
	}
}

func TestEnsureExplicitOff(t *testing.T) {
	t.Setenv("CLAUDE_IMPERSONATE_URL", "off")
	url, note, stop := Ensure()
	defer stop()
	if url != "" || note != "" {
		t.Fatalf("off must stay off: url=%q note=%q", url, note)
	}
}

func TestEnsureMissingCurlCffiNote(t *testing.T) {
	if healthy(DefaultURL) {
		t.Skip("a real sidecar is already running on " + DefaultURL)
	}
	// A fake python3 that fails the import check.
	dir := t.TempDir()
	py := filepath.Join(dir, "python3")
	os.WriteFile(py, []byte("#!/bin/sh\nexit 1\n"), 0o755)
	script := filepath.Join(dir, "lib", "impersonate_proxy.py")
	os.MkdirAll(filepath.Dir(script), 0o755)
	os.WriteFile(script, []byte("# fake\n"), 0o644)
	t.Setenv("PATH", dir)
	t.Setenv("CLAUDE_IMPERSONATE_URL", "")
	t.Setenv("HOME", dir)
	wd, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(wd)
	url, note, stop := Ensure()
	defer stop()
	if url != "" || !strings.Contains(note, "curl_cffi") {
		t.Fatalf("want clear missing-dep note, url=%q note=%q", url, note)
	}
}

// An explicitly configured sidecar that is still booting is
// waited for (bounded), not immediately abandoned.
func TestEnsureExplicitWaitsForBootingSidecar(t *testing.T) {
	var healthyFlag atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthyFlag.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ts.Close()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_URL", ts.URL)
	old := explicitWaitTimeout
	explicitWaitTimeout = 5 * time.Second
	defer func() { explicitWaitTimeout = old }()
	go func() {
		time.Sleep(600 * time.Millisecond)
		healthyFlag.Store(true)
	}()
	start := time.Now()
	url, note, stop := Ensure()
	defer stop()
	if url != ts.URL || note != "" {
		t.Fatalf("booting sidecar abandoned: url=%q note=%q", url, note)
	}
	if time.Since(start) < 500*time.Millisecond {
		t.Fatal("Ensure did not wait/retry")
	}

	// Bounded: never-healthy explicit sidecar gives up in time.
	healthyFlag.Store(false)
	explicitWaitTimeout = 700 * time.Millisecond
	start = time.Now()
	url, note, stop = Ensure()
	defer stop()
	if url != "" || !strings.Contains(note, "not answering") {
		t.Fatalf("down sidecar: url=%q note=%q", url, note)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("Ensure wait not bounded: %v", time.Since(start))
	}
}
