package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"claude/internal/commands"
	"claude/internal/gateway"
	"claude/internal/sidecar"
	"claude/internal/transport"
)

// version is stamped at build time: -X main.version=<tag>
var version = "dev"

func main() {
	args := os.Args[1:]
	var account, cookieFile, proxy, style string
	var host, port, apiKey, impersonate string
	serve := false
	var rest []string
	setup := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "setup", "--setup":
			setup = true
		case "serve", "--serve":
			serve = true
		case "--host":
			if i+1 < len(args) {
				i++
				host = args[i]
			}
		case "--port":
			if i+1 < len(args) {
				i++
				port = args[i]
			}
		case "--impersonate":
			if i+1 < len(args) {
				i++
				impersonate = args[i]
			}
		case "--api-key":
			if i+1 < len(args) {
				i++
				apiKey = args[i]
			}
		case "--account":
			if i+1 < len(args) {
				i++
				account = args[i]
			}
		case "--cookie-file":
			if i+1 < len(args) {
				i++
				cookieFile = args[i]
			}
		case "--proxy":
			if i+1 < len(args) {
				i++
				proxy = args[i]
			}
		case "--style":
			if i+1 < len(args) {
				i++
				style = args[i]
			}
		case "--version", "version":
			fmt.Println("claude-pool", version)
			return
		case "--help", "-h":
			fmt.Print(commands.Help())
			return
		default:
			if strings.HasPrefix(args[i], "--account=") {
				account = strings.TrimPrefix(args[i], "--account=")
			} else if strings.HasPrefix(args[i], "--proxy=") {
				proxy = strings.TrimPrefix(args[i], "--proxy=")
			} else if strings.HasPrefix(args[i], "--style=") {
				style = strings.TrimPrefix(args[i], "--style=")
			} else if strings.HasPrefix(args[i], "--host=") {
				host = strings.TrimPrefix(args[i], "--host=")
			} else if strings.HasPrefix(args[i], "--port=") {
				port = strings.TrimPrefix(args[i], "--port=")
			} else if strings.HasPrefix(args[i], "--impersonate=") {
				impersonate = strings.TrimPrefix(args[i], "--impersonate=")
			} else if strings.HasPrefix(args[i], "--api-key=") {
				apiKey = strings.TrimPrefix(args[i], "--api-key=")
			} else {
				rest = append(rest, args[i])
			}
		}
	}
	if impersonate != "" {
		// One switch for chat, setup and serve: transport resolves
		// the sidecar from the environment.
		os.Setenv("CLAUDE_IMPERSONATE_URL", impersonate)
	}
	if len(rest) > 0 && rest[0] == "update" {
		if err := commands.Update(version, rest[1:]); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	if len(rest) > 0 && (rest[0] == "help" || rest[0] == "--help") {
		fmt.Print(commands.Help())
		return
	}
	if len(rest) > 0 && rest[0] == "backup" {
		if err := commands.Backup(rest[1:]); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	if len(rest) > 0 && rest[0] == "restore" {
		if err := commands.Restore(rest[1:], proxy); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	// Auto-start the fingerprint sidecar when installed, so no
	// second terminal is needed; a plain note says how to enable
	// it when python3/curl_cffi are missing. Skipped with a proxy
	// (the proxy is the egress then) and for update/backup/logs.
	needsNet := serve || setup || len(rest) == 0 ||
		(len(rest) > 0 && (rest[0] == "accounts" || rest[0] == "health"))
	if needsNet && transport.ResolveProxy(proxy) == "" {
		if _, note, stop := sidecar.Ensure(); note != "" {
			fmt.Fprintln(os.Stderr, note)
			defer stop()
		} else {
			defer stop()
		}
	}
	if len(rest) > 0 && (rest[0] == "accounts" || rest[0] == "health") {
		if err := commands.AccountsHealth(rest[1:], account, proxy); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	if len(rest) > 0 && rest[0] == "limits" {
		if err := commands.Limits(); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	if len(rest) > 0 && rest[0] == "logs" {
		tail, follow := 100, false
		args := rest[1:]
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == "--follow" || args[i] == "-f":
				follow = true
			case args[i] == "--tail" && i+1 < len(args):
				i++
				tail, _ = strconv.Atoi(args[i])
			case strings.HasPrefix(args[i], "--tail="):
				tail, _ = strconv.Atoi(strings.TrimPrefix(args[i], "--tail="))
			default:
				fmt.Fprintf(os.Stderr, "usage: %s logs [--tail N] [--follow]\nNext: %s --help\n", os.Args[0], os.Args[0])
				os.Exit(2)
			}
		}
		if err := commands.Logs(tail, follow); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	if serve {
		if err := gateway.Serve(host, port, apiKey, proxy); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	if setup {
		if err := commands.Setup(account, proxy); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
		return
	}
	app := commands.New(account, cookieFile, proxy, style)
	// project mode auto-detect: git repo or common project markers
	if _, err := os.Stat(".git"); err == nil {
		app.Project = true
	}
	var err error
	if len(rest) > 0 {
		err = app.OneShot(strings.Join(rest, " "))
	} else {
		err = app.Run()
	}
	if err != nil {
		os.Exit(1)
	}
}
