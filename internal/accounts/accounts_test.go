package accounts

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"claude/internal/config"
)

func setupHome(t *testing.T, names ...string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, n := range names {
		os.WriteFile(filepath.Join(home, ".claude_session_key_"+n), []byte("fake"), 0o600)
	}
}

func TestPoolRotation(t *testing.T) {
	setupHome(t, "a", "b", "c")
	p := &Pool{}
	first := p.Pick(map[string]bool{})
	MarkUsed(first)
	second := p.Pick(map[string]bool{})
	if second == first {
		t.Fatalf("rotation stuck on %s", first)
	}
	MarkUsed(second)
	third := p.Pick(map[string]bool{})
	if third == first || third == second {
		t.Fatalf("expected third account, got %s", third)
	}
}

func TestPoolSkipsLimitedAndRejoins(t *testing.T) {
	setupHome(t, "a", "b")
	MarkLimited("a", time.Now().Add(time.Hour).Unix())
	p := &Pool{}
	if got := p.Pick(map[string]bool{}); got != "b" {
		t.Fatalf("limited not skipped: %s", got)
	}
	MarkLimited("a", time.Now().Add(-time.Minute).Unix())
	MarkUsed("b")
	if got := p.Pick(map[string]bool{}); got != "a" {
		t.Fatalf("did not rejoin after reset: %s", got)
	}
	if config.Get("limited_until_a") != "" {
		t.Fatal("limited flag not cleared")
	}
}

func TestPoolOrderAndAllLimited(t *testing.T) {
	setupHome(t, "a", "b")
	p := &Pool{OrderCfg: "b a"}
	if p.Order()[0] != "b" {
		t.Fatal("order not honored")
	}
	MarkLimited("a", time.Now().Add(2*time.Hour).Unix())
	MarkLimited("b", time.Now().Add(time.Hour).Unix())
	if got := p.Pick(map[string]bool{}); got != "" {
		t.Fatalf("all limited should pick none, got %s", got)
	}
	name, _ := p.EarliestReset()
	if name != "b" {
		t.Fatalf("earliest reset should be b, got %s", name)
	}
}
