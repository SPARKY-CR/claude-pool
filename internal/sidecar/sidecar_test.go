package sidecar

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallHintTermux(t *testing.T) {
	t.Setenv("PREFIX", "/data/data/com.termux/files/usr")
	if h := InstallHint(); !strings.Contains(h, "pkg install python") || !strings.Contains(h, "--pre curl_cffi") {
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
