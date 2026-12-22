// Package agent: project mode tools. Every write/run is gated by
// approval; sensitive files are never read or sent.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var sensitiveNames = map[string]bool{
	".env": true, "credentials": true, "id_rsa": true, "id_ed25519": true,
	".netrc": true, ".npmrc": true,
}

func Sensitive(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	if sensitiveNames[base] || strings.HasPrefix(base, ".env.") || strings.HasPrefix(base, ".claude_") || base == ".envrc" || base == ".git-credentials" || strings.Contains(base, "claude-backup") {
		return true
	}
	for _, suf := range []string{".pem", ".key", ".p12", ".pfx", ".keystore"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	if strings.Contains(base, "secret") || strings.Contains(base, "credential") {
		return true
	}
	parts := strings.Split(filepath.ToSlash(path), "/")
	for _, p := range parts {
		if p == ".git" || p == ".ssh" || p == ".aws" || p == ".gnupg" {
			return true
		}
	}
	return false
}

func Tree(root string, maxEntries int) string {
	var lines []string
	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || len(lines) >= maxEntries {
			if len(lines) >= maxEntries {
				return filepath.SkipAll
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "__pycache__", ".idea":
				return filepath.SkipDir
			}
			lines = append(lines, rel+"/")
			if strings.Count(rel, string(os.PathSeparator)) >= 3 {
				return filepath.SkipDir
			}
			return nil
		}
		if !Sensitive(rel) {
			lines = append(lines, rel)
		}
		return nil
	})
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func contained(root, rel string) (string, error) {
	cleanRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		cleanRoot, _ = filepath.Abs(root)
	}
	full := filepath.Join(cleanRoot, rel)
	if resolved, err := filepath.EvalSymlinks(full); err == nil {
		full = resolved
	} else if parent, err := filepath.EvalSymlinks(filepath.Dir(full)); err == nil {
		full = filepath.Join(parent, filepath.Base(full))
	}
	if full != cleanRoot && !strings.HasPrefix(full, cleanRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("refused: path outside project")
	}
	if Sensitive(full) {
		return "", fmt.Errorf("refused: sensitive file %s", rel)
	}
	return full, nil
}

const MaxFileBytes = 32768

func ReadFile(root, rel string) (string, error) {
	if Sensitive(rel) {
		return "", fmt.Errorf("refused: sensitive file %s", rel)
	}
	cleanFull, err := contained(root, rel)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(cleanFull)
	if err != nil {
		return "", err
	}
	if len(b) > MaxFileBytes {
		return string(b[:MaxFileBytes]) + "\n[... truncated ...]", nil
	}
	return string(b), nil
}

// Diff is a small unified diff (LCS on lines).
func Diff(path, oldText, newText string) string {
	a := strings.Split(oldText, "\n")
	b := strings.Split(newText, "\n")
	// LCS table (capped)
	if len(a) > 2000 || len(b) > 2000 {
		return fmt.Sprintf("--- a/%s\n+++ b/%s\n(file too large for inline diff)\n", path, path)
	}
	dp := make([][]int, len(a)+1)
	for i := range dp {
		dp[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var sb strings.Builder
	sb.WriteString("--- a/" + path + "\n+++ b/" + path + "\n")
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			sb.WriteString(" " + a[i] + "\n")
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			sb.WriteString("-" + a[i] + "\n")
			i++
		default:
			sb.WriteString("+" + b[j] + "\n")
			j++
		}
	}
	for ; i < len(a); i++ {
		sb.WriteString("-" + a[i] + "\n")
	}
	for ; j < len(b); j++ {
		sb.WriteString("+" + b[j] + "\n")
	}
	return sb.String()
}

type Action struct {
	Action  string `json:"action"`
	Path    string `json:"path"`
	Old     string `json:"old"`
	New     string `json:"new"`
	Content string `json:"content"`
	Command string `json:"command"`
}

var toolBlockRe = regexp.MustCompile("(?s)```tool\\s*\n(.*?)```")

func ParseActions(reply string) []Action {
	var out []Action
	for _, m := range toolBlockRe.FindAllStringSubmatch(reply, -1) {
		var a Action
		if err := json.Unmarshal([]byte(strings.TrimSpace(m[1])), &a); err == nil && a.Action != "" {
			out = append(out, a)
		}
	}
	return out
}

const Protocol = `You are working inside a project folder through a terminal tool.
To act, output a fenced block exactly like:
` + "```tool" + `
{"action":"read","path":"relative/path"}
` + "```" + `
Actions: read (path), edit (path, old, new), write (path, content), run (command), done.
Rules: one action per block; edits and commands need user approval and may be refused;
never ask for .env, keys or credentials; keep edits small; after acting you will
receive the result and may continue. When finished, output {"action":"done"} and a summary.`

// ApplyEdit writes after caller approval. Returns diff shown.
func ApplyEdit(root string, a Action) (string, error) {
	if Sensitive(a.Path) {
		return "", fmt.Errorf("refused: sensitive file %s", a.Path)
	}
	cleanFull, err := contained(root, a.Path)
	if err != nil {
		return "", err
	}
	oldBytes, _ := os.ReadFile(cleanFull)
	oldText := string(oldBytes)
	var newText string
	if a.Action == "write" {
		newText = a.Content
	} else {
		if !strings.Contains(oldText, a.Old) {
			return "", fmt.Errorf("edit target not found in %s", a.Path)
		}
		newText = strings.Replace(oldText, a.Old, a.New, 1)
	}
	diff := Diff(a.Path, oldText, newText)
	if err := os.MkdirAll(filepath.Dir(cleanFull), 0o755); err != nil {
		return diff, err
	}
	return diff, os.WriteFile(cleanFull, []byte(newText), 0o644)
}

func PreviewEdit(root string, a Action) (string, error) {
	if Sensitive(a.Path) {
		return "", fmt.Errorf("refused: sensitive file %s", a.Path)
	}
	cleanFull, err := contained(root, a.Path)
	if err != nil {
		return "", err
	}
	oldBytes, _ := os.ReadFile(cleanFull)
	oldText := string(oldBytes)
	newText := a.Content
	if a.Action == "edit" {
		if !strings.Contains(oldText, a.Old) {
			return "", fmt.Errorf("edit target not found in %s", a.Path)
		}
		newText = strings.Replace(oldText, a.Old, a.New, 1)
	}
	return Diff(a.Path, oldText, newText), nil
}

func RunCommand(root, command string, timeout time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	s := string(out)
	const cap = 8192
	if len(s) > cap {
		s = s[:cap] + "\n[... output truncated ...]"
	}
	if ctx.Err() == context.DeadlineExceeded {
		s += "\n[timed out]"
	} else if err != nil {
		s += "\n[exit: " + err.Error() + "]"
	}
	return s
}

func Git(root string, args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)) + "\n[git: " + err.Error() + "]"
	}
	s := string(out)
	if len(s) > 8192 {
		s = s[:8192] + "\n[... truncated ...]"
	}
	return s
}
