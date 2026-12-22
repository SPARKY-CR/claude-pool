package commands

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"claude/internal/backup"
	"claude/internal/config"
	"claude/internal/term"
	"claude/internal/transport"
)

// Backup: claude backup [file] [--stdout]
// Restore: claude restore [file|--stdin] [--merge|--replace] [--no-validate]
//
// Terminal UX pattern (numbered steps, never a silent wait): every
// interactive stage announces itself before reading, states how to
// finish it (Enter / Ctrl+D), and confirms receipt. A paste that is
// already complete (one-line base64 backup) proceeds on Enter alone;
// EOF is only a fallback for multi-line input.
func Backup(args []string) error {
	stdout := false
	file := ""
	for _, a := range args {
		switch {
		case a == "--stdout":
			stdout = true
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("usage: claude backup [file] [--stdout]")
		default:
			file = a
		}
	}
	p, err := backup.Collect()
	if err != nil {
		return err
	}
	pass := term.ReadHidden("Backup passphrase (hidden): ")
	again := term.ReadHidden("Repeat passphrase: ")
	if pass != again {
		return fmt.Errorf("passphrases do not match; nothing written")
	}
	data, err := backup.Encrypt(p, pass)
	if err != nil {
		return err
	}
	if stdout {
		fmt.Println(base64.StdEncoding.EncodeToString(data))
		fmt.Fprint(os.Stderr, backupSummary("", p, len(data), true))
		return nil
	}
	if file == "" {
		file = "claude-backup-" + time.Now().Format("20060102-150405") + ".json"
	}
	if err := config.WritePrivate(file, data); err != nil {
		return err
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		abs = file
	}
	fmt.Print(backupSummary(abs, p, len(data), false))
	return nil
}

// restoreIntro is shown before any reading so the user is never
// staring at a silent terminal.
func restoreIntro(stdin bool) string {
	var b strings.Builder
	b.WriteString("Restore accounts\n")
	b.WriteString("----------------\n")
	if stdin {
		b.WriteString("[1/4] Paste the backup text, then press Enter.\n")
		b.WriteString("      One-line backup: Enter is enough. Multi-line: finish with Ctrl+D\n")
		b.WriteString("      (Termux: tap CTRL, then D).\n")
		b.WriteString("> ")
	} else {
		b.WriteString("[1/4] Backup file read.\n")
	}
	return b.String()
}

// completeBackup reports whether pasted text already forms a whole
// backup (base64 line or JSON envelope), so Enter can finish step 1.
func completeBackup(data []byte) bool {
	trim := strings.TrimSpace(string(data))
	if trim == "" {
		return false
	}
	if !strings.HasPrefix(trim, "{") {
		raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(trim), ""))
		if err != nil {
			return false
		}
		trim = strings.TrimSpace(string(raw))
	}
	return strings.HasPrefix(trim, "{") && strings.Contains(trim, `"claude-backup-v1"`) && strings.HasSuffix(trim, "}")
}

// readBackupPaste reads until the paste is complete or EOF.
func readBackupPaste(r io.Reader) ([]byte, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var acc []byte
	for sc.Scan() {
		acc = append(acc, sc.Bytes()...)
		acc = append(acc, '\n')
		if completeBackup(acc) {
			return acc, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(acc))) == 0 {
		return nil, fmt.Errorf("no backup text received; nothing restored")
	}
	return acc, nil
}

func Restore(args []string, proxy string) error {
	stdin, mode, validate := false, "", true
	file := ""
	for _, a := range args {
		switch a {
		case "--stdin":
			stdin = true
		case "--merge":
			mode = "merge"
		case "--replace":
			mode = "replace"
		case "--no-validate":
			validate = false
		default:
			if strings.HasPrefix(a, "-") {
				return fmt.Errorf("usage: claude restore [file|--stdin] [--merge|--replace] [--no-validate]")
			}
			file = a
		}
	}
	var data []byte
	var err error
	if stdin {
		fmt.Fprint(os.Stderr, restoreIntro(true))
		data, err = readBackupPaste(os.Stdin)
		if err == nil {
			fmt.Fprintf(os.Stderr, "Backup received (%d chars).\n", len(strings.TrimSpace(string(data))))
		}
	} else {
		if file == "" {
			return fmt.Errorf("usage: claude restore <file> [--merge|--replace] or claude restore --stdin")
		}
		data, err = os.ReadFile(file)
		if err == nil {
			fmt.Fprint(os.Stderr, restoreIntro(false))
		}
	}
	if err != nil {
		return err
	}
	pass := readPassphrase(stdin)
	p, err := backup.Decrypt(data, pass)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Backup opened: %d account(s) (%s).\n", len(p.Accounts), strings.Join(accountNames(p), ", "))
	existing := transport.ListAccounts()
	if mode == "" {
		if len(existing) == 0 {
			mode = "merge"
			fmt.Fprintln(os.Stderr, "[3/4] No existing accounts; restoring as merge.")
		} else {
			ans := readChoice(stdin, fmt.Sprintf("[3/4] Existing accounts: %s.\n      Merge (keep them) or replace (remove others)? [merge]: ", strings.Join(existing, ", ")))
			ans = strings.ToLower(strings.TrimSpace(ans))
			if ans == "replace" || ans == "r" {
				mode = "replace"
			} else {
				mode = "merge"
			}
		}
	} else {
		fmt.Fprintf(os.Stderr, "[3/4] Mode: %s.\n", mode)
	}
	var validateFn func(backup.Account) error
	if validate {
		fmt.Fprintln(os.Stderr, "[4/4] Checking each account (read-only, no chat quota)...")
		validateFn = func(a backup.Account) error {
			fmt.Fprintf(os.Stderr, "      checking %s... ", a.Name)
			client, err := transport.New(transport.CookieHeader(a.Session, a.Clearance), transport.ResolveProxy(proxy))
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed")
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			orgs, err := client.Organizations(ctx)
			if err != nil {
				fmt.Fprintln(os.Stderr, "failed")
				return err
			}
			if len(orgs) == 0 {
				fmt.Fprintln(os.Stderr, "failed")
				return fmt.Errorf("no account found")
			}
			fmt.Fprintln(os.Stderr, "ok")
			return nil
		}
	} else {
		fmt.Fprintln(os.Stderr, "[4/4] Skipping account check (--no-validate).")
	}
	saved, skipped, err := backup.Apply(p, mode, validateFn)
	if len(saved) > 0 || len(skipped) > 0 {
		fmt.Print(restoreSummary(saved, skipped, mode))
	}
	return err
}

// readPassphrase: with --stdin the backup occupies stdin, so the
// passphrase is read hidden from the terminal directly.
func readPassphrase(fromStdin bool) string {
	prompt := "[2/4] Backup passphrase (hidden, then Enter): "
	if !fromStdin {
		return term.ReadHidden(prompt)
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return term.ReadHidden(prompt)
	}
	defer tty.Close()
	return term.ReadHiddenFrom(tty, prompt)
}

// readChoice reads the merge/replace answer from the terminal when
// stdin carried the backup paste.
func readChoice(fromStdin bool, prompt string) string {
	if !fromStdin {
		ed := &term.Editor{}
		ans, _ := ed.ReadLine(prompt)
		return ans
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		ed := &term.Editor{}
		ans, _ := ed.ReadLine(prompt)
		return ans
	}
	defer tty.Close()
	return term.ReadLineFrom(tty, prompt)
}

func accountNames(p backup.Payload) []string {
	names := make([]string, 0, len(p.Accounts))
	for _, a := range p.Accounts {
		names = append(names, a.Name)
	}
	sort.Strings(names)
	return names
}

func backupSummary(file string, p backup.Payload, size int, stdout bool) string {
	names := accountNames(p)
	var b strings.Builder
	b.WriteString("\nBackup ready\n")
	b.WriteString("------------\n")
	if stdout {
		b.WriteString("Output    : printed above (copy the whole line)\n")
	} else {
		fmt.Fprintf(&b, "File      : %s\n", file)
	}
	fmt.Fprintf(&b, "Accounts  : %d (%s)\n", len(names), strings.Join(names, ", "))
	fmt.Fprintf(&b, "Size      : %d bytes\n", size)
	b.WriteString("Encrypted : yes - passphrase required to restore\n")
	if stdout {
		b.WriteString("Restore   : claude restore --stdin\n")
		b.WriteString("Note      : paste the printed line, then enter the passphrase. Keep both private.\n")
	} else {
		fmt.Fprintf(&b, "Copy      : cat %s\n", file)
		fmt.Fprintf(&b, "Restore   : claude restore %s\n", file)
		b.WriteString("Note      : keep the file and passphrase private; without the passphrase it cannot be restored.\n")
	}
	return b.String()
}

func restoreSummary(saved, skipped []string, mode string) string {
	var b strings.Builder
	b.WriteString("\nRestore done\n")
	b.WriteString("------------\n")
	fmt.Fprintf(&b, "Mode      : %s\n", mode)
	fmt.Fprintf(&b, "Restored  : %d", len(saved))
	if len(saved) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(saved, ", "))
	}
	b.WriteString("\n")
	if len(skipped) > 0 {
		fmt.Fprintf(&b, "Skipped   : %d (%s) - validation failed\n", len(skipped), strings.Join(skipped, ", "))
	}
	b.WriteString("Check     : claude accounts\n")
	return b.String()
}
