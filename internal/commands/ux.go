package commands

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"claude/internal/agent"
	"claude/internal/config"
	"claude/internal/render"
	"claude/internal/sidecar"
	"claude/internal/term"
)

// SelfCmd is the exact command the user typed to run this binary
// ("./claude" inside the install folder, "claude" from PATH, or a
// full path). Every next-step hint uses it, so copy-paste always
// works from where the user actually is.
func SelfCmd() string {
	if len(os.Args) == 0 || os.Args[0] == "" {
		return "claude"
	}
	if strings.HasSuffix(os.Args[0], ".test") {
		return "claude"
	}
	return disp(os.Args[0])
}

// disp sanitizes untrusted text for terminal display (ANSI/OSC,
// CR overwrites, bidi overrides become visible escapes). Use it
// for anything from the model, the server, files or argv before
// printing; keep the raw value for execution/storage.
func disp(s string) string { return agent.SanitizeDisplay(s) }

// InstallDir is the folder holding this binary (update target).
func InstallDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Dir(exe)
}

// PlainError turns a raw error into one plain line plus the next
// step, instead of a bare technical message.
func PlainError(err error) string {
	if err == nil {
		return ""
	}
	msg := disp(err.Error())
	lower := strings.ToLower(msg)
	next := ""
	switch {
	case strings.Contains(lower, "no accounts") || strings.Contains(lower, "no cookie") ||
		strings.Contains(lower, "not found; run setup"):
		next = "Next: " + SelfCmd() + " setup   (add an account)"
	case strings.Contains(lower, "passphrase"):
		next = "Next: run the same command again and type the passphrase used for this backup."
	case strings.Contains(lower, "cloudflare"):
		next = "Next: retry with a proxy (" + SelfCmd() + " restore --proxy socks5h://host:port) or the sidecar (--impersonate http://127.0.0.1:8790)."
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "429"):
		next = "Next: wait for the reset shown by " + SelfCmd() + " limits, or add another account with " + SelfCmd() + " setup."
	case strings.Contains(lower, "usage:"):
		next = "Next: " + SelfCmd() + " --help"
	case strings.Contains(lower, "address already in use"):
		next = "Next: another gateway is already running; check " + SelfCmd() + " logs or use --port 8788."
	}
	if next == "" {
		return "Error: " + msg
	}
	return "Error: " + msg + "\n" + next
}

// Help returns HelpText with the exact invocation path substituted.
func Help() string {
	self := SelfCmd()
	if self == "claude" {
		return HelpText
	}
	return strings.ReplaceAll(HelpText, "claude ", self+" ")
}

// uiColor/uiPalette: every command screen shares chat's palette.
func uiColor() bool {
	return config.Get("theme") != "off" && os.Getenv("NO_COLOR") == "" && term.IsTTY(os.Stdout)
}
func uiPalette() render.Palette { return render.PaletteFor(config.Get("style"), uiColor()) }

// printBanner is the shared title block (same as chat/serve/setup).
func printBanner(title, subtitle string) {
	printBannerTo(os.Stdout, title, subtitle)
}

func printBannerTo(w io.Writer, title, subtitle string) {
	for _, l := range render.Banner(disp(title), disp(subtitle), uiPalette(), uiColor(), render.Width()) {
		fmt.Fprintln(w, l)
	}
}

// ModelLabel is the one model display everywhere: the chosen model,
// else the account's cached default, else "default (auto)".
func ModelLabel(chosen, account string) string {
	if chosen != "" {
		return disp(chosen)
	}
	if account != "" {
		if m := config.Get("health_default_model_" + account); m != "" {
			return disp(m) + " (default)"
		}
	}
	return "default (auto)"
}

func sidecarHintText() string { return sidecar.InstallHint() }
