package commands

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"claude/internal/backup"
	"claude/internal/config"
	"claude/internal/term"
	"claude/internal/transport"
)

// Backup: claude backup [file] [--stdout]
// Restore: claude restore [file|--stdin] [--merge|--replace] [--no-validate]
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
		fmt.Fprintf(os.Stderr, "Encrypted backup of %d account(s) printed. Keep it private.\n", len(p.Accounts))
		return nil
	}
	if file == "" {
		file = "claude-backup-" + time.Now().Format("20060102-150405") + ".json"
	}
	if err := config.WritePrivate(file, data); err != nil {
		return err
	}
	fmt.Printf("Encrypted backup saved: %s (%d account(s), chmod 600)\n", file, len(p.Accounts))
	fmt.Println("Restore on Termux: claude restore " + file)
	return nil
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
		data, err = io.ReadAll(os.Stdin)
	} else {
		if file == "" {
			return fmt.Errorf("usage: claude restore <file> [--merge|--replace]")
		}
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return err
	}
	pass := readPassphrase(stdin)
	p, err := backup.Decrypt(data, pass)
	if err != nil {
		return err
	}
	existing := transport.ListAccounts()
	if mode == "" {
		if len(existing) == 0 {
			mode = "merge"
		} else {
			ed := &term.Editor{}
			ans, _ := ed.ReadLine(fmt.Sprintf("Existing accounts: %s. Merge or replace? [merge]: ", strings.Join(existing, ", ")))
			ans = strings.ToLower(strings.TrimSpace(ans))
			if ans == "replace" || ans == "r" {
				mode = "replace"
			} else {
				mode = "merge"
			}
		}
	}
	var validateFn func(backup.Account) error
	if validate {
		validateFn = func(a backup.Account) error {
			client, err := transport.New(transport.CookieHeader(a.Session, a.Clearance), transport.ResolveProxy(proxy))
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			orgs, err := client.Organizations(ctx)
			if err != nil {
				return err
			}
			if len(orgs) == 0 {
				return fmt.Errorf("no account found")
			}
			return nil
		}
	}
	saved, skipped, err := backup.Apply(p, mode, validateFn)
	if len(saved) > 0 {
		fmt.Printf("Restored %d account(s): %s\n", len(saved), strings.Join(saved, ", "))
	}
	if len(skipped) > 0 {
		fmt.Printf("Skipped (validation failed): %s\n", strings.Join(skipped, ", "))
	}
	return err
}

// readPassphrase: with --stdin the backup occupies stdin, so the
// passphrase is read from the terminal directly.
func readPassphrase(fromStdin bool) string {
	if !fromStdin {
		return term.ReadHidden("Backup passphrase (hidden): ")
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return term.ReadHidden("Backup passphrase (hidden): ")
	}
	defer tty.Close()
	fmt.Fprint(tty, "Backup passphrase (hidden): ")
	buf := make([]byte, 0, 128)
	one := make([]byte, 1)
	for {
		n, err := tty.Read(one)
		if err != nil || n == 0 || one[0] == '\n' {
			break
		}
		buf = append(buf, one[0])
	}
	fmt.Fprintln(tty)
	return strings.TrimRight(string(buf), "\r")
}
