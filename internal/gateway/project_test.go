package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"claude/internal/transport"
)

type fakeProjectRunner struct {
	fakeRunner
	ensureCalls int
	ensureErr   error
	headers     []string
	projects    []string
}

func (f *fakeProjectRunner) EnsureProject(ctx context.Context, account, header, hash string) (string, bool, error) {
	f.ensureCalls++
	f.headers = append(f.headers, header)
	if f.ensureErr != nil {
		return "", false, f.ensureErr
	}
	return "proj-" + account, f.ensureCalls == 1, nil
}

func (f *fakeProjectRunner) Run(ctx context.Context, account string, req CoreRequest, onText func(string)) (Result, error) {
	f.projects = append(f.projects, req.ProjectUUID)
	return f.fakeRunner.Run(ctx, account, req, onText)
}

const projectBody = `{"messages":[
 {"role":"system","content":"You are Hermes. SECRET_RULE_XYZ"},
 {"role":"user","content":"hello"}],
 "tools":[{"type":"function","function":{"name":"read_file",
   "description":"Read a file. Long extra explanation that should be slimmed away from the seeded header entirely.",
   "parameters":{"type":"object","properties":{"path":{"type":"string","description":"the path","default":"/tmp","examples":["/etc/hosts"]}},"required":["path"]}}}]}`

func TestProjectModeHeadlessPrompt(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeProjectRunner{fakeRunner: fakeRunner{reply: "hi"}}
	srv := testServer(fr)
	on := true
	srv.ProjectMode = &on
	rec := post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	if rec.Code != 200 {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if len(fr.projects) == 0 || fr.projects[0] != "proj-a1" {
		t.Fatalf("project not passed: %v", fr.projects)
	}
	if strings.Contains(fr.prompt, "SECRET_RULE_XYZ") || strings.Contains(fr.prompt, "read_file") {
		t.Fatalf("header resent in prompt: %s", fr.prompt)
	}
	if !strings.Contains(fr.headers[0], "SECRET_RULE_XYZ") {
		t.Fatal("header not seeded")
	}
	if strings.Contains(fr.headers[0], "slimmed away") || strings.Contains(fr.headers[0], "/etc/hosts") {
		t.Fatalf("header not slimmed: %s", fr.headers[0])
	}
	// Second identical request: cache hit, no new ensure call.
	post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	if fr.ensureCalls != 1 {
		t.Fatalf("ensure calls = %d, want 1 (cache)", fr.ensureCalls)
	}
}

func TestProjectFallbackOnError(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeProjectRunner{
		fakeRunner: fakeRunner{reply: "hi"},
		ensureErr:  errors.New("project api down"),
	}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	if !strings.Contains(fr.prompt, "SECRET_RULE_XYZ") {
		t.Fatal("fallback must send full header")
	}
	if len(fr.projects) > 0 && fr.projects[0] != "" {
		t.Fatal("fallback must not set project")
	}
}

func TestProjectModeOff(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeProjectRunner{fakeRunner: fakeRunner{reply: "hi"}}
	srv := testServer(fr)
	off := false
	srv.ProjectMode = &off
	post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	if fr.ensureCalls != 0 || !strings.Contains(fr.prompt, "SECRET_RULE_XYZ") {
		t.Fatal("project mode off must keep old behavior")
	}
}

func TestSlimToolsKeepsSchemaCore(t *testing.T) {
	tools := []Tool{{Name: "x", Description: "First sentence. Second sentence here.",
		Schema: json.RawMessage(`{"type":"object","title":"T","properties":{"a":{"type":"string","enum":["y"],"default":"y"}},"required":["a"]}`)}}
	out := slimTools(tools)
	if out[0].Description != "First sentence." {
		t.Fatalf("desc = %q", out[0].Description)
	}
	s := string(out[0].Schema)
	for _, keep := range []string{`"required"`, `"enum"`, `"type":"string"`} {
		if !strings.Contains(s, keep) {
			t.Fatalf("schema lost %s: %s", keep, s)
		}
	}
	for _, drop := range []string{"default", "title"} {
		if strings.Contains(s, drop) {
			t.Fatalf("schema kept %s: %s", drop, s)
		}
	}
}

func TestRotationPromptHeadless(t *testing.T) {
	prior := []Turn{{Role: "user", Text: "goal text"}}
	delta := []Turn{{Role: "user", Text: "next"}}
	p := buildRotationPromptHead("", prior, delta, "")
	if strings.Contains(p, "System instructions") {
		t.Fatal("rotation seed must not carry header in project mode")
	}
	if !strings.Contains(p, "next") {
		t.Fatal("rotation seed lost delta")
	}
}

func TestProjectHeaderTooLargeFallsBack(t *testing.T) {
	setupHome(t, "a1")
	t.Setenv("CLAUDE_PROJECT_HEADER_MAX_CHARS", "10")
	fr := &fakeProjectRunner{fakeRunner: fakeRunner{reply: "hi"}}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	if fr.ensureCalls != 0 {
		t.Fatal("oversized header must not be seeded")
	}
	if !strings.Contains(fr.prompt, "SECRET_RULE_XYZ") {
		t.Fatal("fallback must send full header")
	}
}

func TestProjectCacheExpires(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeProjectRunner{fakeRunner: fakeRunner{reply: "hi"}}
	srv := testServer(fr)
	on := true
	srv.ProjectMode = &on
	post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	// Age every cache entry past the TTL: a deleted/renamed
	// project must be re-discovered, not trusted forever.
	srv.mu.Lock()
	for k, e := range srv.projectCache {
		e.at = e.at.Add(-projectCacheTTL - 1)
		srv.projectCache[k] = e
	}
	srv.mu.Unlock()
	post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	if fr.ensureCalls != 2 {
		t.Fatalf("ensure calls = %d, want 2 after expiry", fr.ensureCalls)
	}
}

func TestProjectNameSplitPerHeader(t *testing.T) {
	if projectNameForHash("abcdef123456") != "agent-gateway-abcdef12" {
		t.Fatal("split name wrong")
	}
	if !isGatewayProject("agent-gateway") || !isGatewayProject("agent-gateway-abcdef12") || isGatewayProject("my-project") {
		t.Fatal("gateway project detection wrong")
	}
}

// B12 regression: at the gateway-project cap a new header must
// error (full-header fallback), never take over another header's
// project and replace its header doc.
func TestRegressionProjectCapDoesNotOverwriteOtherHeader(t *testing.T) {
	atCap := []transport.Project{
		{UUID: "p-legacy", Name: "agent-gateway"},
		{UUID: "p-1", Name: "agent-gateway-11111111"},
		{UUID: "p-2", Name: "agent-gateway-22222222"},
		{UUID: "p-3", Name: "agent-gateway-33333333"},
		{UUID: "p-user", Name: "my-own-project"},
	}
	// New header at the cap: error, no project selected, no create.
	proj, create, err := decideGatewayProject(atCap, "agent-gateway-99999999", false, 4)
	if !errors.Is(err, errProjectCap) || create || proj.UUID != "" {
		t.Fatalf("at cap: proj=%+v create=%v err=%v, want errProjectCap", proj, create, err)
	}
	// Existing header at the cap still reuses its own project.
	proj, create, err = decideGatewayProject(atCap, "agent-gateway-22222222", false, 4)
	if err != nil || create || proj.UUID != "p-2" {
		t.Fatalf("existing at cap: proj=%+v create=%v err=%v", proj, create, err)
	}
	// Legacy project holding this exact header is reused at cap.
	proj, create, err = decideGatewayProject(atCap, "agent-gateway-99999999", true, 4)
	if err != nil || create || proj.UUID != "p-legacy" {
		t.Fatalf("legacy match at cap: proj=%+v create=%v err=%v", proj, create, err)
	}
	// Below the cap a new header creates its own project.
	proj, create, err = decideGatewayProject(atCap[:2], "agent-gateway-99999999", false, 4)
	if err != nil || !create || proj.UUID != "" {
		t.Fatalf("below cap: proj=%+v create=%v err=%v, want create", proj, create, err)
	}
}
