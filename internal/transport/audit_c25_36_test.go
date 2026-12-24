package transport

// Regression tests for audit C-26 (hard-coded Tehran timezone),
// C-31 (/proxy off dropping WARP egress) and C-36 (conversation
// list cap, deviceID race). C-25's SOCKS tests live in
// audit_regression_test.go.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestTimezoneNameResolution(t *testing.T) {
	cases := []struct {
		tz, local, link string
		offset          int
		want            string
	}{
		{"Europe/Berlin", "Local", "", 3600, "Europe/Berlin"},
		{":America/New_York", "Local", "", -18000, "America/New_York"},
		{"", "Asia/Tokyo", "", 32400, "Asia/Tokyo"},
		{"", "Local", "../usr/share/zoneinfo/Europe/Paris", 3600, "Europe/Paris"},
		{"IRST-3:30", "Local", "", 12600, "Asia/Tehran"}, // POSIX TZ form
		{"", "Local", "", 12600, "Asia/Tehran"},
		{"", "Local", "", 3600, "UTC"}, // never claim Tehran elsewhere
		{"Not/AZone", "Local", "", 0, "UTC"},
	}
	for _, c := range cases {
		if got := timezoneName(c.tz, c.local, c.link, c.offset); got != c.want {
			t.Errorf("timezoneName(%q,%q,%q,%d) = %q, want %q",
				c.tz, c.local, c.link, c.offset, got, c.want)
		}
	}
}

func TestLocalTimezoneEnvOverride(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_TIMEZONE", "Europe/Berlin")
	if got := localTimezone(); got != "Europe/Berlin" {
		t.Fatalf("localTimezone = %q", got)
	}
	// The payload carries it, not a hard-coded Tehran.
	body := string(completionPayload("hi", SendOptions{}, true))
	if !strings.Contains(body, `"timezone":"Europe/Berlin"`) {
		t.Fatalf("payload timezone wrong: %s", body)
	}
}

func TestDeviceIDConcurrentFirstCallsAgree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	deviceMu.Lock()
	device = ""
	deviceMu.Unlock()
	t.Cleanup(func() {
		deviceMu.Lock()
		device = ""
		deviceMu.Unlock()
	})
	ids := make([]string, 16)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i] = deviceID()
		}(i)
	}
	wg.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatalf("concurrent deviceIDs disagree: %v", ids)
		}
	}
	b, err := os.ReadFile(filepath.Join(home, ".claude_device_id"))
	if err != nil || strings.TrimSpace(string(b)) != ids[0] {
		t.Fatalf("persisted device id = %q err=%v", b, err)
	}
}

func TestSetProxyOffRestoresWarpEgress(t *testing.T) {
	// WARP on, no warp sidecar: clearing the proxy must put the
	// client back on the WARP proxy, not direct (C-31).
	c := &Client{WarpMode: WarpOn, WarpProxy: "socks5h://127.0.0.1:40000"}
	if err := c.SetProxy("socks5h://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	if c.Proxy != "socks5h://127.0.0.1:1080" {
		t.Fatalf("proxy = %q", c.Proxy)
	}
	if err := c.SetProxy(""); err != nil {
		t.Fatal(err)
	}
	if c.Proxy != c.WarpProxy || c.HTTP == nil || c.HTTP != c.warpHTTP {
		t.Fatalf("after /proxy off: proxy=%q warpHTTP set=%v", c.Proxy, c.warpHTTP != nil)
	}
	// Control: WARP off clears to direct.
	c2 := &Client{WarpMode: WarpOff}
	if err := c2.SetProxy("socks5h://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	if err := c2.SetProxy(""); err != nil {
		t.Fatal(err)
	}
	if c2.Proxy != "" {
		t.Fatalf("warp-off proxy = %q, want direct", c2.Proxy)
	}
}

func TestSetProxyOffRestoresWarpSidecar(t *testing.T) {
	c := &Client{
		WarpMode: WarpOn, WarpProxy: "socks5h://127.0.0.1:40000",
		WarpImpersonate: "http://127.0.0.1:8791", Impersonate: "http://127.0.0.1:8791",
	}
	// Explicit proxy must actually apply (sidecar egress ignores it).
	if err := c.SetProxy("socks5h://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	if c.Impersonate != "" {
		t.Fatalf("impersonate = %q, explicit proxy would be ignored", c.Impersonate)
	}
	if err := c.SetProxy(""); err != nil {
		t.Fatal(err)
	}
	if c.Impersonate != c.WarpImpersonate || c.Proxy != "" {
		t.Fatalf("after off: impersonate=%q proxy=%q", c.Impersonate, c.Proxy)
	}
}

func TestListConversationsReportsTruncation(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		w.Header().Set("Content-Type", "application/json")
		// Always another page: the 20-page cap must be reported.
		fmt.Fprintf(w, `{"data":[{"uuid":"u%d","name":"chat"}],"has_more":true,"cursor":"c%d"}`, pages, pages)
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, HTTP: srv.Client()}
	convs, truncated, err := c.ListConversations(context.Background(), "org")
	if err != nil {
		t.Fatal(err)
	}
	if !truncated || len(convs) != 20 {
		t.Fatalf("convs=%d truncated=%v, want 20/true", len(convs), truncated)
	}
	// Control: a short list is not truncated.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"uuid":"u1","name":"chat"}],"has_more":false}`)
	}))
	defer srv2.Close()
	c2 := &Client{Base: srv2.URL, HTTP: srv2.Client()}
	convs, truncated, err = c2.ListConversations(context.Background(), "org")
	if err != nil || truncated || len(convs) != 1 {
		t.Fatalf("convs=%d truncated=%v err=%v", len(convs), truncated, err)
	}
}
