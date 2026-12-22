package commands

import (
	"strings"
	"testing"

	"claude/internal/backup"
)

func TestBackupSummary(t *testing.T) {
	p := backup.Payload{Accounts: []backup.Account{{Name: "test2"}, {Name: "test"}}}
	out := backupSummary("/tmp/claude-backup.json", p, 1234, false)
	for _, want := range []string{"Backup ready", "/tmp/claude-backup.json", "2 (test, test2)", "1234 bytes", "cat /tmp/claude-backup.json", "claude restore /tmp/claude-backup.json", "passphrase required"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	stdout := backupSummary("", p, 99, true)
	if !strings.Contains(stdout, "claude restore --stdin") || !strings.Contains(stdout, "copy the whole line") {
		t.Fatalf("bad stdout summary:\n%s", stdout)
	}
}

func TestRestoreSummary(t *testing.T) {
	out := restoreSummary([]string{"test", "test2"}, []string{"old"}, "merge")
	for _, want := range []string{"Restore done", "merge", "2 (test, test2)", "Skipped", "claude accounts"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}
