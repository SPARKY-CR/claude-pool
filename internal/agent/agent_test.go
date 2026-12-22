package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSensitiveDenylist(t *testing.T) {
	for _, p := range []string{".env", ".env.local", "key.pem", "id_rsa", ".git/config", "credentials.json", "a/secret.txt"} {
		if !Sensitive(p) {
			t.Fatalf("should be sensitive: %s", p)
		}
	}
	if Sensitive("main.go") {
		t.Fatal("main.go flagged")
	}
}

func TestEditPreviewApplyAndDiff(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\ntwo\n"), 0o644)
	act := Action{Action: "edit", Path: "a.txt", Old: "two", New: "three"}
	diff, err := PreviewEdit(root, act)
	if err != nil || !strings.Contains(diff, "-two") || !strings.Contains(diff, "+three") {
		t.Fatalf("diff: %s err=%v", diff, err)
	}
	// preview must not write (approval gating happens in caller)
	b, _ := os.ReadFile(filepath.Join(root, "a.txt"))
	if string(b) != "one\ntwo\n" {
		t.Fatal("preview wrote file")
	}
	if _, err := ApplyEdit(root, act); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(root, "a.txt"))
	if string(b) != "one\nthree\n" {
		t.Fatalf("apply failed: %q", b)
	}
	if _, err := ApplyEdit(root, Action{Action: "write", Path: "../escape.txt", Content: "x"}); err == nil {
		t.Fatal("path escape allowed")
	}
	if _, err := ReadFile(root, ".env"); err == nil {
		t.Fatal("sensitive read allowed")
	}
}

func TestParseActionsAndRun(t *testing.T) {
	reply := "text\n```tool\n{\"action\":\"run\",\"command\":\"echo hi\"}\n```\n"
	acts := ParseActions(reply)
	if len(acts) != 1 || acts[0].Command != "echo hi" {
		t.Fatalf("parse: %+v", acts)
	}
	out := RunCommand(t.TempDir(), "echo hello", 5*time.Second)
	if !strings.Contains(out, "hello") {
		t.Fatalf("run: %q", out)
	}
}
