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

// C-14: replace mode keeps the local account of a backup account
// that was skipped/cancelled, deletes only accounts not in the
// backup, and cleans the deleted accounts' config state.
func TestReplaceRestoreKeepsSkippedAndCleansConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	seedAccount(t, "main", "local@example.com", "fake-session-local-main")
	seedAccount(t, "old", "old@example.com", "fake-session-old")
	if err := config.SetMany(map[string]string{
		"limited_until_old": "9999999999", "health_status_old": "ok",
		"pool_seq_old": "7", "limited_until_main": "9999999999",
	}); err != nil {
		t.Fatal(err)
	}
	p := Payload{Version: 1, Accounts: []Account{
		{Name: "main", Email: "x@example.com", Session: "fake-session-backup-main"},
		{Name: "second", Email: "s@example.com", Session: "fake-session-second"},
	}}
	// "main" fails validation (the user-cancelled case reaches
	// Apply the same way via keepNames, tested below).
	saved, skipped, err := Apply(p, "replace", func(a Account) error {
		if a.Name == "main" {
			return os.ErrInvalid
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || len(skipped) != 1 {
		t.Fatalf("saved=%v skipped=%v", saved, skipped)
	}
	if got := readAccount(t, "main"); got != "fake-session-local-main" {
		t.Fatalf("skipped account's local copy deleted/overwritten: %q", got)
	}
	if config.Get("limited_until_main") == "" {
		t.Fatal("kept account's config state was cleaned")
	}
	if _, err := os.Stat(transport.AccountFile("old")); !os.IsNotExist(err) {
		t.Fatal("account not in backup survived replace")
	}
	for _, k := range []string{"account_email_old", "limited_until_old", "health_status_old", "pool_seq_old"} {
		if config.Get(k) != "" {
			t.Fatalf("stale config %s=%q after replace", k, config.Get(k))
		}
	}
}

// C-14 (cancelled at the prompt): ApplyKeeping with keepNames
// preserves the cancelled account's local copy.
func TestReplaceRestoreKeepsCancelledNames(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	seedAccount(t, "main", "local@example.com", "fake-session-local-main")
	seedAccount(t, "old", "old@example.com", "fake-session-old")
	p := Payload{Version: 1, Accounts: []Account{
		{Name: "second", Email: "s@example.com", Session: "fake-session-second"},
	}}
	if _, _, err := ApplyKeeping(p, "replace", nil, []string{"main"}); err != nil {
		t.Fatal(err)
	}
	if got := readAccount(t, "main"); got != "fake-session-local-main" {
		t.Fatalf("cancelled account's local copy lost: %q", got)
	}
	if _, err := os.Stat(transport.AccountFile("old")); !os.IsNotExist(err) {
		t.Fatal("unkept account survived replace")
	}
}

// C-14: a write failure midway must not delete anything —
// deletions happen only after every account is written.
func TestReplaceRestoreWriteFailureDeletesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	seedAccount(t, "old", "old@example.com", "fake-session-old")
	// Block the second account's file with a directory so its
	// atomic rename fails after the first account was written.
	if err := os.Mkdir(transport.AccountFile("blocked"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := Payload{Version: 1, Accounts: []Account{
		{Name: "second", Email: "s@example.com", Session: "fake-session-second"},
		{Name: "blocked", Email: "b@example.com", Session: "fake-session-blocked"},
	}}
	if _, _, err := Apply(p, "replace", nil); err == nil {
		t.Fatal("blocked write unexpectedly succeeded")
	}
	if got := readAccount(t, "old"); got != "fake-session-old" {
		t.Fatalf("local account deleted despite failed restore: %q", got)
	}
}
