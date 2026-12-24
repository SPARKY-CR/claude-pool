package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// M2: terminal escapes in untrusted display text are shown, not run.
func TestSanitizeDisplayEscapesTerminalControls(t *testing.T) {
	in := "ok \x1b[31mred\x1b[0m \x1b]8;;https://example.invalid\x07link\x1b]8;;\x07\rOVERWRITE\x00\x9b\u202eevil\u2066x"
	out := SanitizeDisplay(in)
	for _, bad := range []string{"\x1b", "\r", "\x00", "\x07", "\u009b", "\u202e", "\u2066"} {
		if strings.Contains(out, bad) {
			t.Fatalf("control %q survived: %q", bad, out)
		}
	}
	for _, want := range []string{`\x1b[31m`, `\rOVERWRITE`, `\u202e`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing visible escape %q in %q", want, out)
		}
	}
	// Ordinary text, Persian, ZWNJ, newline and tab pass through.
	plain := "سلام\u200cدنیا\n\tline2"
	if SanitizeDisplay(plain) != plain {
		t.Fatalf("plain text changed: %q", SanitizeDisplay(plain))
	}
	// Diff (the approval surface) is sanitized too.
	d := Diff("a\x1b[2J.txt", "x\x1b[31m\n", "y\rhidden\n")
	if strings.Contains(d, "\x1b") || strings.Contains(d, "\r") {
		t.Fatalf("diff not sanitized: %q", d)
	}
}

// L4: expanded sensitive-file denylist.
func TestSensitiveExpanded(t *testing.T) {
	for _, p := range []string{
		".env.production", "prod.env", ".pypirc", ".pgpass", ".vault-token",
		"kubeconfig", ".kube/config", ".docker/config.json", "auth.json",
		"service-account.json", "firebase-adminsdk-abc.json",
		"key.jks", "cert.p12", "vpn.ovpn", "db.kdbx", "id_ecdsa", "id_dsa",
		"terraform.tfstate", "terraform.tfstate.backup", "vars.tfvars",
		".config/gcloud/credentials.db", ".config/gh/hosts.yml",
		".azure/accessTokens.json", "cookies.sqlite", "logins.json",
		"access_token.txt", "my_api_key.txt", "passwords.txt",
		".SSH/id_rsa", `.aws\credentials`, ".claude_session_key_main",
		"sub/.gnupg/private-keys-v1.d/key.key",
	} {
		if !Sensitive(p) {
			t.Errorf("should be sensitive: %s", p)
		}
	}
	for _, p := range []string{"main.go", "tokenizer.go", "password.go", "id_rsa.pub", "README.md", "config.json", "hosts.yml"} {
		if Sensitive(p) {
			t.Errorf("false positive: %s", p)
		}
	}
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".ssh"), 0o755)
	os.WriteFile(filepath.Join(root, ".ssh", "id_rsa"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644)
	tree := Tree(root, 100)
	if strings.Contains(tree, ".ssh") || !strings.Contains(tree, "main.go") {
		t.Fatalf("tree leaks sensitive dir: %q", tree)
	}
}

// C-09: a write whose content contains code fences still parses.
func TestParseActionsFenceInContent(t *testing.T) {
	reply := "I'll write the README.\n```tool\n" +
		`{"action":"write","path":"README.md","content":"# T\n` + "```" + `sh\nmake\n` + "```" + `\n"}` +
		"\n```\nDone."
	acts := ParseActions(reply)
	if len(acts) != 1 || acts[0].Action != "write" || !strings.Contains(acts[0].Content, "```sh") {
		t.Fatalf("fence-in-content dropped: %+v", acts)
	}
	// Multiple blocks, and a malformed block does not lose the rest.
	reply = "```tool\n{bad json}\n```\n```tool\n{\"action\":\"run\",\"command\":\"echo ```tool hi\"}\n```\n" +
		"```tool\n{\"action\":\"done\"}\n```"
	acts = ParseActions(reply)
	if len(acts) != 2 || acts[0].Command != "echo ```tool hi" || acts[1].Action != "done" {
		t.Fatalf("multi/malformed parse: %+v", acts)
	}
}

// C-10: edit with empty old is rejected, file unchanged.
func TestEmptyOldEditRejected(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "main.go")
	os.WriteFile(p, []byte("package main\n"), 0o644)
	if _, err := PreviewEdit(root, Action{Action: "edit", Path: "main.go", Old: "", New: "X\n"}); err == nil {
		t.Fatal("preview accepted empty old")
	}
	if _, err := ApplyEdit(root, Action{Action: "edit", Path: "main.go", Old: "", New: "X\n"}); err == nil {
		t.Fatal("apply accepted empty old")
	}
	b, _ := os.ReadFile(p)
	if string(b) != "package main\n" {
		t.Fatalf("file changed: %q", b)
	}
	if _, err := ApplyEdit(root, Action{Action: "edit", Path: "missing.go", Old: "x", New: "y"}); err == nil {
		t.Fatal("edit of missing file accepted")
	}
}

// C-01: timeout kills the whole process group promptly.
func TestRunCommandTimeoutKillsProcessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh process-group test is unix-only")
	}
	root := t.TempDir()
	marker := filepath.Join(root, "grandchild-ran")
	start := time.Now()
	out := RunCommand(root, "(sleep 1; touch "+marker+") & sleep 4; echo x", 300*time.Millisecond)
	if el := time.Since(start); el > 2500*time.Millisecond {
		t.Fatalf("timeout not enforced: elapsed %v out %q", el, out)
	}
	if !strings.Contains(out, "[timed out]") {
		t.Fatalf("missing timed-out marker: %q", out)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("grandchild survived the timeout kill")
	}
}
