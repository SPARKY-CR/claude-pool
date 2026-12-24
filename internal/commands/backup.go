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
	return backupWithIO(args, os.Stdout, os.Stderr, nil)
}

// backupWithIO is Backup with injectable streams/passphrase reader
// for tests. In --stdout mode stdout carries ONLY the base64 line
// (so `claude backup --stdout > file` stays restorable): the
// banner, step lines, passphrase prompts and summary all go to
// stderr / the terminal.
func backupWithIO(args []string, stdoutW, stderrW io.Writer, readPass func(prompt string) string) error {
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
	human := stdoutW
	if stdout {
		human = stderrW
	}
	if readPass == nil {
		readPass = func(prompt string) string { return backupPassphrase(stdout, prompt) }
	}
	printBannerTo(human, "Claude backup", "Encrypted account backup.")
	fmt.Fprintf(human, "[1/2] Accounts: %s\n", disp(strings.Join(accountNames(p), ", ")))
	fmt.Fprintln(human, "      Choose a passphrase (at least 8 characters). It is hidden while you type.")
	pass := readPass("      Passphrase: ")
	again := readPass("      Repeat passphrase: ")
	if pass != again {
		return fmt.Errorf("passphrases do not match; nothing written")
	}
	fmt.Fprintln(human, "[2/2] Encrypting backup...")
	data, err := backup.Encrypt(p, pass)
	if err != nil {
		return err
	}
	if stdout {
		fmt.Fprintln(stdoutW, base64.StdEncoding.EncodeToString(data))
		fmt.Fprint(stderrW, backupSummary("", p, len(data), true))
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
	fmt.Fprint(stdoutW, backupSummary(abs, p, len(data), false))
	return nil
}

// backupPassphrase reads a hidden passphrase. In --stdout mode the
// prompt must not land in the redirected stdout, so it goes to
// /dev/tty when available, else stderr with input from stdin.
func backupPassphrase(stdoutMode bool, prompt string) string {
	if !stdoutMode {
		return term.ReadHidden(prompt)
	}
	if tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
		defer tty.Close()
		return term.ReadHiddenFrom(tty, prompt)
	}
	fmt.Fprint(os.Stderr, prompt)
	line, _ := term.SharedReader().ReadString('\n')
	fmt.Fprintln(os.Stderr)
	return strings.TrimRight(line, "\r\n")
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
	if !completeBackup(data) {
		return fmt.Errorf("that is not a claude backup; paste the whole backup line and retry: %s restore --stdin", SelfCmd())
	}
	pass := readPassphrase(stdin)
	p, err := backup.Decrypt(data, pass)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Backup opened: %d account(s) (%s).\n", len(p.Accounts), disp(strings.Join(accountNames(p), ", ")))
	existing := transport.ListAccounts()
	if mode == "" {
		if len(existing) == 0 {
			mode = "merge"
			fmt.Fprintln(os.Stderr, "[3/4] No existing accounts; restoring as merge.")
		} else {
			ans := readChoice(stdin, fmt.Sprintf("[3/4] Existing accounts on this device: %s.\n      merge   = keep them and add the backup accounts\n      replace = remove existing accounts not in the backup\n      Choice [merge]: ", strings.Join(existing, ", ")))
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
	chosen, skippedNames, err := chooseRestorable(p, proxy, validate, stdin)
	if err != nil {
		return err
	}
	if len(chosen) == 0 {
		fmt.Print(restoreSummary(nil, skippedNames, mode))
		return fmt.Errorf("nothing restored; accounts were not saved")
	}
	sub := p
	sub.Accounts = chosen
	// Cancelled accounts keep their same-name local account in
	// replace mode: "save nothing for these" is not "delete".
	saved, _, err := backup.ApplyKeeping(sub, mode, nil, skippedNames)
	fmt.Print(restoreSummary(saved, skippedNames, mode))
	return err
}

// checkAccount validates one account read-only and reports plainly.
func checkAccount(a backup.Account, proxy string) error {
	fmt.Fprintf(os.Stderr, "      checking %s... ", a.Name)
	client, err := transport.New(transport.CookieHeader(a.Session, a.Clearance), transport.ResolveProxy(proxy))
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var orgs []transport.Org
		orgs, err = client.Organizations(ctx)
		if err == nil && len(orgs) == 0 {
			err = fmt.Errorf("no account found for this cookie")
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed (%s)\n", plainReason(err))
		return err
	}
	fmt.Fprintln(os.Stderr, "ok")
	return nil
}

func plainReason(err error) string {
	m := strings.ToLower(err.Error())
	switch {
	case strings.Contains(m, "cloudflare") || strings.Contains(m, "403"):
		return "Cloudflare blocked this connection"
	case strings.Contains(m, "401") || strings.Contains(m, "invalid"):
		return "cookie looks invalid or expired"
	case strings.Contains(m, "timeout") || strings.Contains(m, "deadline"):
		return "connection timed out"
	default:
		return err.Error()
	}
}

// chooseRestorable checks accounts; on failure the user decides:
// save anyway, retry through a proxy, retry via the sidecar, cancel.
// A blocked check never silently discards a good backup.
func chooseRestorable(p backup.Payload, proxy string, validate, stdin bool) (chosen []backup.Account, skipped []string, err error) {
	if !validate {
		fmt.Fprintln(os.Stderr, "[4/4] Skipping account check (--no-validate). Accounts will be saved as-is.")
		return p.Accounts, nil, nil
	}
	fmt.Fprintln(os.Stderr, "[4/4] Checking each account (read-only, no chat quota)...")
	pending := p.Accounts
	for {
		var failed []backup.Account
		for _, a := range pending {
			if checkAccount(a, proxy) != nil {
				failed = append(failed, a)
			} else {
				chosen = append(chosen, a)
			}
		}
		if len(failed) == 0 {
			return chosen, skipped, nil
		}
		names := make([]string, len(failed))
		for i, a := range failed {
			names[i] = a.Name
		}
		fmt.Fprintf(os.Stderr, "\n%d account(s) could not be checked: %s\n", len(failed), strings.Join(names, ", "))
		fmt.Fprintln(os.Stderr, "This often means Cloudflare blocked this connection, not a bad cookie.")
		fmt.Fprintln(os.Stderr, "  s = save anyway (recommended if this backup worked before)")
		fmt.Fprintln(os.Stderr, "  p = retry check through a proxy")
		fmt.Fprintln(os.Stderr, "  i = retry check through the sidecar (impersonate)")
		fmt.Fprintln(os.Stderr, "  c = cancel, save nothing for these accounts")
		ans := strings.ToLower(strings.TrimSpace(readChoice(stdin, "Choice [s]: ")))
		switch ans {
		case "", "s", "save":
			return append(chosen, failed...), skipped, nil
		case "p", "proxy":
			proxy = strings.TrimSpace(readChoice(stdin, "Proxy (socks5h://host:port or http://host:port): "))
			if !transport.ValidProxy(proxy) {
				fmt.Fprintln(os.Stderr, "Bad proxy address; try again.")
				pending = failed
				// re-ask without rechecking: loop with invalid marker
				chosen, skipped, err = chooseRestorableRetry(failed, chosen, skipped, proxy, stdin)
				return chosen, skipped, err
			}
			pending = failed
		case "i", "impersonate", "sidecar":
			url := strings.TrimSpace(readChoice(stdin, "Sidecar URL [http://127.0.0.1:8790]: "))
			if url == "" {
				url = "http://127.0.0.1:8790"
			}
			os.Setenv("CLAUDE_IMPERSONATE_URL", url)
			pending = failed
		case "c", "cancel":
			for _, a := range failed {
				skipped = append(skipped, a.Name)
			}
			return chosen, skipped, nil
		default:
			fmt.Fprintln(os.Stderr, "Unknown choice; type s, p, i or c.")
			pending = failed
			// avoid recheck loop on typo: ask again via retry helper
			return chooseRestorableRetry(failed, chosen, skipped, proxy, stdin)
		}
	}
}

func chooseRestorableRetry(failed, chosen []backup.Account, skipped []string, proxy string, stdin bool) ([]backup.Account, []string, error) {
	// Re-enter the choice loop by checking once more only when a
	// route changed; for a typo/bad proxy this rechecks quickly and
	// re-offers the same choices instead of discarding anything.
	p := backup.Payload{Accounts: failed}
	more, skip, err := chooseRestorable(p, proxy, true, stdin)
	return append(chosen, more...), append(skipped, skip...), err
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
		fmt.Fprintf(&b, "File      : %s\n", disp(file))
	}
	fmt.Fprintf(&b, "Accounts  : %d (%s)\n", len(names), disp(strings.Join(names, ", ")))
	fmt.Fprintf(&b, "Size      : %d bytes\n", size)
	b.WriteString("Encrypted : yes - passphrase required to restore\n")
	if stdout {
		fmt.Fprintf(&b, "Restore   : %s restore --stdin\n", SelfCmd())
		b.WriteString("Note      : paste the printed line, then enter the passphrase. Keep both private.\n")
	} else {
		fmt.Fprintf(&b, "Copy      : cat %s\n", disp(file))
		fmt.Fprintf(&b, "Restore   : %s restore %s\n", SelfCmd(), disp(file))
		b.WriteString("Note      : keep the file and passphrase private; without the passphrase it cannot be restored.\n")
	}
	return b.String()
}

func restoreSummary(saved, skipped []string, mode string) string {
	var b strings.Builder
	b.WriteString("\nRestore done\n")
	b.WriteString("------------\n")
	fmt.Fprintf(&b, "Mode      : %s\n", disp(mode))
	fmt.Fprintf(&b, "Restored  : %d", len(saved))
	if len(saved) > 0 {
		fmt.Fprintf(&b, " (%s)", disp(strings.Join(saved, ", ")))
	}
	b.WriteString("\n")
	if len(skipped) > 0 {
		fmt.Fprintf(&b, "Skipped   : %d (%s) - not saved\n", len(skipped), disp(strings.Join(skipped, ", ")))
	}
	b.WriteString("Note      : cookies are stored plaintext in private (0600) files on this device;\n")
	b.WriteString("            anyone with access to this user account can use them. Keep the\n")
	b.WriteString("            device encrypted and the backup passphrase private.\n")
	fmt.Fprintf(&b, "Check     : %s accounts\n", SelfCmd())
	fmt.Fprintf(&b, "Chat      : %s\n", SelfCmd())
	return b.String()
}
