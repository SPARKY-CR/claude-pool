package config

import (
	"os"
	"testing"
)

func TestConfigCompat(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// python-format file
	os.WriteFile(Path(), []byte("style=warm\nmodel=claude-x\npool=on\n"), 0o600)
	if Get("style") != "warm" || Get("model") != "claude-x" {
		t.Fatal("compat read failed")
	}
	if err := Set("style", "pro"); err != nil {
		t.Fatal(err)
	}
	if Get("style") != "pro" || Get("pool") != "on" {
		t.Fatal("set clobbered other keys")
	}
	info, _ := os.Stat(Path())
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config perms %v", info.Mode().Perm())
	}
}

func TestGatewayLogPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_GATEWAY_LOG", "")
	if got := GatewayLogPath(); got != home+"/.claude_gateway.log" {
		t.Fatalf("default log path %q", got)
	}
	t.Setenv("CLAUDE_GATEWAY_LOG", "off")
	if GatewayLogPath() != "" {
		t.Fatal("off should disable log file")
	}
	t.Setenv("CLAUDE_GATEWAY_LOG", "~/custom.log")
	if got := GatewayLogPath(); got != home+"/custom.log" {
		t.Fatalf("tilde log path %q", got)
	}
	if GatewayLogMaxBytes() != 5<<20 {
		t.Fatal("default log cap")
	}
}
