package backup

import (
	"os"
	"strings"
	"testing"

	"claude/internal/config"
	"claude/internal/transport"
)

func seedAccount(t *testing.T, name, email, session string) {
	t.Helper()
	if err := config.WritePrivate(transport.AccountFile(name), []byte(session)); err != nil {
		t.Fatal(err)
	}
	if email != "" {
		if err := config.Set("account_email_"+name, email); err != nil {
			t.Fatal(err)
		}
	}
}

func readAccount(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(transport.AccountFile(name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// C-06: merge restore never overwrites a different account that
// happens to share the backup account's name.
func TestMergeRestoreKeepsDifferentAccount(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	seedAccount(t, "main", "y@example.com", "fake-session-yyy")
	p := Payload{Version: 1, Accounts: []Account{{Name: "main", Email: "x@example.com", Session: "fake-session-xxx"}}}
	saved, _, err := Apply(p, "merge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0] == "main" {
		t.Fatalf("restored account not renamed: %v", saved)
	}
	if got := readAccount(t, "main"); got != "fake-session-yyy" {
		t.Fatalf("existing account overwritten: %q", got)
	}
	if config.Get("account_email_main") != "y@example.com" {
		t.Fatal("existing email overwritten")
	}
	if got := readAccount(t, saved[0]); got != "fake-session-xxx" {
		t.Fatalf("restored cookie wrong: %q", got)
	}
	if config.Get("account_email_"+saved[0]) != "x@example.com" {
		t.Fatal("restored email not recorded")
	}
	if len(transport.ListAccounts()) != 2 {
		t.Fatalf("want 2 accounts, got %v", transport.ListAccounts())
	}
	// Restored cookie file stays private (0600).
	fi, _ := os.Stat(transport.AccountFile(saved[0]))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("perms: %v", fi.Mode())
	}
}

// Merge with an unknown-email local account also renames, and a
// backup account without email gets a _restored name.
func TestMergeRestoreUnknownAndNoEmail(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	seedAccount(t, "main", "", "fake-session-local")
	p := Payload{Version: 1, Accounts: []Account{{Name: "main", Session: "fake-session-backup"}}}
	saved, _, err := Apply(p, "merge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0] != "main_restored" {
		t.Fatalf("saved: %v", saved)
	}
	if readAccount(t, "main") != "fake-session-local" {
		t.Fatal("local account overwritten")
	}
}

// Same email = same account: updated in place, no duplicate.
func TestMergeRestoreSameEmailUpdatesInPlace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	seedAccount(t, "main", "x@example.com", "fake-session-old")
	p := Payload{Version: 1, Accounts: []Account{{Name: "other", Email: "x@example.com", Session: "fake-session-new"}}}
	saved, _, err := Apply(p, "merge", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0] != "main" || readAccount(t, "main") != "fake-session-new" {
		t.Fatalf("saved=%v cookie=%q", saved, readAccount(t, "main"))
	}
	if len(transport.ListAccounts()) != 1 {
		t.Fatalf("duplicate created: %v", transport.ListAccounts())
	}
}

// L6: project_mode is never collected or restored; Projects mode
// defaults off and needs explicit opt-in on each device.
func TestProjectModeNotInBackup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	seedAccount(t, "main", "x@example.com", "fake-session-xxx")
	if err := config.SetMany(map[string]string{"project_mode": "on", "pool": "on"}); err != nil {
		t.Fatal(err)
	}
	p, err := Collect()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Config["project_mode"]; ok {
		t.Fatalf("project_mode collected: %v", p.Config)
	}
	// A crafted/old backup carrying project_mode=on is stripped on
	// decrypt and ignored on apply.
	p.Config["project_mode"] = "on"
	data, err := Encrypt(p, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decrypt(data, "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Config["project_mode"]; ok {
		t.Fatal("project_mode survived decrypt")
	}
	if err := config.Set("project_mode", "off"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Apply(p, "merge", nil); err != nil {
		t.Fatal(err)
	}
	if config.Get("project_mode") != "off" {
		t.Fatal("apply turned project_mode on")
	}
	if !strings.Contains(config.Get("pool"), "on") {
		t.Fatal("harmless config no longer restored")
	}
}
