package commands

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"claude/internal/accounts"
	"claude/internal/agent"
	"claude/internal/config"
	"claude/internal/render"
	"claude/internal/session"
	"claude/internal/sidecar"
	"claude/internal/term"
	"claude/internal/transport"
)

const HelpText = `claude-pool - Claude accounts as a model for you and your agents.

Usage:
  claude                 Start chat
  claude "message"       One-shot message
  claude setup           Add an account (hidden sessionKey paste)
  claude serve           Local API gateway for agents (127.0.0.1:8787)
  claude accounts        Account health table (read-only)
  claude limits          Exact limit windows and reset times
  claude logs            Gateway log (diagnosis)
  claude backup          Encrypted account backup
  claude restore --stdin Restore from pasted backup text
  claude update          Update to the latest release
  claude --version       Show version

Chat commands:
  /new             New conversation
  /list            List conversations (/list all shows hidden)
  /search <text>   Search conversation titles
  /open <n>        Open conversation n
  /rename <title>  Rename current chat (local only)
  /hide [n]        Hide chat from list (local only)
  /delete [n]      Same as /hide; nothing is deleted online
  /unhide <n>      Show a hidden chat again (see /list all)
  /retry           Resend your last message
  /copy            Copy the last reply
  /export [path]   Save this conversation to a file
  /attach <path>   Attach a text file to your next message
  /paste           Paste many lines; end with a lone dot (.)
  /clear           Clear the screen
  /style [name]    Color palette: warm, pro, full, bubbles
  /style preview   Preview all four palettes (sends nothing)
  /expand          Show full thinking and code of the last reply
  /autoswitch [on|off]  Switch account on rate limit, keep context
  /pool [on|off|list]   Account pool rotation (no primary account)
  /pool order <names...>  Set pool rotation order
  /pool quiet [on|off]  Hide pool switch lines
  /theme [name]    Show or set theme: dark, light, ocean, off
  /think [mode]    Thinking display: on, summary, off
  /effort [level]  Thinking amount: low, medium, high, xhigh, max, off
  /account         Show account plan and usage (read-only)
  /model [name]    Show or set model (/model list, /model off = default)
  /settings        Show settings
  /usage           Show usage and reset times
  /accounts        List accounts
  /accounts <name> Switch account
  /proxy           Show proxy
  /proxy <url>     Set proxy, e.g. /proxy socks5h://127.0.0.1:1080
  /proxy off       Turn proxy off
  /project [on|off]  Project agent mode in this folder
  /git             Git status and diff summary (read-only)
  /help            This help (alias /h)
  /exit            Exit (alias /q)
Aliases: /n new, /m model, /s status, /h help, /q exit.
Type / then Tab to complete a command.
Multiline: end a line with \ to continue, or use /paste.
Ctrl+C stops a reply; the app stays open.
Setup:  claude setup (email read automatically; no name needed) [--proxy <url>] [--warp off|on|auto]
Chat:   claude [--account main] [--proxy <url>] [--warp off|on|auto] [--style warm]
Serve:  claude serve [--host 127.0.0.1] [--port 8787] [--allow-remote] [--impersonate http://127.0.0.1:8790] [--warp off|on|auto]
        Non-loopback --host is refused unless --allow-remote (plain HTTP: use a TLS proxy/SSH tunnel).
WARP:   --warp on    Always egress through local WARP proxy (socks5h://127.0.0.1:40000)
        --warp auto  Direct first; retry through WARP only after a Cloudflare block
        --warp off   Never use WARP (default). Choice is saved.
        Needs WARP in proxy mode (warp-cli mode proxy; warp-cli connect).
        --warp-proxy <url> overrides the endpoint. An explicit --proxy wins.
        Termux: warp-cli does not run there; the WARP app VPN has no local
        proxy, so direct mode already uses it when the VPN is on.
Backup: claude backup [file] [--stdout]  (encrypted accounts)
Restore: claude restore <file> [--merge|--replace] [--no-validate]
         claude restore --stdin   (paste backup text, Enter, then passphrase)
Update:  claude update [--check]   (latest release, accounts kept)
Logs:   claude logs [--tail N] [--follow]   (gateway log, rate-limit diagnosis)
Health: claude accounts [--json]   (read-only account check: ok/invalid/limited/...)
        claude health [--json]     (same check)
Sidecar (optional, for Cloudflare-blocked servers):
        python3 lib/impersonate_proxy.py   # then add --impersonate above
`

var SlashCommands = []struct{ Name, Desc string }{
	{"/new", "New conversation"}, {"/list", "List conversations"},
	{"/search", "Search titles"}, {"/open", "Open conversation"},
	{"/rename", "Rename chat (local)"}, {"/hide", "Hide chat (local)"},
	{"/delete", "Hide chat (local)"}, {"/unhide", "Show hidden chat"},
	{"/retry", "Resend last message"}, {"/copy", "Copy last reply"},
	{"/export", "Save conversation"}, {"/attach", "Attach text file"},
	{"/paste", "Paste many lines"}, {"/clear", "Clear screen"},
	{"/style", "Color palette"}, {"/expand", "Full thinking/code"},
	{"/autoswitch", "Switch on rate limit"}, {"/pool", "Account pool"},
	{"/theme", "Theme"}, {"/think", "Thinking display"},
	{"/effort", "Thinking amount"}, {"/account", "Account and usage"},
	{"/model", "Model"}, {"/settings", "Settings"}, {"/usage", "Usage"},
	{"/accounts", "Accounts"}, {"/proxy", "Proxy"}, {"/project", "Project agent"},
	{"/git", "Git status/diff"}, {"/help", "Help"}, {"/exit", "Exit"},
}

func Complete(prefix string) []string {
	var out []string
	for _, c := range SlashCommands {
		if strings.HasPrefix(c.Name, prefix) {
			out = append(out, c.Name)
		}
	}
	return out
}

// Models is only a fallback; /model list reads Claude's live
// bootstrap catalog for the account.
var Models = []string{
	"claude-sonnet-5-6", "claude-haiku-5-5", "claude-sonnet-5-5",
	"claude-sonnet-5",
}

type App struct {
	Account    string
	CookieFile string
	Proxy      string
	Style      string
	Theme      string
	Think      string
	Effort     string
	Model      string
	Project    bool
	Root       string

	client    *transport.Client
	org       string
	conv      string
	convTitle string
	// convsByAccount remembers conversations created during this
	// run per account, so pool switches (including after a 429
	// orphaned a fresh chat) reuse them instead of creating a
	// new web chat on every switch.
	convsByAccount map[string]string
	pool           *accounts.Pool
	trans          *session.Transcript
	editor         *term.Editor

	lastUser     string
	lastReply    string
	lastThinking string
	lastSummary  string
	attachText   string
	attachName   string
	usagePct     *float64
	resetEpoch   int64
	listed       []transport.ConvSummary
	interactive  bool
}

func New(account, cookieFile, proxy, style string) *App {
	a := &App{Account: account, CookieFile: cookieFile, Proxy: transport.ResolveProxy(proxy)}
	a.Style = style
	if a.Style == "" {
		a.Style = config.Get("style")
	}
	if _, ok := render.Styles[a.Style]; !ok {
		a.Style = "warm"
	}
	a.Theme = config.Get("theme")
	if _, ok := render.Themes[a.Theme]; !ok {
		a.Theme = "dark"
	}
	a.Think = config.Get("think")
	if a.Think != "on" && a.Think != "off" {
		a.Think = "summary"
	}
	a.Effort = config.Get("effort")
	a.Model = config.Get("model")
	a.pool = &accounts.Pool{OrderCfg: config.Get("pool_order")}
	a.trans = session.Load()
	a.Root, _ = os.Getwd()
	a.editor = &term.Editor{Complete: Complete}
	return a
}

func (a *App) colorOn() bool {
	return a.Theme != "off" && os.Getenv("NO_COLOR") == "" && term.IsTTY(os.Stdout)
}
func (a *App) palette() render.Palette {
	// Same palette source as setup/serve/accounts/limits.
	return render.PaletteFor(a.Style, a.colorOn())
}
func (a *App) dim(s string) string {
	p := a.palette()
	if p.Dim == "" {
		return s
	}
	return p.Dim + s + render.Reset
}
func (a *App) accountKey() string {
	if a.Account == "" {
		return "default"
	}
	return a.Account
}

// cookieStorageNote is shown wherever a cookie is saved: cookies
// are plaintext in a 0600 file. That stops other local users, but
// not anyone with access to this user account, an unencrypted
// disk image, or a backup of the home folder.
const cookieStorageNote = "Cookie storage: plaintext in a private (0600) file on this device " +
	"(not an OS keychain). Anyone with access to this user account can use it; " +
	"keep the device encrypted and use the encrypted backup (claude backup) to move accounts."

// fixCookiePerms tightens a too-open cookie file to 0600 and
// reports what it did ("" when already private or not a file).
func fixCookiePerms(path string) string {
	if path == "" {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	if fi.Mode().Perm()&0o077 == 0 {
		return ""
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return "Warning: cookie file " + disp(path) + " is readable by others and could not be tightened: " + disp(err.Error())
	}
	return "Note: tightened cookie file permissions to 0600: " + disp(path)
}

func (a *App) connect(account string) error {
	cookiePath := a.CookieFile
	if cookiePath == "" && account != "" {
		cookiePath = transport.AccountFile(account)
	}
	if note := fixCookiePerms(cookiePath); note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
	cookie, err := transport.ResolveCookie(a.CookieFile, account)
	if err != nil {
		return err
	}
	c, err := transport.New(cookie, a.Proxy)
	if err != nil {
		return err
	}
	a.client = c
	a.org = ""
	return nil
}
func (a *App) resolveOrg() (string, error) {
	if a.org != "" {
		return a.org, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	org, err := a.client.OrgUUID(ctx)
	if err != nil {
		return "", err
	}
	a.org = org
	return org, nil
}
func (a *App) persistLast() {
	config.LogSaveError("setting", config.Set("last_"+a.accountKey(), a.conv))
	if a.conv != "" && a.convTitle != "" {
		config.LogSaveError("setting", config.Set("title_"+a.conv, strings.Join(strings.Fields(a.convTitle), " ")))
	}
}
func (a *App) resumeLast() {
	a.conv = config.Get("last_" + a.accountKey())
	a.convTitle = ""
	if a.conv != "" {
		a.convTitle = config.Get("title_" + a.conv)
	}
}

func (a *App) header() {
	title := "new conversation"
	if a.conv != "" {
		title = a.convTitle
		if title == "" {
			title = "(resumed conversation)"
		}
	}
	p := a.palette()
	for _, l := range render.Banner("Claude chat", "account: "+disp(a.accountKey())+" · model: "+ModelLabel(a.Model, a.accountKey())+" · "+disp(title), p, a.colorOn(), render.Width()) {
		fmt.Println(l)
	}
}
func (a *App) statusLine() {
	line := disp(a.accountKey()) + " · " + ModelLabel(a.Model, a.accountKey())
	if a.usagePct != nil {
		line += fmt.Sprintf(" · quota %.0f%%", *a.usagePct)
	}
	if a.Effort != "" {
		line += " · effort " + a.Effort
	}
	if a.Project {
		line += " · project"
	}
	fmt.Println(a.dim(line))
}
func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// ---- setup ----

// setupIO makes the setup flow testable: hidden cookie input, visible
// proxy/name input, and captured output.
type setupIO struct {
	out         io.Writer
	readHidden  func(prompt string) string
	readVisible func(prompt string) string
	color       bool
	width       int
}

func (u *setupIO) println(lines ...string) {
	for _, l := range lines {
		fmt.Fprintln(u.out, l)
	}
}
func (u *setupIO) palette() render.Palette {
	return render.PaletteFor(config.Get("style"), u.color)
}

func Setup(account, proxy string) error {
	ed := &term.Editor{}
	u := &setupIO{
		out:         os.Stdout,
		readHidden:  term.ReadHidden,
		readVisible: func(prompt string) string { line, _ := ed.ReadLine(prompt); return line },
		color:       os.Getenv("NO_COLOR") == "" && term.IsTTY(os.Stdout),
		width:       render.Width(),
	}
	return setupWithIO(account, proxy, u)
}

// probeExistingIdentity learns email/org for a legacy saved account
// read-only, so duplicate setup updates it instead of duplicating.
func probeExistingIdentity(name, proxy string) (string, string) {
	cookie, err := transport.ResolveCookie("", name)
	if err != nil {
		return "", ""
	}
	client, err := transport.New(cookie, transport.ResolveProxy(proxy))
	if err != nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	org, err := client.OrgUUID(ctx)
	if err != nil || org == "" {
		return "", ""
	}
	email, _, err := client.Bootstrap(ctx, org)
	if err != nil {
		return "", org
	}
	if email != "" {
		accounts.SetEmail(name, email)
	}
	return email, org
}

// resolveSetupName picks the saved name without asking: duplicate
// email/org/session updates the existing account; otherwise the
// email-derived safe name (hash suffix only on collision).
func resolveSetupName(explicit, email, orgID, session, proxy string) (string, bool) {
	if email != "" {
		if existing := accounts.NameForEmail(email); existing != "" {
			return existing, true
		}
	}
	for _, name := range transport.ListAccounts() {
		if b, err := os.ReadFile(transport.AccountFile(name)); err == nil {
			if s, _ := transport.ParseCookieText(string(b)); s != "" && s == session {
				return name, true
			}
		}
		if email == "" {
			continue
		}
		if known := accounts.EmailOf(name); known != "" {
			continue
		}
		foundEmail, foundOrg := probeExistingIdentity(name, proxy)
		if foundEmail == email || (foundOrg != "" && foundOrg == orgID) {
			return name, true
		}
	}
	if explicit != "" {
		if _, err := os.Stat(transport.AccountFile(explicit)); err != nil {
			return explicit, false
		}
		// The name exists. Updating it is right only for the same
		// (or an unknown) account; a different known email must
		// not be silently overwritten just because --account was
		// explicit (C-30). Save beside it under a suffixed name,
		// like the email-collision path below; setup tells the
		// user the name actually used.
		if known := accounts.EmailOf(explicit); known == "" || email == "" || known == email {
			return explicit, true
		}
		name := explicit + "_" + transport.EmailHashSuffix(email+orgID)
		if _, err := os.Stat(transport.AccountFile(name)); err == nil {
			if accounts.EmailOf(name) == email {
				return name, true
			}
			name = name + "_" + transport.EmailHashSuffix(orgID+email)
		}
		_, err := os.Stat(transport.AccountFile(name))
		return name, err == nil && accounts.EmailOf(name) == email
	}
	name := transport.AccountNameForEmail(email)
	if name == "" {
		sum := sha256.Sum256([]byte(orgID))
		name = "account-" + hex.EncodeToString(sum[:])[:6]
	}
	if _, err := os.Stat(transport.AccountFile(name)); err == nil {
		// Collision with a different/unknown account: never overwrite.
		name = name + "_" + transport.EmailHashSuffix(email+orgID)
		if _, err := os.Stat(transport.AccountFile(name)); err == nil {
			return name, true
		}
	}
	return name, false
}

func setupWithIO(account, proxy string, u *setupIO) error {
	p := u.palette()
	u.println(render.Banner("Claude setup", "Connect your Claude account. The cookie stays on this device.", p, u.color, u.width)...)
	u.println("")
	u.println(render.Step(1, "Paste your sessionKey cookie", p, u.color))
	u.println(render.Hint("Input is hidden while you paste, like a password.", p, u.color, u.width)...)
	type item struct{ session, clearance string }
	var items []item
	pendingCF := ""
	for {
		prompt := "     Another account cookie, or Enter to finish: "
		if len(items) == 0 && pendingCF == "" {
			prompt = "     sessionKey: "
		}
		line := u.readHidden(prompt)
		if strings.TrimSpace(line) == "" {
			break
		}
		s, c := transport.ParseCookieText(line)
		if s == "" && c != "" {
			if len(items) > 0 && items[len(items)-1].clearance == "" {
				items[len(items)-1].clearance = c
			} else {
				pendingCF = c
			}
			u.println(render.OK(fmt.Sprintf("cf_clearance received (hidden, %d chars)", len(c)), p, u.color))
			continue
		}
		if s == "" {
			u.println(render.Bad("That is not a cookie. Paste only the sessionKey value.", p, u.color, u.width)...)
			continue
		}
		if c == "" && pendingCF != "" {
			c = pendingCF
			pendingCF = ""
		}
		items = append(items, item{s, c})
		u.println(render.OK(fmt.Sprintf("Cookie received (hidden, %d chars)", len(s)), p, u.color))
	}
	if len(items) == 0 {
		u.println(render.Bad("No cookie given. Nothing was saved.", p, u.color, u.width)...)
		return fmt.Errorf("no cookie given")
	}
	u.println("")
	u.println(render.Step(2, "Proxy (optional)", p, u.color))
	imp := transport.ResolveImpersonate("")
	// An explicit proxy (flag or typed here) wins over WARP. A
	// blank answer means "no proxy" and must clear any stale
	// saved proxy: before, blank left the old saved proxy in
	// place, validation egressed through it, and the WARP
	// auto-retry never ran (proxy wins), so setup failed with a
	// Cloudflare block even after choosing WARP auto.
	explicitProxy := proxy != "" && proxy != "off"
	if imp != "" {
		u.println(render.Hint("Impersonate sidecar is on: "+imp+" (proxy step skipped)", p, u.color, u.width)...)
	} else if proxy == "" {
		u.println(render.Hint("Format: socks5h://host:port or http://user:pass@host:port", p, u.color, u.width)...)
		u.println(render.Hint("You can see what you type here. Press Enter for no proxy.", p, u.color, u.width)...)
		proxy = strings.TrimSpace(u.readVisible("     Proxy: "))
		if proxy == "" {
			proxy = "off"
		} else if proxy != "off" {
			explicitProxy = true
		}
	}
	if proxy != "" && proxy != "off" && !transport.ValidProxy(proxy) {
		u.println(render.Bad("Bad proxy address: "+transport.MaskProxy(proxy), p, u.color, u.width)...)
		u.println(render.Hint("Use socks5h://host:port or http://host:port, then run setup again.", p, u.color, u.width)...)
		return fmt.Errorf("bad proxy address. Use socks5h://127.0.0.1:1080 or http://host:port")
	}
	if explicitProxy {
		config.LogSaveError("proxy setting", transport.SaveProxy(proxy))
		u.println(render.OK("Proxy set: "+transport.MaskProxy(proxy), p, u.color))
	} else if proxy == "off" {
		config.LogSaveError("proxy setting", transport.SaveProxy("off"))
		os.Setenv("CLAUDE_PROXY", "off")
		u.println(render.OK("No proxy.", p, u.color))
	}
	warpMode, warpEndpoint := transport.ResolveWarp()
	if proxy == "" || proxy == "off" {
		u.println(render.Hint("WARP egress: off = direct, on = always via WARP, auto = WARP only after a Cloudflare block.", p, u.color, u.width)...)
		u.println(render.Hint("Needs a local WARP proxy ("+transport.MaskProxy(warpEndpoint)+"); on Termux keep off and use the WARP app VPN.", p, u.color, u.width)...)
		answer := strings.ToLower(strings.TrimSpace(u.readVisible(fmt.Sprintf("     WARP (off/on/auto) [%s]: ", warpMode))))
		if answer != "" {
			if !transport.ValidWarpMode(answer) {
				u.println(render.Bad("Bad WARP mode: "+answer, p, u.color, u.width)...)
				u.println(render.Hint("Use off, on or auto, then run setup again.", p, u.color, u.width)...)
				return fmt.Errorf("bad WARP mode. Use off, on or auto")
			}
			warpMode = answer
		}
		config.LogSaveError("WARP setting", transport.SaveWarp(warpMode, ""))
		os.Setenv("CLAUDE_WARP", warpMode)
		u.println(render.OK("WARP: "+disp(transport.WarpStatus()), p, u.color))
		if warpMode != transport.WarpOff {
			// WARP chosen with no explicit proxy: a stale saved
			// proxy must not defeat it during validation.
			config.LogSaveError("proxy setting", transport.SaveProxy("off"))
			os.Setenv("CLAUDE_PROXY", "off")
			proxy = "off"
			if !transport.WarpProxyReachable(warpEndpoint) {
				u.println(render.Bad("WARP proxy not reachable: "+transport.MaskProxy(warpEndpoint), p, u.color, u.width)...)
				u.println(render.Hint("warp-cli proxy mode uses socks5h://127.0.0.1:40000; wireproxy often socks5h://127.0.0.1:1081.", p, u.color, u.width)...)
				entered := strings.TrimSpace(u.readVisible(fmt.Sprintf("     WARP proxy [%s]: ", warpEndpoint)))
				if entered != "" {
					if !transport.ValidProxy(entered) {
						u.println(render.Bad("Bad WARP proxy address: "+transport.MaskProxy(entered), p, u.color, u.width)...)
						return fmt.Errorf("bad WARP proxy address. Use socks5h://127.0.0.1:1081")
					}
					warpEndpoint = entered
					config.LogSaveError("WARP setting", transport.SaveWarp(warpMode, warpEndpoint))
					os.Setenv("CLAUDE_WARP_PROXY", warpEndpoint)
					u.println(render.OK("WARP: "+disp(transport.WarpStatus()), p, u.color))
				}
			}
			if !transport.WarpProxyReachable(warpEndpoint) {
				if warpMode == transport.WarpOn {
					u.println(render.Bad("Nothing was saved: "+transport.WarpUnreachableError(warpEndpoint).Error(), p, u.color, u.width)...)
					return transport.WarpUnreachableError(warpEndpoint)
				}
				u.println(render.Hint("WARP proxy still unreachable; validating direct first. If Cloudflare blocks, the WARP retry will fail until it is running.", p, u.color, u.width)...)
			}
			// The mode may have just changed in this prompt, after
			// main already ensured sidecars with the old setting:
			// ensure again so validation honors on/auto (warp
			// sidecar for the auto retry, warp egress for on).
			if _, note, stop := sidecar.EnsureWarp(warpMode, warpEndpoint); note != "" {
				defer stop()
				u.println(render.Hint(note, p, u.color, u.width)...)
			} else {
				defer stop()
			}
		}
	} else {
		u.println(render.Hint("Proxy set, so WARP is not used (proxy wins).", p, u.color, u.width)...)
	}
	u.println("")
	u.println(render.Step(3, "Checking your account", p, u.color))
	seenOrg := map[string]bool{}
	saved := 0
	var savedNames []string
	var savedLabels []string
	for i, it := range items {
		u.println(render.Hint(fmt.Sprintf("Validating cookie %d of %d...", i+1, len(items)), p, u.color, u.width)...)
		client, err := transport.New(transport.CookieHeader(it.session, it.clearance), transport.ResolveProxy(proxy))
		if err != nil {
			u.println(render.Bad(fmt.Sprintf("Cookie %d not saved: %s", i+1, err), p, u.color, u.width)...)
			continue
		}
		vctx, vcancel := context.WithTimeout(context.Background(), 30*time.Second)
		orgs, err := client.Organizations(vctx)
		vcancel()
		if err != nil {
			u.println(render.Bad(fmt.Sprintf("Cookie %d not saved: %s", i+1, err), p, u.color, u.width)...)
			continue
		}
		orgID := ""
		for _, o := range orgs {
			orgID = o.UUID
			for _, cap := range o.Capabilities {
				if cap == "chat" {
					orgID = o.UUID
				}
			}
		}
		if orgID == "" {
			u.println(render.Bad(fmt.Sprintf("Cookie %d not saved: no account found.", i+1), p, u.color, u.width)...)
			continue
		}
		if seenOrg[orgID] {
			u.println(render.Bad(fmt.Sprintf("Cookie %d skipped: duplicate account.", i+1), p, u.color, u.width)...)
			continue
		}
		seenOrg[orgID] = true
		bctx, bcancel := context.WithTimeout(context.Background(), 30*time.Second)
		email, _, berr := client.Bootstrap(bctx, orgID)
		bcancel()
		if berr != nil {
			u.println(render.Bad(fmt.Sprintf("Cookie %d not saved: %s", i+1, berr), p, u.color, u.width)...)
			continue
		}
		name, updated := resolveSetupName(account, email, orgID, it.session, proxy)
		if account != "" && name != account {
			u.println(render.Hint("Account name "+disp(account)+" already belongs to a different account, so this one is saved as "+disp(name)+" (the existing account is untouched).", p, u.color, u.width)...)
		}
		if !transport.ValidAccount(name) {
			u.println(render.Bad(fmt.Sprintf("Cookie %d not saved: bad account name.", i+1), p, u.color, u.width)...)
			continue
		}
		if email != "" {
			if updated {
				u.println(render.OK("Existing account updated: "+disp(email), p, u.color))
			} else {
				u.println(render.OK("Account: "+disp(email), p, u.color))
			}
		}
		content := it.session
		if it.clearance != "" {
			content = "sessionKey=" + it.session + "\ncf_clearance=" + it.clearance + "\n"
		}
		if err := config.WritePrivate(transport.AccountFile(name), []byte(content)); err != nil {
			u.println(render.Bad(fmt.Sprintf("Cookie %d not saved: %s", i+1, err), p, u.color, u.width)...)
			continue
		}
		// The cookie just validated read-only: clear any old
		// invalid mark so the pool readmits this account now.
		accounts.MarkHealth(name, accounts.HealthOK, "", "", time.Now())
		if email != "" {
			accounts.SetEmail(name, email)
		}
		saved++
		savedNames = append(savedNames, name)
		if email != "" {
			savedLabels = append(savedLabels, email)
		} else {
			savedLabels = append(savedLabels, name)
		}
		if account != "" {
			break
		}
	}
	u.println("")
	if saved == 0 {
		u.println(render.Bad("Nothing was saved. Check the cookie and run setup again.", p, u.color, u.width)...)
		return fmt.Errorf("no cookie saved")
	}
	proxyShown := "none"
	if proxy != "" && proxy != "off" {
		proxyShown = transport.MaskProxy(proxy)
	}
	if imp != "" {
		proxyShown = "sidecar " + imp
	}
	u.println(render.OK("Setup complete.", p, u.color))
	u.println(render.Hint(cookieStorageNote, p, u.color, u.width)...)
	u.println(render.Panel([][2]string{
		{"Account", disp(strings.Join(savedLabels, ", "))},
		{"Proxy", proxyShown},
		{"WARP", disp(transport.WarpStatus())},
		{"Chat", SelfCmd() + " --account " + savedNames[0]},
		{"API", SelfCmd() + " serve"},
		{"Health", SelfCmd() + " accounts"},
	}, p, u.color, u.width)...)
	return nil
}

// errStopped marks a reply the user interrupted (Ctrl+C). The
// partial text is not a complete reply: Send must not record it
// in the transcript, mark the account used, or run agent actions
// from it.
var errStopped = errors.New("stopped by user")

// ---- sending with pool ----
type sendResult struct {
	text, thinking, summary string
}

func (a *App) sendOnce(prompt string) (*sendResult, error) {
	org, err := a.resolveOrg()
	if err != nil {
		return nil, err
	}
	if a.conv == "" {
		// Reuse a conversation created earlier in this run on
		// this account (e.g. orphaned by a 429 switch) instead
		// of creating a new web chat on every pool switch.
		if prev := a.convsByAccount[a.accountKey()]; prev != "" {
			a.conv = prev
		}
	}
	if a.conv == "" {
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		conv, err := a.client.CreateConversation(cctx, org, a.Model)
		ccancel()
		if conv != "" {
			// Record even on error: it may exist server-side
			// and can be reused instead of orphaned.
			if a.convsByAccount == nil {
				a.convsByAccount = map[string]string{}
			}
			a.convsByAccount[a.accountKey()] = conv
		}
		if err != nil {
			return nil, err
		}
		a.conv = conv
		a.persistLast()
	}
	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		select {
		case <-sig:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer func() { signal.Stop(sig); cancel() }()

	res := &sendResult{}
	start := time.Now()
	stopSpin := a.spinner(start)
	first := true
	var pending strings.Builder
	inCode := false
	var codeLines []string
	flushLine := func(line string) {
		p := a.palette()
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if inCode {
				a.printCode(codeLines)
				codeLines = nil
				inCode = false
			} else {
				inCode = true
			}
			return
		}
		if inCode {
			codeLines = append(codeLines, line)
			return
		}
		for _, l := range render.Line(disp(line), p, a.colorOn(), render.Width()) {
			fmt.Println(l)
		}
	}
	err = a.client.Stream(ctx, org, a.conv, prompt,
		transport.SendOptions{Model: a.Model, Effort: a.Effort},
		func(ev transport.Event) {
			if t := ev.TextDelta(); t != "" {
				if first {
					stopSpin()
					first = false
				}
				res.text += t
				pending.WriteString(t)
				for {
					s := pending.String()
					idx := strings.Index(s, "\n")
					if idx < 0 {
						break
					}
					flushLine(s[:idx])
					pending.Reset()
					pending.WriteString(s[idx+1:])
				}
			}
			res.thinking += ev.ThinkingDelta()
			if s := ev.SummaryDelta(); s != "" && ev.ThinkingDelta() == "" {
				res.summary += s
			}
		})
	stopSpin()
	if pending.Len() > 0 {
		flushLine(pending.String())
	}
	if inCode && len(codeLines) > 0 {
		a.printCode(codeLines)
	}
	if err != nil {
		if ctx.Err() == context.Canceled {
			fmt.Println(a.dim("[stopped - partial reply not saved]"))
			return res, errStopped
		}
		return res, err
	}
	// thinking display
	a.lastThinking = res.thinking
	a.lastSummary = res.summary
	if a.Think == "on" && res.thinking != "" {
		fmt.Println(a.dim("[thinking]"))
		fmt.Println(a.dim(disp(res.thinking)))
	} else if a.Think == "summary" && (res.summary != "" || res.thinking != "") {
		fmt.Println(a.dim(fmt.Sprintf("▸ Thought for %ds · /expand", int(time.Since(start).Seconds()))))
	}
	return res, nil
}

func (a *App) printCode(lines []string) {
	p := a.palette()
	show := lines
	if len(lines) > 8 {
		show = lines[:8]
	}
	for _, l := range show {
		fmt.Println("  " + render.Highlight(disp(l), p, a.colorOn()))
	}
	if len(lines) > 8 {
		fmt.Println(a.dim(fmt.Sprintf("  ▸ %d more lines · /expand", len(lines)-8)))
	}
}

func (a *App) spinner(start time.Time) func() {
	if !term.IsTTY(os.Stdout) || os.Getenv("NO_COLOR") != "" {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		frames := []string{"✳", "✻", "✽", "✻"}
		i := 0
		for {
			select {
			case <-done:
				fmt.Print("\r\x1b[K")
				return
			case <-time.After(200 * time.Millisecond):
				fmt.Printf("\r%s Thinking… (%ds · Ctrl+C to stop)", frames[i%len(frames)], int(time.Since(start).Seconds()))
				i++
			}
		}
	}()
	stopped := false
	return func() {
		if !stopped {
			stopped = true
			close(done)
			time.Sleep(10 * time.Millisecond)
			fmt.Print("\r\x1b[K")
		}
	}
}

// applyUsageWindows replaces (never merges with) the previous
// account's usage state: resetEpoch/usagePct are per-account, so
// stale values from an earlier account must not bench or label
// the current one.
func (a *App) applyUsageWindows(windows []transport.UsageWindow) {
	a.resetEpoch = 0
	a.usagePct = nil
	for _, w := range windows {
		if a.usagePct == nil || w.Percent > *a.usagePct {
			p := w.Percent
			a.usagePct = &p
		}
		if w.Percent >= 99 && w.ResetsAt != "" {
			if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil && t.Unix() > a.resetEpoch {
				a.resetEpoch = t.Unix()
			}
		}
	}
}

func (a *App) refreshUsageReset() {
	// Clear first: a failed refresh must not leave the previous
	// account's reset epoch to be applied to this account.
	a.resetEpoch = 0
	a.usagePct = nil
	org, err := a.resolveOrg()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	windows, err := a.client.Usage(ctx, org)
	if err != nil {
		return
	}
	a.applyUsageWindows(windows)
}

// Send handles pool rotation: no primary, rotate, skip limited, recap.
func (a *App) Send(userText string) {
	full := userText
	if a.attachText != "" {
		full = "Attached file " + a.attachName + ":\n```\n" + a.attachText + "\n```\n\n" + userText
		a.attachText, a.attachName = "", ""
	}
	if a.Project {
		full = a.projectContext(userText) + "\n\n" + full
	}
	a.lastUser = userText
	recapApplied := false
	tried := map[string]bool{}
	current := a.Account
	firstTry := true
	for {
		if accounts.Enabled() && len(transport.ListAccounts()) > 1 {
			pick := a.pool.Pick(tried)
			if pick == "" {
				a.printAllLimited(tried)
				return
			}
			if pick != current || firstTry {
				if pick != current && !firstTry {
					// handled below on switch
				}
				if pick != current {
					if err := a.switchTo(pick); err != nil {
						tried[pick] = true
						continue
					}
					full = a.withRecapOnce(full, &recapApplied)
					a.poolNote("Pool: " + disp(pick) + ".")
					current = pick
				} else if firstTry && len(a.trans.Pairs) > 0 && a.conv == "" {
					// resumed transcript on possibly different account
				}
			}
		}
		if a.client == nil {
			if err := a.connect(current); err != nil {
				fmt.Println("Error:", disp(err.Error()))
				return
			}
		}
		tried[current] = true
		firstTry = false
		res, err := a.sendOnce(full)
		if err == nil {
			if current != "" {
				accounts.MarkUsed(current)
			}
			a.lastReply = res.text
			a.trans.Add(userText, res.text)
			if a.Project {
				a.agentLoop(res.text)
			}
			return
		}
		if errors.Is(err, errStopped) {
			// Partial reply: not recorded, account not marked
			// used, no agent actions run from truncated text.
			return
		}
		te, isTE := err.(*transport.Error)
		if isTE && te.Status == 429 && accounts.AutoswitchEnabled() && len(transport.ListAccounts()) > 1 {
			a.refreshUsageReset()
			if a.resetEpoch > 0 {
				accounts.MarkLimitedWithSource(current, a.resetEpoch, "usage")
			} else {
				accounts.MarkLimitedWithSource(current, 0, "guessed")
			}
			next := a.pool.Pick(tried)
			if next == "" {
				a.printAllLimited(tried)
				return
			}
			if err := a.switchTo(next); err != nil {
				fmt.Println("Error:", disp(err.Error()))
				return
			}
			a.poolNote("Pool: " + disp(next) + ".")
			// Resend the FULL prompt (attachment + project
			// context included), adding the recap once.
			full = a.withRecapOnce(full, &recapApplied)
			current = next
			continue
		}
		if isTE && te.Status == 429 {
			a.refreshUsageReset()
			if a.resetEpoch > 0 {
				fmt.Printf("Rate limit reached. Resets at %s.\n", time.Unix(a.resetEpoch, 0).Format("15:04"))
				return
			}
		}
		fmt.Println("Error sending message:", disp(err.Error()))
		if isNetworkErr(err) {
			fmt.Println("Next: check the connection/VPN, or set a proxy: " + SelfCmd() + " setup (proxy step). Sidecar: " + sidecarHintText())
		}
		if a.Effort != "" {
			fmt.Println("If effort is unsupported on this model/plan, try /effort off.")
		}
		return
	}
}

func (a *App) withRecap(base string) string {
	recap := a.trans.Recap()
	if recap == "" {
		return base
	}
	return recap + "\n" + base
}

// withRecapOnce adds the recap to a prompt being resent on a
// different account, exactly once however many switches happen,
// and never drops the attachment/project context already in base.
func (a *App) withRecapOnce(base string, applied *bool) string {
	if *applied {
		return base
	}
	*applied = true
	return a.withRecap(base)
}
func (a *App) switchTo(name string) error {
	a.resetEpoch = 0
	a.usagePct = nil
	a.Account = name
	a.CookieFile = ""
	a.conv = ""
	a.convTitle = ""
	a.org = ""
	return a.connect(name)
}
func (a *App) poolNote(s string) {
	if config.Get("pool_quiet") == "on" {
		return
	}
	fmt.Println(a.dim(s))
}

// printAllLimited explains why Pick found nothing. Pick also
// returns "" when the remaining accounts are invalid or were
// already tried this turn, so "all rate-limited" was often a lie
// that sent the user waiting for a reset that did not exist
// (C-28). tried may be nil.
func (a *App) printAllLimited(tried map[string]bool) {
	now := time.Now().Unix()
	var limited, invalid, alreadyTried int
	for _, name := range a.pool.Order() {
		switch {
		case tried[name]:
			alreadyTried++
		case accounts.IsInvalid(name):
			invalid++
		case accounts.LimitedUntil(name) > now:
			limited++
		}
	}
	name, earliest := a.pool.EarliestReset()
	switch {
	case limited > 0 && invalid == 0 && alreadyTried == 0:
		fmt.Printf("All accounts are rate-limited. Earliest reset: %s (%s).\n",
			disp(name), time.Unix(earliest, 0).Format("15:04"))
		if earliest-now <= 120 {
			fmt.Println("Reset is within 2 minutes; wait and retry.")
		}
	case limited == 0 && invalid > 0 && alreadyTried == 0:
		fmt.Println("No usable account: every saved account's cookie was rejected. Run setup to add a fresh cookie.")
	case limited == 0 && invalid == 0:
		fmt.Println("Every account was already tried for this message and none could answer. Wait a bit and retry.")
	default:
		fmt.Printf("No account can answer right now (%d rate-limited, %d invalid cookie, %d already tried this message).\n",
			limited, invalid, alreadyTried)
		if earliest > 0 {
			fmt.Printf("Earliest reset: %s (%s).\n", disp(name), time.Unix(earliest, 0).Format("15:04"))
		}
		if invalid > 0 {
			fmt.Println("Invalid cookies need a fresh setup.")
		}
	}
}

// ---- project agent ----
var mentionRe = regexp.MustCompile(`@(~?[A-Za-z0-9_./-]+)`)

func (a *App) projectContext(userText string) string {
	var sb strings.Builder
	sb.WriteString(agent.Protocol + "\nProject folder: " + a.Root + "\nFiles:\n")
	sb.WriteString(agent.Tree(a.Root, 200))
	for _, m := range mentionRe.FindAllStringSubmatch(userText, -1) {
		content, err := agent.ReadFile(a.Root, m[1])
		if err == nil {
			sb.WriteString("\n\nFile " + m[1] + ":\n```\n" + content + "\n```")
		} else if strings.Contains(err.Error(), "refused:") {
			// Say so instead of silently dropping an @file the
			// user asked for (sensitive/gitignored/outside).
			sb.WriteString("\n\n[File " + m[1] + " not attached: " + err.Error() + "]")
		}
	}
	return sb.String()
}

func (a *App) approve(question string) bool {
	answer, err := a.editor.ReadLine(question + " [y/N] ")
	if err != nil {
		return false
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

func (a *App) agentLoop(reply string) {
	for step := 0; step < 8; step++ {
		actions := agent.ParseActions(reply)
		if len(actions) == 0 {
			return
		}
		var results []string
		done := false
		for _, act := range actions {
			switch act.Action {
			case "done":
				done = true
			case "read":
				content, err := agent.ReadFile(a.Root, act.Path)
				if err != nil {
					results = append(results, "read "+act.Path+": "+err.Error())
				} else {
					results = append(results, "File "+act.Path+":\n```\n"+content+"\n```")
				}
			case "edit", "write":
				plan, err := agent.PlanEdit(a.Root, act)
				if err != nil {
					results = append(results, "edit "+act.Path+": "+err.Error())
					continue
				}
				fmt.Println(plan.Diff) // Diff output is display-sanitized
				if !a.approve("Apply this change to " + disp(act.Path) + "?") {
					results = append(results, "edit "+act.Path+": refused by user")
					continue
				}
				// Apply exactly the previewed result; refuses if the
				// file changed while the user was deciding (C-32).
				if err := plan.Apply(); err != nil {
					results = append(results, "edit "+act.Path+": "+err.Error())
				} else {
					results = append(results, "edit "+act.Path+": applied")
				}
			case "run":
				fmt.Println(a.dim("$ " + disp(act.Command)))
				if !a.approve("Run this command?") {
					results = append(results, "run: refused by user")
					continue
				}
				out := agent.RunCommand(a.Root, act.Command, 60*time.Second)
				fmt.Println(disp(out))
				results = append(results, "Command output:\n"+out)
			}
		}
		if done || len(results) == 0 {
			return
		}
		res, err := a.sendOnce("Tool results:\n" + strings.Join(results, "\n\n"))
		if err != nil {
			if !errors.Is(err, errStopped) {
				fmt.Println("Error:", disp(err.Error()))
			}
			return
		}
		a.lastReply = res.text
		reply = res.text
	}
	fmt.Println(a.dim("[agent step limit reached]"))
}

// ---- commands ----
func (a *App) Run() error {
	if err := a.connect(a.Account); err != nil {
		fmt.Println(disp(err.Error()))
		fmt.Println("\nNo account yet. Add one:")
		fmt.Println("  [1/3] Open claude.ai in your browser (signed in).")
		fmt.Println("  [2/3] Copy the sessionKey cookie value.")
		fmt.Println("  [3/3] Run: " + SelfCmd() + " setup")
		return err
	}
	a.resumeLast()
	a.interactive = true
	a.header()
	fmt.Println(a.dim("  Type a message and press Enter. /help = commands, /exit = quit, Ctrl+C stops a reply."))
	for {
		a.statusLine()
		line, err := a.editor.ReadLine("You: ")
		if err == term.ErrInterrupt {
			continue
		}
		if err != nil {
			fmt.Println()
			return nil
		}
		// multiline continuation
		for strings.HasSuffix(line, "\\") {
			next, err := a.editor.ReadLine("... ")
			if err != nil {
				break
			}
			line = strings.TrimSuffix(line, "\\") + "\n" + next
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			if a.command(line) {
				return nil
			}
			continue
		}
		a.Send(line)
	}
}

func (a *App) OneShot(msg string) error {
	if err := a.connect(a.Account); err != nil {
		return err
	}
	a.resumeLast()
	a.Send(msg)
	return nil
}

// command returns true to exit.
func (a *App) command(line string) bool {
	fields := strings.Fields(line)
	cmd := fields[0]
	arg := strings.TrimSpace(strings.TrimPrefix(line, cmd))
	switch cmd {
	case "/exit", "/q":
		return true
	case "/help", "/h":
		fmt.Print(Help())
	case "/new", "/n":
		a.conv, a.convTitle = "", ""
		a.convsByAccount = nil
		a.trans.Clear()
		a.persistLast()
		fmt.Println("New conversation.")
	case "/clear":
		fmt.Print("\x1b[2J\x1b[H")
	case "/paste":
		var lines []string
		for {
			l, err := a.editor.ReadLine("... ")
			if err != nil || strings.TrimSpace(l) == "." {
				break
			}
			lines = append(lines, l)
		}
		if len(lines) > 0 {
			a.Send(strings.Join(lines, "\n"))
		}
	case "/retry":
		if a.lastUser == "" {
			fmt.Println("Nothing to retry yet.")
		} else {
			a.Send(a.lastUser)
		}
	case "/copy":
		a.cmdCopy()
	case "/export":
		a.cmdExport(arg)
	case "/attach":
		a.cmdAttach(arg)
	case "/expand":
		if a.lastThinking != "" {
			fmt.Println(a.dim("[thinking]"))
			fmt.Println(a.dim(disp(a.lastThinking)))
		}
		if a.lastReply != "" {
			fmt.Println(render.Markdown(disp(a.lastReply), a.palette(), a.colorOn(), render.Width()))
		}
		if a.lastReply == "" && a.lastThinking == "" {
			fmt.Println("Nothing to expand yet.")
		}
	case "/style":
		a.cmdStyle(arg)
	case "/theme":
		a.cmdTheme(arg)
	case "/think":
		if arg == "" {
			fmt.Println("Think:", a.Think)
			fmt.Println("Set: /think on | summary | off")
		} else if arg == "on" || arg == "summary" || arg == "off" {
			a.Think = arg
			config.LogSaveError("setting", config.Set("think", arg))
			fmt.Println("Think:", arg)
		} else {
			fmt.Println("Unknown value. Use on, summary or off.")
		}
	case "/effort":
		if arg == "" {
			fmt.Println("Effort:", orDefault(a.Effort, "off"))
			fmt.Println("Set: /effort low | medium | high | xhigh | max | off")
		} else if arg == "off" {
			a.Effort = ""
			config.LogSaveError("setting", config.Set("effort", ""))
			fmt.Println("Effort: off")
		} else if contains([]string{"low", "medium", "high", "xhigh", "max"}, arg) {
			a.Effort = arg
			config.LogSaveError("setting", config.Set("effort", arg))
			fmt.Println("Effort:", arg)
		} else {
			fmt.Println("Unknown value. Use low, medium, high, xhigh, max or off.")
		}
	case "/model", "/m":
		a.cmdModel(arg)
	case "/usage":
		a.cmdUsage()
	case "/account":
		a.cmdAccount()
	case "/settings", "/s":
		a.cmdSettings()
	case "/accounts":
		a.cmdAccounts(arg)
	case "/proxy":
		a.cmdProxy(arg)
	case "/pool":
		a.cmdPool(arg)
	case "/autoswitch":
		a.cmdAutoswitch(arg)
	case "/list":
		a.cmdList(arg, "")
	case "/search":
		a.cmdList("", arg)
	case "/open":
		a.cmdOpen(arg)
	case "/rename":
		a.cmdRename(arg)
	case "/hide", "/delete":
		a.cmdHide(arg, true)
	case "/unhide":
		a.cmdHide(arg, false)
	case "/project":
		// Project mode defaults off and is enabled only by an
		// explicit "/project on"; a bare or unknown argument
		// never turns it on.
		switch arg {
		case "off":
			a.Project = false
			fmt.Println("Project mode: off")
		case "on":
			a.Project = true
			fmt.Println("Project mode: on (" + disp(a.Root) + ")")
			fmt.Println("Edits and commands need your approval. Sensitive files are never sent.")
		case "":
			fmt.Println("Project mode:", onOff(a.Project), "- set: /project on | off")
		default:
			fmt.Println("Use: /project on | off")
		}
	case "/git":
		fmt.Println(disp(agent.Git(a.Root, "status", "--short")))
		fmt.Println(disp(agent.Git(a.Root, "diff", "--stat")))
	default:
		fmt.Printf("Unknown command: %s. Type /help.\n", disp(cmd))
		if matches := Complete(cmd); len(matches) > 0 {
			for _, m := range matches {
				for _, c := range SlashCommands {
					if c.Name == m {
						fmt.Printf("  %s  %s\n", c.Name, c.Desc)
					}
				}
			}
		}
	}
	return false
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func (a *App) cmdCopy() {
	if a.lastReply == "" {
		fmt.Println("Nothing to copy yet.")
		return
	}
	for _, tool := range [][]string{{"termux-clipboard-set"}, {"pbcopy"}, {"xclip", "-selection", "clipboard"}} {
		path, err := exec.LookPath(tool[0])
		if err != nil {
			continue
		}
		c := exec.Command(path, tool[1:]...)
		c.Stdin = strings.NewReader(a.lastReply)
		if c.Run() == nil {
			fmt.Println("Copied.")
			return
		}
	}
	fmt.Println("Clipboard tool not found. Install termux-api for termux-clipboard-set.")
}

// expandHome expands a leading ~ or ~/ to the home directory;
// "~/x.md" used to be taken literally, creating a "~" folder
// under the cwd (C-29).
func expandHome(path string) string {
	if path == "~" {
		return config.Home()
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return filepath.Join(config.Home(), path[2:])
	}
	return path
}

func (a *App) cmdExport(arg string) {
	if len(a.trans.Pairs) == 0 {
		fmt.Println("Nothing to export yet.")
		return
	}
	path := expandHome(arg)
	if path == "" {
		path = filepath.Join(config.Home(), "claude-export-"+time.Now().Format("20060102-150405")+".md")
	}
	// Never silently overwrite (and chmod 0600) an existing file
	// the user pointed at (C-29).
	if _, err := os.Stat(path); err == nil {
		fmt.Println("Error:", disp(path), "already exists; choose another path (nothing overwritten).")
		return
	}
	var sb strings.Builder
	for _, p := range a.trans.Pairs {
		sb.WriteString("You: " + p.User + "\n\nClaude: " + p.Reply + "\n\n")
	}
	if err := config.WritePrivate(path, []byte(sb.String())); err != nil {
		fmt.Println("Error:", disp(err.Error()))
		return
	}
	fmt.Println("Saved:", disp(path))
}

// readAttachFile reads a user-attached text file with the same
// protections as @file mentions (L4): the symlink target is what
// counts, not the innocent link name; gitignored files inside the
// project are refused; only regular files up to 64 KiB.
func readAttachFile(root, arg string) ([]byte, error) {
	if agent.Sensitive(arg) {
		return nil, fmt.Errorf("sensitive file refused")
	}
	path := expandHome(arg)
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	if agent.Sensitive(resolved) {
		return nil, fmt.Errorf("sensitive file refused (symlink target)")
	}
	if root != "" {
		if rel, err := filepath.Rel(root, resolved); err == nil &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
			if agent.Gitignored(root, rel, false) {
				return nil, fmt.Errorf("gitignored file refused (kept out of version control)")
			}
		}
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if fi.Size() > 65536 {
		return nil, fmt.Errorf("file too large (max 65536 bytes)")
	}
	b, err := os.ReadFile(resolved)
	if err != nil {
		return nil, err
	}
	for _, c := range b {
		if c == 0 {
			return nil, fmt.Errorf("not a text file. Only text files can be attached")
		}
	}
	return b, nil
}

func (a *App) cmdAttach(arg string) {
	if arg == "" {
		fmt.Println("Use: /attach <path to a text file>")
		return
	}
	b, err := readAttachFile(a.Root, arg)
	if err != nil {
		fmt.Println("Error:", disp(err.Error()))
		return
	}
	a.attachText = string(b)
	a.attachName = filepath.Base(arg)
	fmt.Println("Attached:", disp(a.attachName), "(sent with your next message)")
}
func (a *App) cmdStyle(arg string) {
	if arg == "" {
		fmt.Println("Style:", a.Style)
		fmt.Println("Set: /style warm | pro | full | bubbles | preview")
		return
	}
	if arg == "preview" {
		for _, name := range []string{"warm", "pro", "full", "bubbles"} {
			p := render.Styles[name]
			fmt.Printf("%s%s%s\n", p.Claude, name, render.Reset)
			fmt.Println(render.Markdown("**Hello.** Use `fopen` to read a file.\n\n- one\n- two", p, a.colorOn(), render.Width()))
			fmt.Println()
		}
		return
	}
	if _, ok := render.Styles[arg]; !ok {
		fmt.Println("Unknown style. Use warm, pro, full, bubbles or preview.")
		return
	}
	a.Style = arg
	config.LogSaveError("setting", config.Set("style", arg))
	fmt.Println("Style:", arg)
}
func (a *App) cmdTheme(arg string) {
	if arg == "" {
		fmt.Println("Theme:", a.Theme)
		fmt.Println("Set: /theme dark | light | ocean | off")
		return
	}
	if _, ok := render.Themes[arg]; !ok {
		fmt.Println("Unknown theme. Use dark, light, ocean or off.")
		return
	}
	a.Theme = arg
	config.LogSaveError("setting", config.Set("theme", arg))
	fmt.Println("Theme:", arg)
}
func (a *App) cmdModel(arg string) {
	if arg == "" {
		fmt.Println("Model:", orDefault(a.Model, "default"))
		fmt.Println("Set: /model <model-id>   Default: /model off   List: /model list")
		return
	}
	if arg == "list" {
		if a.client != nil {
			if org, err := a.resolveOrg(); err == nil {
				if models, err := a.client.Models(context.Background(), org); err == nil {
					for _, m := range models {
						state := m.MinimumTier
						if m.Disabled {
							state += ", disabled"
							if m.DisabledReason != "" {
								state += " (" + m.DisabledReason + ")"
							}
						} else if !m.InChatSelector {
							state += ", not in chat picker"
						}
						if m.Default {
							state += ", default"
						}
						fmt.Printf("  %-36s %-14s %s\n", disp(m.ID), disp(m.DisplayNameOrID()), disp(state))
					}
					fmt.Println("Live from Claude for this account.")
					return
				}
			}
		}
		for _, m := range Models {
			fmt.Println(" ", m)
		}
		fmt.Println("Fallback list; live catalog unavailable.")
		return
	}
	if arg == "off" {
		a.Model = ""
		config.LogSaveError("setting", config.Set("model", ""))
		fmt.Println("Model: default")
		return
	}
	a.Model = arg
	config.LogSaveError("setting", config.Set("model", arg))
	fmt.Println("Model:", arg)
}
func (a *App) cmdUsage() {
	org, err := a.resolveOrg()
	if err != nil {
		fmt.Println("Error:", disp(err.Error()))
		return
	}
	windows, err := a.client.Usage(context.Background(), org)
	if err != nil {
		fmt.Println("Usage unavailable:", disp(err.Error()))
		return
	}
	if len(windows) == 0 {
		fmt.Println("No usage data returned.")
		return
	}
	a.applyUsageWindows(windows)
	for _, w := range windows {
		bar := usageBar(w.Percent)
		reset := ""
		if w.ResetsAt != "" {
			if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil {
				reset = " resets " + t.Local().Format("Mon 15:04") + " (in " + countdown(time.Until(t)) + ")"
			}
		}
		fmt.Printf("  %-12s %s %.0f%%%s\n", disp(w.Name), bar, w.Percent, reset)
	}
}
func usageBar(pct float64) string {
	filled := int(pct / 10)
	if filled > 10 {
		filled = 10
	}
	if filled < 0 {
		filled = 0
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", 10-filled)
}
func countdown(d time.Duration) string {
	if d < 0 {
		return "now"
	}
	if d > 24*time.Hour {
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
	if d > time.Hour {
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}
func (a *App) cmdAccount() {
	orgs, err := a.client.Organizations(context.Background())
	if err != nil {
		fmt.Println("Error:", disp(err.Error()))
		return
	}
	fmt.Println("Account:", a.accountKey())
	for _, o := range orgs {
		if len(o.Capabilities) > 0 {
			fmt.Println("Capabilities:", disp(strings.Join(o.Capabilities, ", ")))
		}
		if o.Plan != "" {
			fmt.Println("Plan:", disp(o.Plan))
		}
		if o.RateLimit != "" {
			fmt.Println("Rate limit tier:", disp(o.RateLimit))
		}
	}
	a.cmdUsage()
}
func (a *App) cmdSettings() {
	fmt.Println("Account:", a.accountKey())
	fmt.Println("Style:", a.Style, " Theme:", a.Theme)
	fmt.Println("Model:", orDefault(a.Model, "default"))
	fmt.Println("Think:", a.Think, " Effort:", orDefault(a.Effort, "off"))
	fmt.Println("Pool:", onOff(accounts.Enabled()), " Autoswitch:", onOff(accounts.AutoswitchEnabled()))
	if a.Proxy != "" {
		fmt.Println("Proxy:", transport.MaskProxy(a.Proxy))
	} else {
		fmt.Println("Proxy: off")
	}
	fmt.Println("Project:", onOff(a.Project))
}
func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
func (a *App) cmdAccounts(arg string) {
	names := transport.ListAccounts()
	if arg == "" {
		if len(names) == 0 {
			fmt.Println("No accounts found. Run setup first.")
			return
		}
		for _, n := range names {
			marker := ""
			if n == a.Account {
				marker = " *"
			}
			fmt.Println(" ", n+marker)
		}
		return
	}
	if !contains(names, arg) {
		fmt.Printf("Error: account %q not found. Run setup first.\n", arg)
		return
	}
	if err := a.switchTo(arg); err != nil {
		fmt.Println("Error:", disp(err.Error()))
		return
	}
	accounts.MarkPosition(arg)
	fmt.Println("Account:", arg)
	if len(a.trans.Pairs) > 0 {
		fmt.Println(a.dim("Context will carry over with your next message."))
	}
}
func (a *App) cmdProxy(arg string) {
	if arg == "" {
		if a.Proxy == "" {
			fmt.Println("Proxy: off")
		} else {
			fmt.Println("Proxy:", transport.MaskProxy(a.Proxy))
		}
		fmt.Println("Set: /proxy socks5h://127.0.0.1:1080   Off: /proxy off")
		return
	}
	if arg == "off" {
		a.Proxy = ""
		config.LogSaveError("proxy setting", transport.SaveProxy("off"))
		if a.client != nil {
			if err := a.client.SetProxy(""); err != nil {
				fmt.Println("Error:", disp(err.Error()))
				return
			}
		}
		fmt.Println("Proxy: off")
		if a.client != nil && a.client.WarpMode == transport.WarpOn {
			// Clearing the proxy restores WARP egress (C-31);
			// say so instead of implying a direct connection.
			fmt.Println("WARP is on, so traffic still goes through WARP.")
		}
		return
	}
	if !transport.ValidProxy(arg) {
		fmt.Println("Error: bad proxy address. Use socks5h://127.0.0.1:1080 or http://host:port.")
		return
	}
	a.Proxy = arg
	config.LogSaveError("proxy setting", transport.SaveProxy(arg))
	if a.client != nil {
		if err := a.client.SetProxy(arg); err != nil {
			fmt.Println("Error:", disp(err.Error()))
			return
		}
	}
	fmt.Println("Proxy:", transport.MaskProxy(arg))
}
func (a *App) cmdPool(arg string) {
	fields := strings.Fields(arg)
	sub := ""
	if len(fields) > 0 {
		sub = fields[0]
	}
	rest := []string{}
	if len(fields) > 1 {
		rest = fields[1:]
	}
	switch sub {
	case "on", "off":
		config.LogSaveError("setting", config.Set("pool", sub))
		fmt.Println("Pool:", sub)
	case "quiet":
		if len(rest) == 1 && (rest[0] == "on" || rest[0] == "off") {
			config.LogSaveError("setting", config.Set("pool_quiet", rest[0]))
			fmt.Println("Pool quiet:", rest[0])
		} else {
			fmt.Println("Pool quiet:", orDefault(config.Get("pool_quiet"), "off"))
			fmt.Println("Set: /pool quiet on | off")
		}
	case "order":
		if len(rest) == 0 {
			fmt.Println("Pool order:", strings.Join(a.pool.Order(), " "))
			fmt.Println("Set: /pool order <name> <name> ...")
			return
		}
		saved := transport.ListAccounts()
		seen := map[string]bool{}
		for _, n := range rest {
			if !contains(saved, n) || seen[n] {
				fmt.Println("Error: use saved account names, each once. See /accounts.")
				return
			}
			seen[n] = true
		}
		a.pool.OrderCfg = strings.Join(rest, " ")
		config.LogSaveError("setting", config.Set("pool_order", a.pool.OrderCfg))
		fmt.Println("Pool order:", strings.Join(a.pool.Order(), " "))
	case "list", "":
		fmt.Println("Pool:", onOff(accounts.Enabled()))
		fmt.Println("Pool quiet:", orDefault(config.Get("pool_quiet"), "off"))
		var cells []string
		now := time.Now().Unix()
		for _, name := range a.pool.Order() {
			marker := ""
			if name == a.Account {
				marker = " *"
			}
			until := accounts.LimitedUntil(name)
			if until > now {
				cells = append(cells, fmt.Sprintf("%s%s (limited until %s)", name, marker, time.Unix(until, 0).Format("15:04")))
			} else {
				cells = append(cells, name+marker)
			}
		}
		fmt.Println("Order:", strings.Join(cells, "  "))
		fmt.Println("Set: /pool on | off | order <names...> | quiet on|off")
	default:
		fmt.Println("Unknown value. Use on, off, list, order or quiet.")
	}
}
func (a *App) cmdAutoswitch(arg string) {
	if arg == "" {
		fmt.Println("Autoswitch:", onOff(accounts.AutoswitchEnabled()))
		fmt.Println("Set: /autoswitch on | off")
		return
	}
	if arg != "on" && arg != "off" {
		fmt.Println("Unknown value. Use on or off.")
		return
	}
	config.LogSaveError("setting", config.Set("autoswitch", arg))
	if arg == "off" {
		config.LogSaveError("setting", config.Set("pool", "off"))
	}
	fmt.Println("Autoswitch:", arg)
}
func (a *App) cmdList(arg, search string) {
	org, err := a.resolveOrg()
	if err != nil {
		fmt.Println("Error:", disp(err.Error()))
		return
	}
	convs, truncated, err := a.client.ListConversations(context.Background(), org)
	if err != nil {
		fmt.Println("Error:", disp(err.Error()))
		return
	}
	a.listed = nil
	showAll := arg == "all"
	// One config read for all titles/hidden flags, not two file
	// reads per conversation (C-36).
	cfg := config.Snapshot()
	titles := map[string]string{}
	for _, c := range convs {
		title := cfg["title_"+c.UUID]
		if title == "" {
			title = c.Name
		}
		if !showAll && cfg["hidden_"+c.UUID] == "1" {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(title), strings.ToLower(search)) {
			continue
		}
		a.listed = append(a.listed, c)
		titles[c.UUID] = title
	}
	if len(a.listed) == 0 {
		fmt.Println("No conversations found.")
		return
	}
	for i, c := range a.listed {
		title := titles[c.UUID]
		if title == "" {
			title = "(untitled)"
		}
		fmt.Printf("%3d. %s\n", i+1, disp(title))
	}
	if truncated {
		fmt.Printf("Showing the first %d conversations; older ones exist but are not listed.\n", len(convs))
	}
	fmt.Println("Open with /open <n>.")
}
func (a *App) listedAt(arg string) (transport.ConvSummary, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(arg))
	if err != nil || n < 1 || n > len(a.listed) {
		fmt.Println("Use /list first, then /open <n>.")
		return transport.ConvSummary{}, false
	}
	return a.listed[n-1], true
}
func (a *App) cmdOpen(arg string) {
	c, ok := a.listedAt(arg)
	if !ok {
		return
	}
	a.conv = c.UUID
	a.convTitle = config.Get("title_" + c.UUID)
	if a.convTitle == "" {
		a.convTitle = c.Name
	}
	a.persistLast()
	// load transcript from server
	org, err := a.resolveOrg()
	if err == nil {
		msgs, _, err := a.client.GetConversation(context.Background(), org, c.UUID)
		if err == nil {
			a.trans.Clear()
			var pending string
			for _, m := range msgs {
				if m.Sender == "human" {
					pending = m.Text
				} else {
					a.trans.Pairs = append(a.trans.Pairs, session.Pair{User: pending, Reply: m.Text})
					pending = ""
				}
			}
			a.trans.Save()
		}
	}
	fmt.Println("Opened:", disp(orDefault(a.convTitle, "(untitled)")))
}
func (a *App) cmdRename(arg string) {
	fields := strings.Fields(arg)
	if len(fields) >= 2 {
		if c, ok := a.listedAt(fields[0]); ok {
			title := strings.TrimSpace(strings.TrimPrefix(arg, fields[0]))
			config.LogSaveError("setting", config.Set("title_"+c.UUID, strings.Join(strings.Fields(title), " ")))
			fmt.Println("Renamed (local only):", disp(title))
			return
		}
	}
	if a.conv == "" || arg == "" {
		fmt.Println("Use: /rename <title> in a conversation, or /rename <n> <title>.")
		return
	}
	a.convTitle = arg
	config.LogSaveError("setting", config.Set("title_"+a.conv, strings.Join(strings.Fields(arg), " ")))
	fmt.Println("Renamed (local only):", disp(arg))
}
func (a *App) cmdHide(arg string, hide bool) {
	target := a.conv
	if strings.TrimSpace(arg) != "" {
		c, ok := a.listedAt(arg)
		if !ok {
			return
		}
		target = c.UUID
	}
	if target == "" {
		fmt.Println("No conversation selected.")
		return
	}
	if hide {
		config.LogSaveError("setting", config.Set("hidden_"+target, "1"))
		fmt.Println("Hidden (local only). Nothing was deleted online.")
	} else {
		config.LogSaveError("setting", config.Set("hidden_"+target, ""))
		fmt.Println("Shown again.")
	}
}

var _ = sort.Strings

func isNetworkErr(err error) bool {
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "network") || strings.Contains(m, "timeout") ||
		strings.Contains(m, "deadline") || strings.Contains(m, "unreachable")
}
