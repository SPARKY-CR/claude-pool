package commands

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"claude/internal/accounts"
	"claude/internal/config"
	"claude/internal/transport"
)

func writeTestAccount(name, session string) error {
	return config.WritePrivate(transport.AccountFile(name), []byte(session))
}
func setTestEmail(name, email string) { accounts.SetEmail(name, email) }

func fakeIO(hidden, visible []string) (*setupIO, *bytes.Buffer, *[]string) {
	out := &bytes.Buffer{}
	var visiblePrompts []string
	hi, vi := 0, 0
	u := &setupIO{
		out:   out,
		width: 44,
		readHidden: func(prompt string) string {
			if hi >= len(hidden) {
				return ""
			}
			v := hidden[hi]
			hi++
			return v
		},
		readVisible: func(prompt string) string {
			visiblePrompts = append(visiblePrompts, prompt)
			if vi >= len(visible) {
				return ""
			}
			v := visible[vi]
			vi++
			return v
		},
	}
	return u, out, &visiblePrompts
}

// Setup never asks for a proxy: the global one (set once with
// `claude proxy`) is shown masked and used for validation.
func TestSetupDoesNotAskProxyShowsGlobal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_URL", "")
	t.Setenv("CLAUDE_PROXY", "")
	if err := transport.SaveProxy("socks5h://user:secretpass@127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
	cookie := "<redacted>"
	u, out, prompts := fakeIO([]string{cookie, ""}, nil)
	_ = setupWithIO("test", "", u)
	s := out.String()
	for _, pr := range *prompts {
		if strings.Contains(pr, "Proxy:") {
			t.Fatalf("setup must not ask proxy per account, prompts=%v", *prompts)
		}
	}
	if strings.Contains(s, cookie) || strings.Contains(s, "secretpass") {
		t.Fatalf("secret printed:\n%s", s)
	}
	if !strings.Contains(s, "Global proxy: socks5h://127.0.0.1:1080") {
		t.Fatalf("masked global proxy not shown:\n%s", s)
	}
	for _, line := range strings.Split(s, "\n") {
		if len([]rune(line)) > 44 {
			t.Fatalf("line wider than 44: %q", line)
		}
	}
}

func TestSetupNoCookie(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	u, out, _ := fakeIO([]string{""}, nil)
	if err := setupWithIO("", "", u); err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(out.String(), "No cookie given") {
		t.Fatalf("unclear error:\n%s", out.String())
	}
}

func TestSetupBadProxy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_URL", "")
	u, out, _ := fakeIO([]string{"fake-session", ""}, nil)
	if err := setupWithIO("test", "ftp://user:secretpass@example.com:21", u); err == nil {
		t.Fatal("expected bad proxy error")
	}
	s := out.String()
	if strings.Contains(s, "secretpass") {
		t.Fatal("proxy credentials printed")
	}
	if !strings.Contains(s, "Bad proxy address") {
		t.Fatalf("unclear error:\n%s", s)
	}
}

func TestResolveSetupNameEmailDuplicateAndCollision(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Legacy account with known email: duplicate updates it.
	if err := writeTestAccount("test", "old-session"); err != nil {
		t.Fatal(err)
	}
	setTestEmail("test", "alice@example.com")
	name, updated := resolveSetupName("", "alice@example.com", "org-1", "new-session", "")
	if name != "test" || !updated {
		t.Fatalf("duplicate = %q updated=%v", name, updated)
	}
	// New email gets email-derived name, no prompt involved.
	name, updated = resolveSetupName("", "bob@example.com", "org-2", "bob-session", "")
	if name != "bob_example_com" || updated {
		t.Fatalf("new = %q updated=%v", name, updated)
	}
	// Collision with unknown different account never overwrites.
	if err := writeTestAccount("carol_example_com", "other-session"); err != nil {
		t.Fatal(err)
	}
	setTestEmail("carol_example_com", "someone-else@example.com")
	name, updated = resolveSetupName("", "carol@example.com", "org-3", "carol-session", "")
	if name == "carol_example_com" || updated {
		t.Fatalf("collision = %q updated=%v", name, updated)
	}
}

// Regression: stale saved proxy + WARP auto in setup. Blank proxy
// answer must clear the saved proxy so validation's Cloudflare
// block retries through WARP and the account is saved.
func TestSetupWarpAutoClearsStaleProxyAndSaves(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	// Direct route: Cloudflare block. WARP sidecar route: orgs +
	// bootstrap success (fake email only).
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte("<title>Just a moment...</title> challenge-platform"))
	}))
	defer direct.Close()
	warpSidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// The sidecar envelope carries the target URL in the body;
		// answer by call order instead: orgs first, bootstrap next.
		if strings.Contains(r.URL.Path, "forward") {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "bootstrap") {
				w.Write([]byte(`{"account":{"email_address":"alice@example.com"},"model_selector_config":[{"id":"chat","models":[{"id":"claude-sonnet-9-9","name":"Sonnet","section":"main"}]}],"model_selector_state":[{"id":"chat","model":"claude-sonnet-9-9"}]}`))
				return
			}
		}
		w.Write([]byte(`[{"uuid":"org-1","capabilities":["chat"]}]`))
	}))
	defer warpSidecar.Close()
	t.Setenv("CLAUDE_BASE_URL", direct.URL)
	t.Setenv("CLAUDE_IMPERSONATE_URL", "off")
	t.Setenv("CLAUDE_WARP_IMPERSONATE_URL", warpSidecar.URL)
	// Reachable WARP proxy endpoint (TCP answers; sidecar does egress).
	t.Setenv("CLAUDE_WARP_PROXY", "socks5h://"+strings.TrimPrefix(warpSidecar.URL, "http://"))
	t.Setenv("CLAUDE_PROXY", "")
	// Saved global proxy; explicit --proxy off clears it once.
	if err := transport.SaveProxy("http://127.0.0.1:9"); err != nil {
		t.Fatal(err)
	}
	u, out, _ := fakeIO(
		[]string{"sk-ant-fake-session", ""},
		[]string{"auto"}, // WARP auto only; setup asks no proxy
	)
	if err := setupWithIO("", "off", u); err != nil {
		t.Fatalf("setup must save via WARP retry: %v\n%s", err, out.String())
	}
	if got := transport.ResolveProxy(""); got != "" {
		t.Fatalf("stale proxy not cleared: %q", got)
	}
	if _, err := os.Stat(transport.AccountFile("alice_example_com")); err != nil {
		t.Fatalf("account not saved by email: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Setup complete") {
		t.Fatalf("missing completion:\n%s", out.String())
	}
}

// WARP on with an unreachable proxy: clear early error, no save,
// no misleading cf_clearance advice.
func TestSetupWarpOnUnreachableClearError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_URL", "off")
	t.Setenv("CLAUDE_WARP_PROXY", "socks5h://127.0.0.1:1")
	t.Setenv("CLAUDE_PROXY", "")
	u, out, _ := fakeIO(
		[]string{"sk-ant-fake-session", ""},
		[]string{"on", ""}, // WARP on, keep endpoint
	)
	err := setupWithIO("", "", u)
	if err == nil || !strings.Contains(err.Error(), "WARP proxy unreachable") {
		t.Fatalf("want clear WARP error, got %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "cf_clearance") {
		t.Fatalf("misleading cf_clearance advice:\n%s", out.String())
	}
	if names := transport.ListAccounts(); len(names) != 0 {
		t.Fatalf("nothing must be saved, got %v", names)
	}
}
