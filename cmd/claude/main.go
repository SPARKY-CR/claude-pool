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
	var host, port, apiKey, impersonate, warp, warpProxy string
	serve := false
	var rest []string
	setup := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "setup", "--setup":
			setup = true
		case "serve", "--serve":
			serve = true
		case "--allow-remote":
			os.Setenv("CLAUDE_ALLOW_REMOTE", "1")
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
		case "--warp":
			if i+1 < len(args) {
				i++
				warp = args[i]
			}
		case "--warp-proxy":
			if i+1 < len(args) {
				i++
				warpProxy = args[i]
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
			} else if strings.HasPrefix(args[i], "--warp-proxy=") {
				warpProxy = strings.TrimPrefix(args[i], "--warp-proxy=")
			} else if strings.HasPrefix(args[i], "--warp=") {
				warp = strings.TrimPrefix(args[i], "--warp=")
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
	if warp != "" {
		warp = strings.ToLower(strings.TrimSpace(warp))
		if !transport.ValidWarpMode(warp) {
			fmt.Fprintln(os.Stderr, "Error: --warp must be off, on or auto.")
			fmt.Fprintln(os.Stderr, "Next: "+os.Args[0]+" serve --warp auto")
			os.Exit(2)
		}
		if warpProxy != "" && !transport.ValidProxy(warpProxy) {
			fmt.Fprintln(os.Stderr, "Error: bad --warp-proxy address. Use socks5h://127.0.0.1:40000.")
			os.Exit(2)
		}
		// Manual choice persists, so setup/serve/chat agree.
		os.Setenv("CLAUDE_WARP", warp)
		if warpProxy != "" {
			os.Setenv("CLAUDE_WARP_PROXY", warpProxy)
		}
		if err := transport.SaveWarp(warp, warpProxy); err != nil {
			fmt.Fprintln(os.Stderr, "warning: could not save WARP setting:", err)
		}
	} else if warpProxy != "" {
		if !transport.ValidProxy(warpProxy) {
			fmt.Fprintln(os.Stderr, "Error: bad --warp-proxy address. Use socks5h://127.0.0.1:40000.")
			os.Exit(2)
		}
		os.Setenv("CLAUDE_WARP_PROXY", warpProxy)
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
	if len(rest) > 0 && rest[0] == "proxy" {
		if err := commands.ProxyCommand(rest[1:], account); err != nil {
			fmt.Fprintln(os.Stderr, commands.PlainError(err))
			os.Exit(1)
		}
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
		warpMode, warpEndpoint := transport.ResolveWarp()
		if _, note, stop := sidecar.EnsureWarp(warpMode, warpEndpoint); note != "" {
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
