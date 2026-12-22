package commands

import (
	"bytes"
	"strings"
	"testing"
)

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

func TestSetupProxyVisibleAndMasked(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_IMPERSONATE_URL", "")
	cookie := "sk-ant-fake-cookie-value-1234567890"
	u, out, prompts := fakeIO(
		[]string{cookie, ""},
		[]string{"socks5h://user:secretpass@127.0.0.1:1080"},
	)
	// Validation will fail (fake cookie / no network), but the UI flow
	// up to validation is what we assert.
	_ = setupWithIO("test", "", u)
	s := out.String()
	if len(*prompts) == 0 || !strings.Contains((*prompts)[0], "Proxy:") {
		t.Fatalf("proxy must use the visible input path, prompts=%v", *prompts)
	}
	if !strings.Contains(s, "Cookie received (hidden,") {
		t.Fatalf("missing cookie confirmation:\n%s", s)
	}
	if strings.Contains(s, cookie) {
		t.Fatal("cookie value printed")
	}
	if strings.Contains(s, "secretpass") || strings.Contains(s, "user:secretpass") {
		t.Fatalf("proxy credentials printed:\n%s", s)
	}
	if !strings.Contains(s, "Proxy set: socks5h://127.0.0.1:1080") {
		t.Fatalf("masked proxy not shown:\n%s", s)
	}
	if !strings.Contains(s, "socks5h://host:port") {
		t.Fatalf("proxy format hint missing:\n%s", s)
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
	u, out, _ := fakeIO(
		[]string{"sk-ant-fake-cookie-value-1234567890", ""},
		[]string{"ftp://user:secretpass@example.com:21"},
	)
	if err := setupWithIO("test", "", u); err == nil {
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
