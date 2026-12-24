package commands

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude/internal/backup"
	"claude/internal/config"
	"claude/internal/session"
	"claude/internal/transport"
)

// C-08: backup --stdout writes ONLY the base64 line to stdout;
// banner/prompts/summary go to stderr, and the result restores.
func TestBackupStdoutOnlyBase64(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := config.WritePrivate(transport.AccountFile("main"), []byte("fake-session-aaa")); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	prompts := 0
	readPass := func(prompt string) string {
		prompts++
		return "correct horse battery"
	}
	if err := backupWithIO([]string{"--stdout"}, &out, &errOut, readPass); err != nil {
		t.Fatal(err)
	}
	if prompts != 2 {
		t.Fatalf("passphrase prompts: %d", prompts)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 1 {
		t.Fatalf("stdout must be one base64 line, got %q", out.String())
	}
	if _, err := backup.Decrypt(out.Bytes(), "correct horse battery"); err != nil {
		t.Fatalf("stdout backup not restorable: %v", err)
	}
	for _, want := range []string{"Claude backup", "[1/2]", "[2/2]", "Backup ready"} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stderr missing %q:\n%s", want, errOut.String())
		}
		if strings.Contains(out.String(), want) {
			t.Fatalf("stdout contaminated with %q", want)
		}
	}
}

// C-04: usage state is replaced per account, never carried over.
func TestApplyUsageWindowsClearsStale(t *testing.T) {
	a := &App{}
	reset := time.Now().Add(3 * time.Hour).UTC().Format(time.RFC3339)
	a.applyUsageWindows([]transport.UsageWindow{{Name: "5h", Percent: 100, ResetsAt: reset}})
	if a.resetEpoch == 0 || a.usagePct == nil || *a.usagePct != 100 {
		t.Fatalf("first account state: epoch=%d pct=%v", a.resetEpoch, a.usagePct)
	}
	// Next account: low usage, no reset. Nothing stale may remain.
	a.applyUsageWindows([]transport.UsageWindow{{Name: "5h", Percent: 12}})
	if a.resetEpoch != 0 {
		t.Fatalf("stale resetEpoch carried across accounts: %d", a.resetEpoch)
	}
	if a.usagePct == nil || *a.usagePct != 12 {
		t.Fatalf("stale usagePct: %v", a.usagePct)
	}
	a.applyUsageWindows(nil)
	if a.resetEpoch != 0 || a.usagePct != nil {
		t.Fatal("empty windows must clear state")
	}
	// Switching accounts clears too.
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := config.WritePrivate(transport.AccountFile("second"), []byte("fake-session-bbb")); err != nil {
		t.Fatal(err)
	}
	a.applyUsageWindows([]transport.UsageWindow{{Name: "5h", Percent: 100, ResetsAt: reset}})
	if err := a.switchTo("second"); err != nil {
		t.Fatal(err)
	}
	if a.resetEpoch != 0 || a.usagePct != nil {
		t.Fatal("switchTo kept stale usage state")
	}
}

// C-05: a 429 resend keeps attachment + project context and adds
// the recap exactly once, however many switches follow.
func TestWithRecapOnceKeepsFullPrompt(t *testing.T) {
	a := &App{trans: &session.Transcript{Pairs: []session.Pair{{User: "hi", Reply: "hello"}}}}
	full := "PROJECT-CONTEXT\n\nAttached file notes.txt:\n```\nfile-body\n```\n\nquestion"
	applied := false
	once := a.withRecapOnce(full, &applied)
	for _, want := range []string{"PROJECT-CONTEXT", "file-body", "question", "recap"} {
		if !strings.Contains(once, want) {
			t.Fatalf("resend lost %q:\n%s", want, once)
		}
	}
	twice := a.withRecapOnce(once, &applied)
	if twice != once || strings.Count(twice, "recap") != 1 {
		t.Fatalf("recap duplicated:\n%s", twice)
	}
}

// C-13: a stopped (Ctrl+C) reply is an error sentinel, so Send's
// success path (transcript, MarkUsed, agentLoop) never runs on it.
func TestErrStoppedSentinel(t *testing.T) {
	if errStopped == nil || !errors.Is(errStopped, errStopped) {
		t.Fatal("errStopped sentinel broken")
	}
	var te *transport.Error
	if errors.As(errStopped, &te) {
		t.Fatal("errStopped must not look like a transport/429 error")
	}
}

// L6: project mode defaults off; only "/project on" enables it.
func TestProjectCommandDefaultOff(t *testing.T) {
	a := &App{Root: t.TempDir(), trans: &session.Transcript{}}
	if a.Project {
		t.Fatal("project mode must default off")
	}
	a.command("/project")
	if a.Project {
		t.Fatal("bare /project enabled project mode")
	}
	a.command("/project status")
	if a.Project {
		t.Fatal("/project <anything> enabled project mode")
	}
	a.command("/project on")
	if !a.Project {
		t.Fatal("/project on did not enable")
	}
	a.command("/project off")
	if a.Project {
		t.Fatal("/project off did not disable")
	}
}

// L3: a too-open cookie file is tightened to 0600 with a note;
// the storage warning names the plaintext/0600 reality.
func TestFixCookiePermsAndStorageNote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cookie")
	if err := os.WriteFile(path, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	note := fixCookiePerms(path)
	if note == "" {
		t.Fatal("expected a tightening note")
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("perms not tightened: %v", fi.Mode())
	}
	if fixCookiePerms(path) != "" {
		t.Fatal("already-private file must be silent")
	}
	for _, want := range []string{"plaintext", "0600"} {
		if !strings.Contains(cookieStorageNote, want) {
			t.Fatalf("storage note missing %q", want)
		}
	}
	if !strings.Contains(restoreSummary([]string{"main"}, nil, "merge"), "plaintext") {
		t.Fatal("restore summary missing plaintext-cookie note")
	}
}

// M2: display helper escapes terminal controls from any source.
func TestDispEscapes(t *testing.T) {
	out := disp("title\x1b[2J\rspoof\u202e")
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\r") || strings.Contains(out, "\u202e") {
		t.Fatalf("disp leaked controls: %q", out)
	}
	if msg := PlainError(errors.New("boom\x1b[31m")); strings.Contains(msg, "\x1b") {
		t.Fatalf("PlainError leaked escape: %q", msg)
	}
}
