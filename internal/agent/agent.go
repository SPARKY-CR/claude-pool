// Package agent: project mode tools. Every write/run is gated by
// approval; sensitive files are never read or sent.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"claude/internal/redact"
)

var sensitiveNames = map[string]bool{
	".env": true, "credentials": true, "id_rsa": true, "id_ed25519": true,
	".netrc": true, ".npmrc": true, ".envrc": true, ".git-credentials": true,
	".pypirc": true, ".dockercfg": true, ".pgpass": true, ".my.cnf": true,
	".boto": true, ".s3cfg": true, ".vault-token": true, ".terraformrc": true,
	"kubeconfig": true, ".kubeconfig": true, "auth.json": true,
	"cookies.sqlite": true, "key4.db": true, "logins.json": true,
	"login data": true, "cookies": true, "web data": true,
	".yarnrc": true, ".yarnrc.yml": true,
	"terraform.tfstate": true, ".htpasswd": true, "shadow": true,
}

// sensitiveDirs are never listed, read or written, at any depth.
// Comparison is case-insensitive and separator-normalised, so
// ".SSH\\id_rsa" and ".Aws/credentials" are caught too.
var sensitiveDirs = map[string]bool{
	".git": true, ".ssh": true, ".aws": true, ".gnupg": true,
	".kube": true, ".docker": true, ".azure": true, ".password-store": true,
	"keyrings": true, "gcloud": true,
}

// isPrivateKeyName matches SSH private key file names (not .pub).
func isPrivateKeyName(base string) bool {
	if strings.HasSuffix(base, ".pub") {
		return false
	}
	for _, pre := range []string{"id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", "id_xmss"} {
		if base == pre || strings.HasPrefix(base, pre+"_") || strings.HasPrefix(base, pre+"-") || strings.HasPrefix(base, pre+".") {
			return true
		}
	}
	return false
}

func Sensitive(path string) bool {
	norm := strings.ReplaceAll(path, "\\", "/")
	parts := strings.Split(norm, "/")
	for i, part := range parts {
		lp := strings.ToLower(part)
		if sensitiveDirs[lp] {
			return true
		}
		// Credential stores nested under a config dir.
		if lp == "gh" && i > 0 && strings.ToLower(parts[i-1]) == ".config" {
			return true
		}
		if lp == "gcloud" || lp == "google-cloud-sdk" {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(norm))
	if sensitiveNames[base] || strings.HasPrefix(base, ".env") ||
		strings.HasSuffix(base, ".env") || strings.HasPrefix(base, ".claude_") ||
		strings.HasPrefix(base, ".claude-") || strings.Contains(base, "claude-backup") ||
		isPrivateKeyName(base) || strings.HasSuffix(base, ".envrc") ||
		strings.HasPrefix(base, "service-account") ||
		strings.HasPrefix(base, "service_account") ||
		strings.Contains(base, "firebase-adminsdk") ||
		strings.HasSuffix(base, ".tfstate") || strings.Contains(base, ".tfstate.") ||
		strings.HasSuffix(base, ".tfvars") {
		return true
	}
	for _, suf := range []string{".pem", ".key", ".p12", ".pfx", ".keystore",
		".jks", ".ppk", ".kdbx", ".ovpn", ".keytab", ".p8", ".der"} {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	for _, sub := range []string{"secret", "credential", "sessionkey",
		"session_key", "access_token", "refresh_token", "api_key",
		"apikey", "private_key", "privatekey", "_token.", "-token.",
		"passwords.", "passwd."} {
		if strings.Contains(base, sub) {
			return true
		}
	}
	return false
}

// SanitizeDisplay makes untrusted text (model output, tool
// commands/paths/diffs, command output, server-provided titles)
// safe to print: ANSI/OSC escape sequences, CR overwrites, other
// C0/C1 controls and bidi overrides are shown as visible escapes
// instead of being executed by the terminal. Newlines and tabs
// pass through; ordinary text (including Persian and ZWNJ) is
// unchanged. This is display-only: callers keep the raw value for
// execution/storage and print the sanitized form for approval, so
// what the user approves is what they actually see.
func SanitizeDisplay(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r':
			b.WriteString(`\r`)
		case r == 0x1b:
			b.WriteString(`\x1b`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r >= 0x80 && r <= 0x9f:
			fmt.Fprintf(&b, `\u%04x`, r)
		case r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 ||
			r == 0x200e || r == 0x200f || r == 0xfeff ||
			// Line/paragraph separators and zero-width/invisible
			// format characters can hide or reflow approved text
			// (M2). ZWNJ (200c) and ZWJ (200d) stay: Persian text
			// and emoji sequences need them and they cannot hide
			// a whole token the way ZWSP/word-joiner can.
			r == 0x2028 || r == 0x2029 || r == 0x200b ||
			r == 0x2060 || r == 0x180e || r == 0x00ad || r == 0x061c:
			fmt.Fprintf(&b, `\u%04x`, r)
		case r == utf8.RuneError:
			b.WriteString(`\ufffd`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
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
			if Sensitive(rel) || Gitignored(root, rel, true) {
				return filepath.SkipDir
			}
			lines = append(lines, rel+"/")
			if strings.Count(rel, string(os.PathSeparator)) >= 3 {
				return filepath.SkipDir
			}
			return nil
		}
		if Sensitive(rel) || Gitignored(root, rel, false) {
			return nil
		}
		// A symlink with an innocent name must not advertise a
		// sensitive target (ReadFile would refuse it anyway).
		if d.Type()&os.ModeSymlink != 0 {
			if target, err := filepath.EvalSymlinks(path); err == nil &&
				(Sensitive(target) || Gitignored(root, rel, false)) {
				return nil
			}
		}
		lines = append(lines, rel)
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
	if Gitignored(root, rel, false) {
		return "", fmt.Errorf("refused: gitignored file %s (kept out of version control; not sent to the model)", rel)
	}
	cleanFull, err := contained(root, rel)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(cleanFull); err != nil {
		return "", err
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("refused: not a regular file %s", rel)
	}
	b, err := os.ReadFile(cleanFull)
	if err != nil {
		return "", err
	}
	if len(b) > MaxFileBytes {
		// Cut on a rune boundary and say plainly how much was
		// withheld, so the model does not "write" the whole file
		// back from a partial view and clobber the rest (C-33).
		cut := MaxFileBytes
		for cut > 0 && !utf8.RuneStart(b[cut]) {
			cut--
		}
		return string(b[:cut]) + fmt.Sprintf(
			"\n[... truncated: showing first %d of %d bytes; do NOT rewrite this file from this partial view, use edit with a unique old snippet ...]",
			cut, len(b)), nil
	}
	return string(b), nil
}

// Diff is a small unified diff (LCS on lines).
func Diff(path, oldText, newText string) string {
	a := strings.Split(oldText, "\n")
	b := strings.Split(newText, "\n")
	// LCS table (capped)
	if len(a) > 2000 || len(b) > 2000 {
		return fmt.Sprintf("--- a/%s\n+++ b/%s\n(file too large for inline diff)\n", SanitizeDisplay(path), SanitizeDisplay(path))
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
	sb.WriteString("--- a/" + SanitizeDisplay(path) + "\n+++ b/" + SanitizeDisplay(path) + "\n")
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			sb.WriteString(" " + SanitizeDisplay(a[i]) + "\n")
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			sb.WriteString("-" + SanitizeDisplay(a[i]) + "\n")
			i++
		default:
			sb.WriteString("+" + SanitizeDisplay(b[j]) + "\n")
			j++
		}
	}
	for ; i < len(a); i++ {
		sb.WriteString("-" + SanitizeDisplay(a[i]) + "\n")
	}
	for ; j < len(b); j++ {
		sb.WriteString("+" + SanitizeDisplay(b[j]) + "\n")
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

// ParseActions extracts ```tool blocks. The JSON object is decoded
// with json.Decoder rather than a fence regex, so a write whose
// content itself contains ``` (any Markdown file) still parses:
// the decoder stops at the end of the JSON value, and scanning
// resumes after it. Malformed blocks are skipped, not fatal.
func ParseActions(reply string) []Action {
	var out []Action
	rest := reply
	for {
		i := strings.Index(rest, "```tool")
		if i < 0 {
			return out
		}
		rest = rest[i+len("```tool"):]
		// Skip to the end of the opening fence line, unless the
		// JSON starts on the same line as the fence.
		trimmed := strings.TrimLeft(rest, " \t")
		if !strings.HasPrefix(trimmed, "{") {
			if j := strings.IndexByte(rest, '\n'); j >= 0 {
				rest = rest[j+1:]
			} else {
				return out
			}
		} else {
			rest = trimmed
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(rest)))
		var a Action
		if err := dec.Decode(&a); err != nil {
			continue
		}
		rest = rest[dec.InputOffset():]
		if a.Action != "" {
			out = append(out, a)
		}
	}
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

// editResult computes the post-edit text. An edit with empty Old
// is rejected: strings.Contains(x, "") is always true and Replace
// would silently prepend New. A file that exists but cannot be
// read is an error, never treated as empty (a following write
// would clobber it).
func editResult(root string, a Action) (full, oldText, newText string, err error) {
	if Sensitive(a.Path) {
		return "", "", "", fmt.Errorf("refused: sensitive file %s", a.Path)
	}
	full, err = contained(root, a.Path)
	if err != nil {
		return "", "", "", err
	}
	oldBytes, rerr := os.ReadFile(full)
	if rerr != nil && !os.IsNotExist(rerr) {
		return "", "", "", rerr
	}
	oldText = string(oldBytes)
	if a.Action == "write" {
		if len(oldBytes) > MaxFileBytes {
			// The model only ever saw the first MaxFileBytes of
			// this file; a full write from that partial view
			// would silently drop the rest (C-33).
			return "", "", "", fmt.Errorf("write refused: %s is %d bytes, larger than the %d-byte read limit; use edit with a unique old snippet instead", a.Path, len(oldBytes), MaxFileBytes)
		}
		return full, oldText, a.Content, nil
	}
	if a.Old == "" {
		return "", "", "", fmt.Errorf("edit with empty old refused for %s; use write to create or replace a file", a.Path)
	}
	if rerr != nil {
		return "", "", "", fmt.Errorf("edit target not found in %s", a.Path)
	}
	switch n := strings.Count(oldText, a.Old); {
	case n == 0:
		return "", "", "", fmt.Errorf("edit target not found in %s", a.Path)
	case n > 1:
		// First-match-only would edit a possibly wrong spot
		// silently (C-32); make the model disambiguate.
		return "", "", "", fmt.Errorf("edit target matches %d places in %s; include more surrounding context in old so it matches exactly once", n, a.Path)
	}
	return full, oldText, strings.Replace(oldText, a.Old, a.New, 1), nil
}

// EditPlan is one previewed edit/write. The caller shows Diff,
// gets approval, then Apply writes exactly the previewed result:
// if the file changed between preview and approval, Apply refuses
// instead of applying a diff the user never saw (C-32 TOCTOU).
type EditPlan struct {
	Path    string
	Diff    string
	full    string
	oldText string
	newText string
	existed bool
}

func PlanEdit(root string, a Action) (*EditPlan, error) {
	full, oldText, newText, err := editResult(root, a)
	if err != nil {
		return nil, err
	}
	_, statErr := os.Stat(full)
	return &EditPlan{
		Path: a.Path, Diff: Diff(a.Path, oldText, newText),
		full: full, oldText: oldText, newText: newText,
		existed: statErr == nil,
	}, nil
}

// Apply writes the previewed newText atomically (tmp + rename in
// the same directory, existing mode preserved), so a crash
// mid-write cannot truncate the file (C-32).
func (p *EditPlan) Apply() error {
	cur, err := os.ReadFile(p.full)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if p.existed && err != nil {
		return fmt.Errorf("%s disappeared since the preview; nothing written", p.Path)
	}
	if !p.existed && err == nil {
		return fmt.Errorf("%s was created since the preview; nothing written, preview again", p.Path)
	}
	if string(cur) != p.oldText {
		return fmt.Errorf("%s changed since the preview; nothing written, preview again", p.Path)
	}
	if err := os.MkdirAll(filepath.Dir(p.full), 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if st, err := os.Stat(p.full); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(p.full), ".claude-edit-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if _, err := tmp.WriteString(p.newText); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, p.full); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// ApplyEdit writes after caller approval. Returns diff shown.
// Prefer PlanEdit+Apply so the approved diff is the applied one.
func ApplyEdit(root string, a Action) (string, error) {
	plan, err := PlanEdit(root, a)
	if err != nil {
		return "", err
	}
	return plan.Diff, plan.Apply()
}

func PreviewEdit(root string, a Action) (string, error) {
	plan, err := PlanEdit(root, a)
	if err != nil {
		return "", err
	}
	return plan.Diff, nil
}

// scrubbedEnv is the environment for model-proposed commands:
// credential-bearing variables are dropped so an approved command
// cannot read the session cookie / API keys out of its own
// environment (RETHINK layer 3). Ordinary variables pass through.
func scrubbedEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		up := strings.ToUpper(key)
		if strings.HasPrefix(up, "CLAUDE_") || strings.HasPrefix(up, "ANTHROPIC_") ||
			strings.HasSuffix(up, "_TOKEN") || strings.HasSuffix(up, "_KEY") ||
			strings.HasSuffix(up, "_SECRET") || strings.HasSuffix(up, "_PASSWORD") ||
			up == "SESSIONKEY" || up == "CF_CLEARANCE" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// sensitiveCommandRef reports whether a command plainly references
// credential stores. Defence in depth only (a shell can spell a
// path many ways); the approval prompt remains the real gate.
// Quotes, backslash escapes and $HOME/${HOME}/~ spellings are
// normalised first, and glob spellings count: `cat ~/.claude_s*`
// reads the session cookie just as surely as the literal name
// (M2 denylist glob bypass).
func sensitiveCommandRef(command string) string {
	lower := strings.ToLower(command)
	lower = strings.NewReplacer(
		"${home}", "~", "$home", "~", "'", "", "\"", "", "\\", "",
	).Replace(lower)
	for _, marker := range []string{
		".claude_session", ".claude_api_key", ".claude_device",
		".claude_impersonate", ".ssh/", ".aws/credentials",
		".gnupg/", "id_rsa", "id_ed25519", ".netrc",
		".git-credentials", "cookies.sqlite", "logins.json",
	} {
		if strings.Contains(lower, marker) {
			return marker
		}
	}
	// Glob / partial spellings of the same stores, plus generic
	// credential file globs. A token must look like a path (start
	// or slash before the dot) so prose like "the .env file" in an
	// echo is still caught -- that is fine, approval is cheap --
	// while ordinary names (claude-pool, env.go) pass.
	for _, pat := range []string{
		".claude_*", ".claude-*", ".claude_s", ".claude_a",
		".claude_d", ".claude_i", ".ssh*", ".aws*", ".gnupg*",
		".env*", "*.pem", "*.key", "*.p12", "*.pfx", "id_*",
		"id-*", "credential*", "session_key*", "sessionkey*",
	} {
		if globRef(lower, pat) {
			return pat
		}
	}
	return ""
}

// sensitiveSamples are representative credential file names a
// command glob must not be able to expand to.
var sensitiveSamples = []string{
	".claude_session_key_main", ".claude_api_key",
	".claude_device_id", ".claude_impersonate_token",
	".env", ".env.local", "id_rsa", "id_ed25519", "credentials",
	".netrc", ".git-credentials", "key.pem", "key.key",
	".ssh", ".aws", ".gnupg", "cookies.sqlite", "logins.json",
	"session_key", "sessionkey",
}

// globRef reports whether any whitespace/path token in the
// normalised command matches the glob pattern pat (path.Match
// semantics on the token and on each slash-separated segment).
func globRef(command, pat string) bool {
	for _, tok := range strings.FieldsFunc(command, func(r rune) bool {
		return r == ' ' || r == '\t' || r == ';' || r == '|' ||
			r == '&' || r == '(' || r == ')' || r == '<' || r == '>'
	}) {
		tok = strings.Trim(tok, "`")
		for _, seg := range strings.Split(tok, "/") {
			if ok, _ := matchGlob(pat, seg); ok {
				return true
			}
			// Partial literal prefix of a sensitive name with a
			// glob tail: .claude_s* , .claude_s?ssion*, id_r*
			if strings.ContainsAny(seg, "*?[") {
				lit := seg[:strings.IndexAny(seg, "*?[")]
				if len(lit) >= 4 && strings.HasPrefix(pat, lit) {
					return true
				}
				// Reverse match: the token itself is a glob that
				// would expand to a sensitive name (.e* -> .env,
				// .s* -> .ssh, *.pem -> key.pem).
				if strings.Trim(seg, "*?[].") != "" || strings.HasPrefix(seg, ".") {
					for _, sample := range sensitiveSamples {
						if ok, _ := filepath.Match(seg, sample); ok {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func matchGlob(pat, name string) (bool, error) {
	// path.Match without importing path twice in this file's
	// header churn: filepath.Match is equivalent for one segment
	// on unix; on Windows the separator differs but segments here
	// are already slash-split.
	return filepath.Match(pat, name)
}

// SanitizeForModel makes command/git output safe to send to the
// model: credential-shaped values are redacted and terminal /
// invisible-format controls become visible escapes, so output
// cannot smuggle a secret or hidden instructions past the user
// who approved the command (M2).
func SanitizeForModel(s string) string {
	return redact.Text(SanitizeDisplay(s))
}

func RunCommand(root, command string, timeout time.Duration) string {
	if marker := sensitiveCommandRef(command); marker != "" {
		return "[refused: command references a credential store (" + marker + ")]"
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = root
	cmd.Env = scrubbedEnv(os.Environ())
	// Kill the whole process group on timeout, not just sh:
	// grandchildren (npm run dev, tail -f, ...) otherwise keep
	// the output pipe open and CombinedOutput hangs forever.
	prepareCommand(cmd)
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	s := SanitizeForModel(string(out))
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
		return strings.TrimSpace(SanitizeForModel(string(out))) + "\n[git: " + err.Error() + "]"
	}
	s := SanitizeForModel(string(out))
	if len(s) > 8192 {
		s = s[:8192] + "\n[... truncated ...]"
	}
	return s
}
