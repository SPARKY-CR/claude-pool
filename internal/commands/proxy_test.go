package commands

import (
	"testing"

	"claude/internal/transport"
)

func TestProxyCommandGlobalAndOverride(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_PROXY", "")
	if err := ProxyCommand([]string{"socks5h://127.0.0.1:1080"}, ""); err != nil {
		t.Fatal(err)
	}
	if transport.GlobalProxy() != "socks5h://127.0.0.1:1080" {
		t.Fatalf("global not set: %q", transport.GlobalProxy())
	}
	if err := ProxyCommand([]string{"--account", "a", "off"}, ""); err != nil {
		t.Fatal(err)
	}
	if transport.ResolveAccountProxy("a", "") != "" || transport.ResolveAccountProxy("b", "") == "" {
		t.Fatal("override off must affect only account a")
	}
	if err := ProxyCommand([]string{"--account=a", "clear"}, ""); err != nil {
		t.Fatal(err)
	}
	if transport.ResolveAccountProxy("a", "") != "socks5h://127.0.0.1:1080" {
		t.Fatal("clear must return account to global")
	}
	if err := ProxyCommand([]string{"ftp://bad"}, ""); err == nil {
		t.Fatal("bad global proxy accepted")
	}
	if err := ProxyCommand([]string{"off"}, ""); err != nil {
		t.Fatal(err)
	}
	if transport.GlobalProxy() != "" {
		t.Fatal("global off failed")
	}
	if err := ProxyCommand(nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := ProxyCommand([]string{"a", "b"}, ""); err == nil {
		t.Fatal("extra args accepted")
	}
}
