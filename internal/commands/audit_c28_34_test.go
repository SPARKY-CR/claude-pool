package commands

// Regression tests for audit C-28 (misleading "all rate-limited"),
// C-29 (/export overwrite + ~), C-30 (setup --account overwrite)
// and C-34 (update verification).

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/config"
	"claude/internal/session"
	"claude/internal/transport"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = old
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestPrintAllLimitedDistinguishesCauses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"aaa", "bbb"} {
		if err := config.WritePrivate(transport.AccountFile(name), []byte("fake-"+name)); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{pool: &accounts.Pool{}}

	// Both invalid, none limited: must not claim rate-limit.
	accounts.MarkHealth("aaa", accounts.HealthInvalid, "", "", time.Now())
	accounts.MarkHealth("bbb", accounts.HealthInvalid, "", "", time.Now())
	out := captureStdout(t, func() { a.printAllLimited(nil) })
	if strings.Contains(out, "rate-limited") || !strings.Contains(out, "cookie was rejected") {
		t.Fatalf("invalid-only message: %q", out)
	}

	// Both merely tried this turn.
	accounts.ClearHealth("aaa")
	accounts.ClearHealth("bbb")
	out = captureStdout(t, func() {
		a.printAllLimited(map[string]bool{"aaa": true, "bbb": true})
	})
	if strings.Contains(out, "All accounts are rate-limited") ||
		!strings.Contains(out, "already tried") {
		t.Fatalf("tried-only message: %q", out)
	}

	// Control: genuinely limited says so, with the reset.
	accounts.MarkLimited("aaa", time.Now().Add(time.Hour).Unix())
	accounts.MarkLimited("bbb", time.Now().Add(2*time.Hour).Unix())
	out = captureStdout(t, func() { a.printAllLimited(nil) })
	if !strings.Contains(out, "All accounts are rate-limited") ||
		!strings.Contains(out, "Earliest reset") {
		t.Fatalf("limited message: %q", out)
	}
}

func TestExportRefusesOverwriteAndExpandsTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	a := &App{trans: &session.Transcript{Pairs: []session.Pair{{User: "hi", Reply: "hello"}}}}
	out := captureStdout(t, func() { a.cmdExport("~/chat.md") })
	saved := filepath.Join(home, "chat.md")
	b, err := os.ReadFile(saved)
	if err != nil || !strings.Contains(string(b), "hello") {
		t.Fatalf("~/chat.md not written under HOME: err=%v out=%q", err, out)
	}
	if _, err := os.Stat(filepath.Join(".", "~")); err == nil {
		t.Fatal("literal ~ directory created")
	}
	// Second export to the same path refuses, file untouched.
	out = captureStdout(t, func() { a.cmdExport("~/chat.md") })
	if !strings.Contains(out, "already exists") {
		t.Fatalf("overwrite not refused: %q", out)
	}
	b2, _ := os.ReadFile(saved)
	if string(b2) != string(b) {
		t.Fatal("existing export was overwritten")
	}
}

func TestResolveSetupNameExplicitConflictKeepsExisting(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := writeTestAccount("main", "old-session"); err != nil {
		t.Fatal(err)
	}
	setTestEmail("main", "alice@example.com")
	// Explicit --account main with a DIFFERENT account's cookie:
	// the existing account must not be overwritten (C-30).
	name, updated := resolveSetupName("main", "bob@example.com", "org-9", "bob-session", "")
	if name == "main" || updated {
		t.Fatalf("explicit conflict = %q updated=%v, want suffixed new name", name, updated)
	}
	// Control: same email updates in place.
	name, updated = resolveSetupName("main", "alice@example.com", "org-1", "new-session", "")
	if name != "main" || !updated {
		t.Fatalf("same account = %q updated=%v", name, updated)
	}
	// Control: fresh explicit name is used as-is.
	name, updated = resolveSetupName("fresh", "carol@example.com", "org-3", "carol-session", "")
	if name != "fresh" || updated {
		t.Fatalf("fresh explicit = %q updated=%v", name, updated)
	}
}

func TestVersionMatches(t *testing.T) {
	if !versionMatches("claude-pool v1.2.3", "v1.2.3") {
		t.Fatal("exact version must match")
	}
	if versionMatches("claude-pool v1.2.2", "v1.2.3") {
		t.Fatal("older binary must not pass as updated")
	}
	if versionMatches("claude-pool dev", "v1.2.3") {
		t.Fatal("dev build must not pass")
	}
	if versionMatches("", "v1.2.3") {
		t.Fatal("empty output must not pass")
	}
}
