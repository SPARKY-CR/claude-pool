package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestImpersonateOffByDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_URL", "")
	c, err := New("sessionKey=fake", "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Impersonate != "" {
		t.Fatalf("impersonate should be off, got %q", c.Impersonate)
	}
	if ResolveImpersonate("off") != "" {
		t.Fatal("off must disable")
	}
}

func TestImpersonateRejectsNonLoopback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := NewFull("sessionKey=fake", "", "http://203.0.113.9:8790"); err == nil {
		t.Fatal("non-loopback sidecar URL must be rejected (cookie safety)")
	}
}

func fakeSidecar(t *testing.T, wantToken string, status int, body string) (*httptest.Server, *forwardRequest) {
	t.Helper()
	var got forwardRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/forward" {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("X-Impersonate-Token") != wantToken {
			w.Header().Set("X-Impersonate-Error", "1")
			w.WriteHeader(401)
			io.WriteString(w, `{"error":"bad local token"}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &got); err != nil {
			t.Errorf("envelope: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		fl, _ := w.(http.Flusher)
		for _, part := range strings.SplitAfter(body, "\n\n") {
			io.WriteString(w, part)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestImpersonateStreamingPassthrough(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_TOKEN", "local-test-token")
	sse := "event: message_start\ndata: {\"type\":\"message_start\"}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	srv, got := fakeSidecar(t, "local-test-token", 200, sse)
	c, err := NewFull("sessionKey=fake-cookie", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	err = c.Stream(context.Background(), "org1", "conv1", "hello",
		SendOptions{}, func(ev Event) { text.WriteString(ev.TextDelta()) })
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "hi" {
		t.Fatalf("streamed text = %q", text.String())
	}
	if got.Method != "POST" || !strings.Contains(got.URL, "/completion") {
		t.Fatalf("envelope method/url: %s %s", got.Method, got.URL)
	}
	if got.Headers["Cookie"] != "sessionKey=fake-cookie" {
		t.Fatalf("cookie header not forwarded: %v", got.Headers)
	}
	raw, _ := base64.StdEncoding.DecodeString(got.BodyB64)
	if got.Headers["Content-Encoding"] != "gzip" {
		t.Fatalf("completion body not gzipped: %v", got.Headers)
	}
	zr, zerr := gzip.NewReader(bytes.NewReader(raw))
	if zerr != nil {
		t.Fatal(zerr)
	}
	raw, _ = io.ReadAll(zr)
	if !strings.Contains(string(raw), `"prompt":"hello"`) {
		t.Fatalf("body not forwarded: %s", raw)
	}
}

func TestImpersonateSetupValidationPath(t *testing.T) {
	// Setup validates a cookie via Organizations(); it must work
	// through the sidecar on a Cloudflare-blocked server.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_TOKEN", "local-test-token")
	srv, got := fakeSidecar(t, "local-test-token", 200,
		`[{"uuid":"org1","capabilities":["chat"]}]`)
	c, err := NewFull("sessionKey=fake-cookie", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	org, err := c.OrgUUID(context.Background())
	if err != nil || org != "org1" {
		t.Fatalf("org=%q err=%v", org, err)
	}
	if got.Method != "GET" || !strings.HasSuffix(got.URL, "/api/organizations") {
		t.Fatalf("envelope: %s %s", got.Method, got.URL)
	}
}

func TestImpersonateTokenRejected(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_TOKEN", "wrong-token")
	srv, _ := fakeSidecar(t, "right-token", 200, "[]")
	c, err := NewFull("sessionKey=fake", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Organizations(context.Background())
	if err == nil || !strings.Contains(err.Error(), "rejected the local token") {
		t.Fatalf("want token error, got %v", err)
	}
}

func TestImpersonateCloudflareBodyStillDiagnosed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_TOKEN", "local-test-token")
	srv, _ := fakeSidecar(t, "local-test-token", 403,
		"<title>Just a moment...</title> challenge-platform")
	c, err := NewFull("sessionKey=fake", "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Organizations(context.Background())
	te, ok := err.(*Error)
	if !ok || !te.CF || te.Status != 403 {
		t.Fatalf("want CF 403 error, got %v", err)
	}
}

func TestImpersonateTokenFromFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_IMPERSONATE_TOKEN", "")
	if err := os.WriteFile(ImpersonateTokenPath(), []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ResolveImpersonateToken(); got != "file-token" {
		t.Fatalf("token = %q", got)
	}
}
