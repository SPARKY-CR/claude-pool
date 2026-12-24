package redact

import (
	"strings"
	"testing"
)

func TestTextRedactsCredentialShapes(t *testing.T) {
	cases := []string{
		"api_key = fakevalue123456",
		`ANTHROPIC_API_KEY="sk-ant-fakefakefakefake1234"`,
		"Authorization: Bearer fake.token.value123",
		"Cookie: sessionKey=fake-session-value; other=1",
		"cf_clearance=fake-clearance-value",
		"password: hunter2hunter2",
		"token=ghp_fakefakefakefakefake1234",
		"aws AKIAFAKEFAKEFAKEFAKE here",
		"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturepart123",
		"proxy socks5h://user:pass123@127.0.0.1:1080",
		"-----BEGIN PRIVATE KEY-----\nfakefake\n-----END PRIVATE KEY-----",
		"local key sk-local-0123456789abcdef0123456789abcdef",
	}
	for _, in := range cases {
		out := Text(in)
		if !strings.Contains(out, Marker) {
			t.Errorf("not redacted: %q -> %q", in, out)
		}
		for _, leaked := range []string{"fakevalue", "fake-session", "fake-clearance", "hunter2", "pass123", "fakefake\n"} {
			if strings.Contains(out, leaked) {
				t.Errorf("leaked %q in %q", leaked, out)
			}
		}
		if !LooksSecret(in) {
			t.Errorf("LooksSecret false for %q", in)
		}
	}
}

func TestTextKeepsOrdinaryText(t *testing.T) {
	// Both ways: hashes, UUIDs, paths, model ids and ordinary
	// commands are not secrets and must survive verbatim, or
	// memory/anchors lose the exact material they exist to keep.
	keep := []string{
		"git checkout 8ee1dc8deadbeefcafe0123456789abcdef01234",
		"conversation 11111111-2222-3333-4444-555555555555 done",
		"run go test ./internal/gateway/ -run TestHealth",
		"model claude-sonnet-4-5 in internal/gateway/memory.go",
		"the token budget is 4096 and the secret to speed is caching",
		"passwords must be at least 12 characters (policy note)",
	}
	for _, in := range keep {
		if out := Text(in); out != in {
			t.Errorf("ordinary text changed: %q -> %q", in, out)
		}
	}
}

func TestTextRedactsPrefixedEnvNames(t *testing.T) {
	for _, in := range []string{
		"MY_API_TOKEN=plainvalue123", "ANTHROPIC_API_KEY=plainvalue123",
		"export AWS_SECRET_ACCESS_KEY=plainvalue123",
	} {
		if out := Text(in); strings.Contains(out, "plainvalue123") {
			t.Errorf("prefixed env secret leaked: %q -> %q", in, out)
		}
	}
}
