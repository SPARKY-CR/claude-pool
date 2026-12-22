package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/transport"
)

type fakeRunner struct {
	limited      map[string]bool
	status       map[string]int // per-account error status (401/403/404...)
	reply        string
	replies      []string // queued replies, consumed in order
	calls        []string
	prompt       string
	prompts      []string
	convs        []string // ConversationID seen per call
	parents      []string // ParentUUID seen per call
	models       []string // Model seen per call
	catalog      map[string][]transport.ModelInfo
	catalogErr   error
	catalogCalls int
	usagePct     map[string]float64 // per-account max percent (default 42)
	resetTime    int64              // 0 = +1h, -1 = unknown
	retryAfter   string             // Retry-After on 429 errors
}

func (f *fakeRunner) Run(ctx context.Context, account string, req CoreRequest, onText func(string)) (Result, error) {
	f.calls = append(f.calls, account)
	f.prompt = req.Prompt
	f.prompts = append(f.prompts, req.Prompt)
	f.convs = append(f.convs, req.ConversationID)
	f.parents = append(f.parents, req.ParentUUID)
	f.models = append(f.models, req.Model)
	conv := req.ConversationID
	if conv == "" {
		conv = "conv-" + account
	}
	if f.limited[account] {
		// Like the real runner: the created conversation id is
		// reported even though the send failed (orphan tracking).
		return Result{ConvID: conv}, &transport.Error{
			Status: 429, Msg: "Rate limit reached.", RetryAfter: f.retryAfter}
	}
	if st := f.status[account]; st != 0 {
		return Result{ConvID: conv}, &transport.Error{Status: st, Msg: "fake error"}
	}
	reply := f.reply
	if len(f.replies) > 0 {
		reply = f.replies[0]
		f.replies = f.replies[1:]
	}
	if onText != nil {
		onText(reply)
	}
	return Result{Text: reply, Thinking: "thinking text", ConvID: conv,
		ParentUUID: "parent-" + account + "-" + strconv.Itoa(len(f.calls))}, nil
}

func (f *fakeRunner) Models(ctx context.Context, account string) ([]transport.ModelInfo, error) {
	f.catalogCalls++
	if f.catalogErr != nil {
		return nil, f.catalogErr
	}
	return f.catalog[account], nil
}

func (f *fakeRunner) ResetTime(ctx context.Context, account string) int64 {
	if f.resetTime == -1 {
		return 0
	}
	if f.resetTime != 0 {
		return f.resetTime
	}
	return time.Now().Add(time.Hour).Unix()
}

func (f *fakeRunner) Usage(ctx context.Context, account string) ([]transport.UsageWindow, error) {
	pct := 42.0
	if v, ok := f.usagePct[account]; ok {
		pct = v
	}
	reset := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return []transport.UsageWindow{
		{Name: "five_hour", Percent: pct, ResetsAt: reset},
		{Name: "seven_day", Percent: 10, ResetsAt: reset},
	}, nil
}

func setupHome(t *testing.T, names ...string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// In-gateway 429 retries default to real backoff waits;
	// tests opt in explicitly with their own values.
	t.Setenv("CLAUDE_429_RETRY_SECONDS", "off")
	for _, n := range names {
		err := os.WriteFile(filepath.Join(home, ".claude_session_key_"+n),
			[]byte("fake-cookie-value"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func testServer(runner Runner) *Server {
	return &Server{APIKey: "test-key", Runner: runner, Pool: &accounts.Pool{}}
}

func post(t *testing.T, srv *Server, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestAuthRejection(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{reply: "hi"})
	rec := post(t, srv, "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, "")
	if rec.Code != 401 {
		t.Fatalf("no key: got %d", rec.Code)
	}
	rec = post(t, srv, "/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, "wrong")
	if rec.Code != 401 {
		t.Fatalf("wrong key: got %d", rec.Code)
	}
}

func TestModels(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{})
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-api-key", "test-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), Models[0]) {
		t.Fatalf("models: %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatNonStream(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{reply: "Hello there"}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions",
		`{"model":"claude-sonnet-4-5-20250929","messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}]}`,
		"test-key")
	if rec.Code != 200 {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Choices) != 1 || out.Choices[0].Message.Content != "Hello there" || out.Choices[0].Finish != "stop" {
		t.Fatalf("bad completion: %s", rec.Body.String())
	}
	if !strings.Contains(fr.prompt, "Be brief.") || !strings.Contains(fr.prompt, "User: hi") {
		t.Fatalf("prompt missing context: %q", fr.prompt)
	}
}

func TestChatStream(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{reply: "streamed"})
	rec := post(t, srv, "/v1/chat/completions",
		`{"stream":true,"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `"content":"streamed"`) ||
		!strings.Contains(body, `"finish_reason":"stop"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream: %d %s", rec.Code, body)
	}
}

func TestPoolFailoverOn429(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{limited: map[string]bool{"a1": true, "a2": false}, reply: "from second"}
	// a1 least recently used first: both seq 0, order a1,a2 -> pick a1.
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from second") {
		t.Fatalf("failover: %d %s calls=%v", rec.Code, rec.Body.String(), fr.calls)
	}
	if len(fr.calls) != 2 {
		t.Fatalf("expected 2 attempts, got %v", fr.calls)
	}
}

func TestAllLimited429(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{limited: map[string]bool{"a1": true, "a2": true}}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), "rate_limit") {
		t.Fatalf("all limited: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After")
	}
}

func TestToolCallRoundTrip(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{reply: "```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}\n```"}
	srv := testServer(fr)
	body := `{"messages":[{"role":"user","content":"read it"}],
		"tools":[{"type":"function","function":{"name":"read_file","description":"Read a file",
		"parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`
	rec := post(t, srv, "/v1/chat/completions", body, "test-key")
	if rec.Code != 200 {
		t.Fatalf("tool: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Choices []struct {
			Message struct {
				ToolCalls []oaToolCall `json:"tool_calls"`
			} `json:"message"`
			Finish string `json:"finish_reason"`
		} `json:"choices"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Choices[0].Finish != "tool_calls" || len(out.Choices[0].Message.ToolCalls) != 1 ||
		out.Choices[0].Message.ToolCalls[0].Function.Name != "read_file" ||
		!strings.Contains(out.Choices[0].Message.ToolCalls[0].Function.Arguments, "main.go") {
		t.Fatalf("bad tool call: %s", rec.Body.String())
	}
	if !strings.Contains(fr.prompt, "read_file") || !strings.Contains(fr.prompt, "TOOL_CALL") {
		t.Fatalf("tool protocol missing from prompt: %q", fr.prompt)
	}
}

func TestAnthropicMessages(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{reply: "```tool_call\n{\"name\":\"run\",\"arguments\":{\"cmd\":\"ls\"}}\n```"})
	body := `{"model":"claude-sonnet-4-5-20250929","max_tokens":100,"system":"Be brief.",
		"messages":[{"role":"user","content":[{"type":"text","text":"list files"}]}],
		"tools":[{"name":"run","description":"Run a command","input_schema":{"type":"object"}}]}`
	rec := post(t, srv, "/v1/messages", body, "test-key")
	if rec.Code != 200 {
		t.Fatalf("anthropic: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Type    string `json:"type"`
		Stop    string `json:"stop_reason"`
		Content []struct {
			Type  string         `json:"type"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Type != "message" || out.Stop != "tool_use" || len(out.Content) != 1 ||
		out.Content[0].Type != "tool_use" || out.Content[0].Input["cmd"] != "ls" {
		t.Fatalf("bad anthropic reply: %s", rec.Body.String())
	}
}

func TestAnthropicStreamAndErrorShape(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{reply: "hello"})
	rec := post(t, srv, "/v1/messages",
		`{"stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	body := rec.Body.String()
	for _, want := range []string{"event: message_start", "text_delta", "event: message_stop"} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q: %s", want, body)
		}
	}
	rec = post(t, srv, "/v1/messages", `{"messages":[]}`, "")
	if rec.Code != 401 || !strings.Contains(rec.Body.String(), `"type":"error"`) {
		t.Fatalf("anthropic error shape: %d %s", rec.Code, rec.Body.String())
	}
}

func TestParseToolCallsDefensive(t *testing.T) {
	text, calls := parseToolCalls("before\n```tool_call\n{\"name\":\"x\",\"arguments\":\"{\\\"a\\\":1}\"}\n```\nafter")
	if len(calls) != 1 || calls[0].Arguments != `{"a":1}` || !strings.Contains(text, "before") {
		t.Fatalf("parse: %q %+v", text, calls)
	}
	text, calls = parseToolCalls("```tool_call\nnot json\n```")
	if len(calls) != 0 || !strings.Contains(text, "not json") {
		t.Fatalf("malformed should stay text: %q %+v", text, calls)
	}
}

// Regression: agents send API model ids, which the Claude web endpoint
// rejects with HTTP 400. The gateway maps them to the newest live
// catalog model of the same family, never the raw API id.
func TestGatewayMapsAPIModelToLiveFamily(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{reply: "ok"}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions",
		`{"model":"claude-sonnet-4-5-20250929","messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("code %d body %s", rec.Code, rec.Body.String())
	}
	if len(fr.models) != 1 || !strings.Contains(fr.models[0], "sonnet") || fr.models[0] == "claude-sonnet-4-5-20250929" {
		t.Fatalf("web model sent: %q, want live sonnet id", fr.models)
	}
	if !strings.Contains(rec.Body.String(), "claude-sonnet-4-5-20250929") {
		t.Fatalf("requested model should be echoed: %s", rec.Body.String())
	}
}
