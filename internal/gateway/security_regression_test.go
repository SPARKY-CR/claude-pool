package gateway

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// L1: Host check refuses DNS-rebinding hosts on a loopback bind,
// allows loopback and explicit allowlist hosts; /health detail
// accepts x-api-key as well as Bearer, status-only without either.
func TestHostCheckAndHealthXAPIKey(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{})
	srv.Impersonate = "off"
	srv.BindHost = "127.0.0.1"
	get := func(host, header, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Host = host
		if header != "" {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := get("evil.example.com", "x-api-key", "test-key"); rec.Code != 403 {
		t.Fatalf("rebinding host: got %d %s", rec.Code, rec.Body.String())
	}
	rec := get("127.0.0.1:8787", "x-api-key", "test-key")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"accounts"`) {
		t.Fatalf("x-api-key health detail: %d %s", rec.Code, rec.Body.String())
	}
	rec = get("localhost:8787", "", "")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"accounts"`) {
		t.Fatalf("unauth health must be status-only: %d %s", rec.Code, rec.Body.String())
	}
	srv.AllowedHosts = []string{"gateway.local"}
	if rec := get("gateway.local", "Authorization", "Bearer test-key"); rec.Code != 200 {
		t.Fatalf("allowlisted host: %d %s", rec.Code, rec.Body.String())
	}
}

// L2: non-loopback bind refused without explicit opt-in.
func TestValidateBindHost(t *testing.T) {
	for _, host := range []string{"", "127.0.0.1", "127.0.0.2", "::1", "localhost", "app.localhost"} {
		if err := ValidateBindHost(host, false); err != nil {
			t.Errorf("loopback %q refused: %v", host, err)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "192.168.1.5", "example.com"} {
		if err := ValidateBindHost(host, false); err == nil {
			t.Errorf("non-loopback %q allowed without opt-in", host)
		}
		if err := ValidateBindHost(host, true); err != nil {
			t.Errorf("non-loopback %q refused with opt-in: %v", host, err)
		}
	}
}

// I2: ANTHROPIC_BASE_URL allowlist is https (http loopback only).
func TestValidateOfficialBase(t *testing.T) {
	for _, ok := range []string{
		"https://api.anthropic.com", "https://gateway.example.com/anthropic",
		"http://127.0.0.1:8080", "http://localhost:8080",
	} {
		if err := validateOfficialBase(ok); err != nil {
			t.Errorf("valid base %q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://api.anthropic.com", "http://192.168.1.5:8080",
		"https://user:pass@api.anthropic.com", "ftp://api.anthropic.com",
		"https://api.anthropic.com?x=1", "not a url", "",
	} {
		if err := validateOfficialBase(bad); err == nil {
			t.Errorf("bad base %q allowed", bad)
		}
	}
}

// I1: memory sanitisation redacts credential shapes, drops
// cookie lines whole, keeps ordinary exact material.
func TestSanitizeForMemoryRedacts(t *testing.T) {
	in := "deploy with api_key=fakevalue123456\n" +
		"Cookie: sessionKey=fake-session; other=fake-other\n" +
		"commit 8ee1dc8deadbeefcafe0123456789abcdef01234 stays\n" +
		"password: hunter2hunter2\n"
	out := sanitizeForMemory(in)
	for _, leaked := range []string{"fakevalue123456", "fake-session", "fake-other", "hunter2"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("memory leaked %q: %q", leaked, out)
		}
	}
	if !strings.Contains(out, "8ee1dc8deadbeef") || !strings.Contains(out, "[redacted]") {
		t.Fatalf("memory lost ordinary/redacted context: %q", out)
	}
}

// L6: Claude Projects header docs are opt-in (default off), on
// only when explicitly enabled.
func TestProjectModeDefaultOff(t *testing.T) {
	setupHome(t, "a1")
	t.Setenv("CLAUDE_PROJECT_MODE", "")
	srv := testServer(&fakeRunner{})
	if srv.projectMode() {
		t.Fatal("project mode on by default; header docs must be opt-in")
	}
	t.Setenv("CLAUDE_PROJECT_MODE", "on")
	if !srv.projectMode() {
		t.Fatal("project mode explicit on not honoured")
	}
}

// L3: a loosened local API key file is tightened to 0600 on load.
func TestLoadOrCreateKeyTightensPerms(t *testing.T) {
	setupHome(t, "a1")
	if err := os.WriteFile(KeyPath(), []byte("sk-local-fake\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	key, created, err := LoadOrCreateKey()
	if err != nil || created || key != "sk-local-fake" {
		t.Fatalf("load key: %q created=%v err=%v", key, created, err)
	}
	fi, err := os.Stat(KeyPath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file perms %v, want 0600", fi.Mode().Perm())
	}
}
