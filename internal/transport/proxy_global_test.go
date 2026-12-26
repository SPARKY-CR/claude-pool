package transport

import "testing"

// Happy path: one global proxy serves every account; a
// per-account override wins for that account only; explicit
// --proxy wins over both; "off" override forces direct.
func TestGlobalProxyAndAccountOverride(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_PROXY", "")
	if err := SaveProxy("socks5h://127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	for _, acct := range []string{"a", "b", ""} {
		if got := ResolveAccountProxy(acct, ""); got != "socks5h://127.0.0.1:1080" {
			t.Fatalf("account %q global = %q", acct, got)
		}
	}
	if err := SaveAccountProxy("a", "http://127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	if got := ResolveAccountProxy("a", ""); got != "http://127.0.0.1:8080" {
		t.Fatalf("override = %q", got)
	}
	if got := ResolveAccountProxy("b", ""); got != "socks5h://127.0.0.1:1080" {
		t.Fatalf("other account must keep global, got %q", got)
	}
	if got := ResolveAccountProxy("a", "socks5h://127.0.0.1:9999"); got != "socks5h://127.0.0.1:9999" {
		t.Fatalf("explicit flag must win, got %q", got)
	}
	if err := SaveAccountProxy("a", "off"); err != nil {
		t.Fatal(err)
	}
	if got := ResolveAccountProxy("a", ""); got != "" {
		t.Fatalf("off override must go direct, got %q", got)
	}
	if err := SaveAccountProxy("a", ""); err != nil {
		t.Fatal(err)
	}
	if got := ResolveAccountProxy("a", ""); got != "socks5h://127.0.0.1:1080" {
		t.Fatalf("cleared override must return to global, got %q", got)
	}
	if err := SaveProxy("off"); err != nil {
		t.Fatal(err)
	}
	if got := ResolveAccountProxy("b", ""); got != "" {
		t.Fatalf("global off = %q", got)
	}
}

// Adversarial: bad override values are rejected on save and a
// corrupt saved override never egresses somewhere unintended.
func TestAccountProxyRejectsBadValues(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_PROXY", "")
	for _, bad := range []string{"ftp://x:21", "://", "127.0.0.1:1080", "socks5h://"} {
		if err := SaveAccountProxy("a", bad); err == nil {
			t.Fatalf("bad proxy %q accepted", bad)
		}
	}
	if err := SaveAccountProxy("", "socks5h://127.0.0.1:1080"); err == nil {
		t.Fatal("empty account accepted")
	}
}
