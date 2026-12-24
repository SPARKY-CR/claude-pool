package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// M2: U+2028/U+2029 and zero-width/invisible format chars are
// escaped for display; Persian ZWNJ/ZWJ and ordinary text pass.
func TestSanitizeDisplayInvisibleRunes(t *testing.T) {
	in := "a\u2028b\u2029c\u200bd\u2060e\u180ef\u00adg\u061ch"
	out := SanitizeDisplay(in)
	for _, r := range []rune{'\u2028', '\u2029', '\u200b', '\u2060', '\u180e', '\u00ad', '\u061c'} {
		if strings.ContainsRune(out, r) {
			t.Fatalf("invisible rune %U leaked: %q", r, out)
		}
	}
	for _, want := range []string{`\u2028`, `\u2029`, `\u200b`, `\u2060`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing visible escape %s in %q", want, out)
		}
	}
	plain := "می‌خواهم کتاب را بخوانم 👨‍👩‍👧 plain"
	if SanitizeDisplay(plain) != plain {
		t.Fatalf("Persian/ZWNJ/ZWJ changed: %q", SanitizeDisplay(plain))
	}
}

// M2: glob/quote/$HOME spellings of credential stores are refused
// before a command runs; ordinary commands still run.
func TestSensitiveCommandGlobBypasses(t *testing.T) {
	blocked := []string{
		"cat ~/.claude_s*",
		"cat ~/.claude_*",
		"cat $HOME/.claude_s?ssion*",
		"cat ${HOME}/.claude_api*",
		`cat ~/.claude_''session_key_main`,
		"cat ~/.e*",
		"cat .env*",
		"cat ~/.s*/id_*",
		"head *.pem",
		"cat ~/id_r*",
	}
	for _, cmd := range blocked {
		if out := RunCommand(t.TempDir(), cmd, 5*time.Second); !strings.Contains(out, "[refused:") {
			t.Errorf("glob bypass not refused: %q -> %q", cmd, out)
		}
	}
	allowed := []string{
		"echo hello-claude-pool",
		"ls *.go",
		"echo $MY_API_TOKEN-is-empty",
		"cat README.md",
	}
	for _, cmd := range allowed {
		if marker := sensitiveCommandRef(cmd); marker != "" {
			t.Errorf("ordinary command blocked (%s): %q", marker, cmd)
		}
	}
}

// M2: command output sent to the model is redacted and
// control-escaped, while ordinary output survives.
func TestRunCommandOutputSanitizedForModel(t *testing.T) {
	out := RunCommand(t.TempDir(),
		`printf 'api_key=fakevalue123 \033[31mred\033[0m ok\n'`, 5*time.Second)
	if strings.Contains(out, "fakevalue123") || strings.Contains(out, "\x1b") {
		t.Fatalf("command output leaked secret/escape: %q", out)
	}
	if !strings.Contains(out, "[redacted]") || !strings.Contains(out, "ok") {
		t.Fatalf("sanitized output lost ordinary text: %q", out)
	}
}

// L4: @file/model reads refuse gitignored files and sensitive
// symlink targets; ordinary and negated files still read, and the
// tree hides ignored/sensitive-symlink entries.
func TestReadFileGitignoreAndSymlink(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "local.txt\n*.log\nbuild/\n!important.log\n")
	write("local.txt", "local")
	write("debug.log", "log")
	write("important.log", "important")
	write("build/out.txt", "out")
	write("main.go", "package main")
	write(".claude_session_key_main", "fake")
	if err := os.Symlink(".claude_session_key_main",
		filepath.Join(root, "innocent.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("main.go", filepath.Join(root, "link.go")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"local.txt", "debug.log", "build/out.txt", "innocent.txt"} {
		if _, err := ReadFile(root, rel); err == nil {
			t.Errorf("ReadFile(%s) allowed, want refused", rel)
		}
	}
	for _, rel := range []string{"main.go", "important.log", "link.go", ".gitignore"} {
		if _, err := ReadFile(root, rel); err != nil {
			t.Errorf("ReadFile(%s) refused: %v", rel, err)
		}
	}
	tree := Tree(root, 100)
	for _, banned := range []string{"local.txt", "debug.log", "innocent.txt", "build/"} {
		if strings.Contains(tree, banned) {
			t.Errorf("tree leaks %s: %q", banned, tree)
		}
	}
	if !strings.Contains(tree, "main.go") || !strings.Contains(tree, "important.log") {
		t.Errorf("tree lost ordinary files: %q", tree)
	}
}
