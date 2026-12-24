package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func warpTestClient(t *testing.T, mode string, primary http.HandlerFunc, sidecar http.HandlerFunc) (*Client, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	var primaryHits, sidecarHits atomic.Int32
	pm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		primary(w, r)
	}))
	t.Cleanup(pm.Close)
	t.Setenv("CLAUDE_BASE_URL", pm.URL)
	t.Setenv("CLAUDE_WARP", mode)
	t.Setenv("CLAUDE_WARP_PROXY", DefaultWarpProxy)
	t.Setenv("CLAUDE_IMPERSONATE_URL", "off")
	t.Setenv("CLAUDE_WARP_IMPERSONATE_URL", "")
	if sidecar != nil {
		sm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sidecarHits.Add(1)
			sidecar(w, r)
		}))
		t.Cleanup(sm.Close)
		t.Setenv("CLAUDE_WARP_IMPERSONATE_URL", sm.URL)
	}
	c, err := New("sessionKey=fake", "")
	if err != nil {
		t.Fatal(err)
	}
	return c, &primaryHits, &sidecarHits
}

func TestWarpAutoRetriesOnlyCloudflareBlock(t *testing.T) {
	c, primary, sidecar := warpTestClient(t, WarpAuto,
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(403)
			w.Write([]byte("<title>Just a moment...</title> challenge-platform"))
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`[{"uuid":"org-1","capabilities":["chat"]}]`))
		})
	orgs, err := c.Organizations(context.Background())
	if err != nil || len(orgs) != 1 || orgs[0].UUID != "org-1" {
		t.Fatalf("auto warp retry must succeed: orgs=%+v err=%v", orgs, err)
	}
	if primary.Load() != 1 || sidecar.Load() != 1 {
		t.Fatalf("hits primary=%d sidecar=%d, want 1/1", primary.Load(), sidecar.Load())
	}
}

func TestWarpAutoNoRetryOnRateLimitOrBadCookie(t *testing.T) {
	for _, status := range []int{429, 401} {
		c, primary, sidecar := warpTestClient(t, WarpAuto,
			func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status); w.Write([]byte("no")) },
			func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[]`)) })
		if _, err := c.Organizations(context.Background()); err == nil {
			t.Fatalf("status %d must error", status)
		}
		if primary.Load() != 1 || sidecar.Load() != 0 {
			t.Fatalf("status %d: hits primary=%d sidecar=%d, want 1/0", status, primary.Load(), sidecar.Load())
		}
	}
}

func TestWarpOffNoRetry(t *testing.T) {
	c, _, sidecar := warpTestClient(t, WarpOff,
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(403)
			w.Write([]byte("Just a moment... challenge-platform"))
		},
		func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`[]`)) })
	if _, err := c.Organizations(context.Background()); !IsCloudflareBlock(err) {
		t.Fatalf("want cloudflare block error, got %v", err)
	}
	if sidecar.Load() != 0 {
		t.Fatal("off mode must not use WARP")
	}
}

func TestWarpOnUnreachableProxyError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_BASE_URL", "")
	t.Setenv("CLAUDE_WARP", WarpOn)
	t.Setenv("CLAUDE_WARP_PROXY", "socks5h://127.0.0.1:1")
	t.Setenv("CLAUDE_IMPERSONATE_URL", "off")
	t.Setenv("CLAUDE_WARP_IMPERSONATE_URL", "")
	c, err := New("sessionKey=fake", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Organizations(context.Background())
	if err == nil || !strings.Contains(err.Error(), "WARP proxy unreachable") {
		t.Fatalf("want clear WARP error, got %v", err)
	}
}

func TestResolveWarpDefaults(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_WARP", "")
	t.Setenv("CLAUDE_WARP_PROXY", "")
	mode, proxy := ResolveWarp()
	if mode != WarpOff || proxy != DefaultWarpProxy {
		t.Fatalf("defaults mode=%q proxy=%q", mode, proxy)
	}
	if err := SaveWarp(WarpAuto, ""); err != nil {
		t.Fatal(err)
	}
	mode, _ = ResolveWarp()
	if mode != WarpAuto {
		t.Fatalf("saved mode=%q", mode)
	}
	if s := WarpStatus(); !strings.Contains(s, "auto") || !strings.Contains(s, "40000") {
		t.Fatalf("status=%q", s)
	}
}
