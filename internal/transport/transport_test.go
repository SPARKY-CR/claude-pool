package transport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveCookiePicksPoolAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"CLAUDE_SESSION_COOKIE", "CLAUDE_SESSION_KEY", "CLAUDE_SESSION_KEY_FILE", "CLAUDE_CF_CLEARANCE"} {
		t.Setenv(k, "")
	}
	if err := os.WriteFile(filepath.Join(home, ".claude_session_key_test"), []byte("fake-pool-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := ResolveCookie("", "")
	if err != nil || h != "sessionKey=fake-pool-key" {
		t.Fatalf("default must auto-pick pool account: %q err=%v", h, err)
	}
}

func TestSSEParsing(t *testing.T) {
	raw := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"data: {\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"plan\"}}\n\n" +
		"data: {\"delta\":{\"type\":\"thinking_summary_delta\",\"summary\":\"short\"}}\n\n"
	var texts, thinks, sums string
	err := ScanSSE(strings.NewReader(raw), func(e Event) {
		texts += e.TextDelta()
		thinks += e.ThinkingDelta()
		if e.ThinkingDelta() == "" {
			sums += e.SummaryDelta()
		}
	})
	if err != nil || texts != "hi" || thinks != "plan" || sums != "short" {
		t.Fatalf("sse: %q %q %q err=%v", texts, thinks, sums, err)
	}
}

func TestCookieParse(t *testing.T) {
	s, c := ParseCookieText("sessionKey=abc; cf_clearance=xyz")
	if s != "abc" || c != "xyz" {
		t.Fatalf("parse: %q %q", s, c)
	}
	s, _ = ParseCookieText("rawvalue")
	if s != "rawvalue" {
		t.Fatal("raw cookie")
	}
	if MaskProxy("socks5h://user:pass@127.0.0.1:1080") != "socks5h://127.0.0.1:1080" {
		t.Fatal("proxy mask leaks credentials")
	}
	if !ValidProxy("socks5h://127.0.0.1:1080") || ValidProxy("ftp://x") {
		t.Fatal("proxy validation")
	}
}

func TestUsageParseScales(t *testing.T) {
	// Fraction scale: every window <= 1.
	w := ParseUsage(map[string]any{
		"five_hour": map[string]any{"utilization": 0.42, "resets_at": "2026-12-21T19:40:00Z"},
		"seven_day": map[string]any{"utilization": 0.31},
		"junk":      "x",
	})
	if len(w) != 2 || w[0].Name != "five_hour" || w[0].Percent != 42 || w[1].Percent != 31 {
		t.Fatalf("usage: %+v", w)
	}
	// Percent scale: any window > 1 puts the whole response on
	// the 0..100 scale (C-07; per-value scaling was non-monotonic).
	w = ParseUsage(map[string]any{
		"five_hour": map[string]any{"utilization": 42.0},
		"seven_day": map[string]any{"utilization": 31.0},
	})
	if len(w) != 2 || w[0].Percent != 42 || w[1].Percent != 31 {
		t.Fatalf("usage percent scale: %+v", w)
	}
}
