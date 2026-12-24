package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// L4: /attach checks the symlink target and .gitignore, not just
// the name the user typed; ordinary files still attach.
func TestReadAttachFileSymlinkAndGitignore(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) string {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return full
	}
	write(".gitignore", "local.txt\n")
	write("local.txt", "local")
	write(".claude_session_key_main", "fake")
	write("notes.txt", "hello")
	if err := os.Symlink(".claude_session_key_main",
		filepath.Join(root, "innocent.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes.txt", filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"innocent.txt", "local.txt", ".claude_session_key_main"} {
		if _, err := readAttachFile(root, filepath.Join(root, arg)); err == nil {
			t.Errorf("attach %s allowed, want refused", arg)
		}
	}
	for _, arg := range []string{"notes.txt", "link.txt"} {
		b, err := readAttachFile(root, filepath.Join(root, arg))
		if err != nil || !strings.Contains(string(b), "hello") {
			t.Errorf("attach %s: %q %v", arg, b, err)
		}
	}
}
