package agent

// Regression tests for audit C-32 (edit read/apply gaps), C-33
// (truncated reads inviting clobbering writes) and the RETHINK
// layer-3 agent-safety items (scrubbed env, credential-store
// references in run commands).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestEditAmbiguousOldRefused(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.txt")
	if err := os.WriteFile(path, []byte("x = 1\nx = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	act := Action{Action: "edit", Path: "a.txt", Old: "x = 1", New: "x = 2"}
	if _, err := PreviewEdit(root, act); err == nil ||
		!strings.Contains(err.Error(), "matches 2 places") {
		t.Fatalf("ambiguous edit preview err = %v", err)
	}
	if _, err := ApplyEdit(root, act); err == nil {
		t.Fatal("ambiguous edit applied")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "x = 1\nx = 1\n" {
		t.Fatalf("file changed: %q", b)
	}
	// Control: unique old still edits.
	act.Old = "x = 1\nx = 1"
	if _, err := ApplyEdit(root, act); err != nil {
		t.Fatal(err)
	}
}

func TestPlanApplyRefusesChangedFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.txt")
	if err := os.WriteFile(path, []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := PlanEdit(root, Action{Action: "edit", Path: "a.txt", Old: "hello", New: "bye"})
	if err != nil {
		t.Fatal(err)
	}
	// File changes while the user is deciding: the approved diff
	// no longer describes reality, so Apply must refuse.
	if err := os.WriteFile(path, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(); err == nil || !strings.Contains(err.Error(), "changed since the preview") {
		t.Fatalf("apply err = %v", err)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "hello world\n" {
		t.Fatalf("file clobbered: %q", b)
	}
}

func TestPlanApplyAtomicPreservesMode(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "run.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil { // WriteFile is umask-masked
		t.Fatal(err)
	}
	plan, err := PlanEdit(root, Action{Action: "edit", Path: "run.sh", Old: "echo hi", New: "echo bye"})
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v err=%v, want 0755 preserved", st.Mode(), err)
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".claude-edit-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestWriteToLargeFileRefusedAndReadMarksTruncation(t *testing.T) {
	root := t.TempDir()
	big := strings.Repeat("م", MaxFileBytes) // 2 bytes each: > cap, cuts mid-rune if naive
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	content, err := ReadFile(root, "big.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(content) {
		t.Fatal("truncated read is not valid UTF-8")
	}
	if !strings.Contains(content, "truncated") || !strings.Contains(content, "do NOT rewrite") {
		t.Fatalf("truncation not marked clearly: ...%q", content[len(content)-160:])
	}
	if _, err := PreviewEdit(root, Action{Action: "write", Path: "big.txt", Content: "small"}); err == nil ||
		!strings.Contains(err.Error(), "write refused") {
		t.Fatalf("write to large file err = %v", err)
	}
	// Control: edit with a unique snippet still works on it.
	if _, err := PreviewEdit(root, Action{Action: "edit", Path: "big.txt", Old: big[:100], New: "x"}); err != nil {
		// big[:100] repeats, so ambiguity refusal is also correct;
		// anything else is a failure.
		if !strings.Contains(err.Error(), "matches") {
			t.Fatalf("edit on large file err = %v", err)
		}
	}
}

func TestRunCommandScrubsCredentialEnv(t *testing.T) {
	t.Setenv("CLAUDE_SESSION_KEY", "fake-session-value")
	t.Setenv("MY_API_TOKEN", "fake-token-value")
	t.Setenv("ANTHROPIC_API_KEY", "fake-key-value")
	t.Setenv("KEEP_ME_PLEASE", "visible")
	out := RunCommand(t.TempDir(),
		`echo "s=[$CLAUDE_SESSION_KEY] t=[$MY_API_TOKEN] k=[$ANTHROPIC_API_KEY] keep=[$KEEP_ME_PLEASE]"`,
		10*time.Second)
	for _, leaked := range []string{"fake-session-value", "fake-token-value", "fake-key-value"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("credential env leaked to command: %q", out)
		}
	}
	if !strings.Contains(out, "keep=[visible]") {
		t.Fatalf("ordinary env dropped too: %q", out)
	}
}

func TestRunCommandRefusesCredentialStorePaths(t *testing.T) {
	for _, cmd := range []string{
		"cat ~/.claude_session_key_main",
		"cat $HOME/.ssh/id_rsa",
		"cp ~/.aws/credentials /tmp/x",
	} {
		out := RunCommand(t.TempDir(), cmd, 10*time.Second)
		if !strings.Contains(out, "refused") {
			t.Fatalf("command %q not refused: %q", cmd, out)
		}
	}
	// Control: ordinary command runs.
	if out := RunCommand(t.TempDir(), "echo ok", 10*time.Second); !strings.Contains(out, "ok") {
		t.Fatalf("ordinary command blocked: %q", out)
	}
}
