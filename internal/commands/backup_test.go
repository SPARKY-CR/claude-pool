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

func TestRestoreIntro(t *testing.T) {
	out := restoreIntro(true)
	for _, want := range []string{"[1/4]", "Paste the backup text", "Enter", "Ctrl+D", "CTRL, then D"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestReadBackupPasteOneLine(t *testing.T) {
	// One-line base64 backup finishes on Enter; trailing input unread.
	raw := []byte(`{"magic":"claude-backup-v1","data":"x"}`)
	line := "eyJtYWdpYyI6ImNsYXVkZS1iYWNrdXAtdjEiLCJkYXRhIjoieCJ9"
	_ = raw
	data, err := readBackupPaste(strings.NewReader(line + "\nEXTRA\n"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "EXTRA") {
		t.Fatalf("read past complete paste: %s", data)
	}
	if !completeBackup(data) {
		t.Fatalf("not complete: %s", data)
	}
}

func TestReadBackupPasteMultilineEOF(t *testing.T) {
	data, err := readBackupPaste(strings.NewReader("{\n  \"magic\": \"claude-backup-v1\"\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !completeBackup(data) {
		t.Fatalf("not complete: %s", data)
	}
	if _, err := readBackupPaste(strings.NewReader("\n")); err == nil {
		t.Fatal("empty paste must error")
	}
}

func TestHelpRestoreStdin(t *testing.T) {
	for _, want := range []string{"claude restore --stdin", "lib/impersonate_proxy.py"} {
		if !strings.Contains(HelpText, want) {
			t.Fatalf("help missing %q", want)
		}
	}
}

func TestPlainErrorNextStep(t *testing.T) {
	out := PlainError(errString("no accounts saved; run setup first"))
	if !strings.Contains(out, "Next:") || !strings.Contains(out, "setup") {
		t.Fatalf("missing next step: %s", out)
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestNewerVersion(t *testing.T) {
	if !newerVersion("v1.1.0", "v1.0.0") || newerVersion("v1.0.0", "v1.0.0") || !newerVersion("v1.0.0", "dev") {
		t.Fatal("version compare wrong")
	}
}

func TestPlainReasonCloudflare(t *testing.T) {
	if plainReason(errString("403 cloudflare challenge")) != "Cloudflare blocked this connection" {
		t.Fatal("plain reason wrong")
	}
}
