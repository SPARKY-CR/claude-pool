package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func postHeader(t *testing.T, srv *Server, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestSessionAffinityDelta(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{replies: []string{"first answer", "second answer"}}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"first question"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	rec = post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"first question"},`+
			`{"role":"assistant","content":"first answer"},{"role":"user","content":"second question"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("second: %d %s", rec.Code, rec.Body.String())
	}
	if len(fr.prompts) != 2 {
		t.Fatalf("calls: %v", fr.calls)
	}
	delta := fr.prompts[1]
	if !strings.Contains(delta, "second question") {
		t.Fatalf("delta missing new turn: %q", delta)
	}
	for _, old := range []string{"Be brief.", "first question", "first answer"} {
		if strings.Contains(delta, old) {
			t.Fatalf("delta re-sent old context %q: %q", old, delta)
		}
	}
	if fr.convs[1] != "conv-a1" {
		t.Fatalf("second request did not reuse conversation: %v", fr.convs)
	}
	// Session map persisted privately, hashes only (no content).
	info, err := os.Stat(filepath.Join(os.Getenv("HOME"), sessionsFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("sessions file mode %v, want 600", info.Mode().Perm())
	}
	b, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), sessionsFile))
	if strings.Contains(string(b), "first question") {
		t.Fatal("session file stores conversation content")
	}
}

func TestSessionForkFallsBackToFull(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{replies: []string{"answer one", "answer two"}}
	srv := testServer(fr)
	hdr := map[string]string{"X-Session-Id": "sess-1"}
	postHeader(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"system","content":"Sys."},{"role":"user","content":"original"}]}`, hdr)
	// Same session id but rewritten history: fork, must send full context.
	rec := postHeader(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"system","content":"Sys."},{"role":"user","content":"rewritten"},`+
			`{"role":"assistant","content":"other"},{"role":"user","content":"next"}]}`, hdr)
	if rec.Code != 200 {
		t.Fatalf("fork: %d %s", rec.Code, rec.Body.String())
	}
	if fr.convs[1] != "" {
		t.Fatalf("fork reused old conversation: %v", fr.convs)
	}
	for _, want := range []string{"Sys.", "rewritten", "next"} {
		if !strings.Contains(fr.prompts[1], want) {
			t.Fatalf("fork prompt missing %q: %q", want, fr.prompts[1])
		}
	}
}

func TestSwitchRecapOnceThenDelta(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{replies: []string{"answer one", "answer two", "answer three"}}
	srv := testServer(fr)
	post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"q1"}]}`, "test-key")
	if fr.calls[0] != "a1" {
		t.Fatalf("first account: %v", fr.calls)
	}
	fr.limited = map[string]bool{"a1": true}
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"q1"},{"role":"assistant","content":"answer one"},`+
			`{"role":"user","content":"q2"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body.String())
	}
	// a1 tried (429), then a2 with recap + delta.
	if len(fr.calls) != 3 || fr.calls[2] != "a2" {
		t.Fatalf("switch calls: %v", fr.calls)
	}
	recap := fr.prompts[2]
	for _, want := range []string{"Context recap", "q1", "answer one", "q2"} {
		if !strings.Contains(recap, want) {
			t.Fatalf("recap missing %q: %q", want, recap)
		}
	}
	// Third request: delta only on a2, no recap again.
	rec = post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"q1"},{"role":"assistant","content":"answer one"},`+
			`{"role":"user","content":"q2"},{"role":"assistant","content":"answer two"},`+
			`{"role":"user","content":"q3"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("third: %d %s", rec.Code, rec.Body.String())
	}
	last := fr.prompts[len(fr.prompts)-1]
	if strings.Contains(last, "Context recap") || strings.Contains(last, "q1") ||
		!strings.Contains(last, "q3") {
		t.Fatalf("third request not pure delta: %q", last)
	}
	if fr.convs[len(fr.convs)-1] != "conv-a2" {
		t.Fatalf("third request conversation: %v", fr.convs)
	}
}

func TestToolValidationAndRepair(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{replies: []string{
		"<<<TOOL_CALL>>>\n{\"name\":\"nope\",\"arguments\":{}}\n<<<END_TOOL_CALL>>>",
		"<<<TOOL_CALL>>>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}\n<<<END_TOOL_CALL>>>",
	}}
	srv := testServer(fr)
	body := `{"messages":[{"role":"user","content":"read it"}],
		"tools":[{"type":"function","function":{"name":"read_file","description":"Read",
		"parameters":{"type":"object","required":["path"],
		"properties":{"path":{"type":"string"}},"additionalProperties":false}}}]}`
	rec := post(t, srv, "/v1/chat/completions", body, "test-key")
	if rec.Code != 200 {
		t.Fatalf("repair: %d %s", rec.Code, rec.Body.String())
	}
	if len(fr.calls) != 2 {
		t.Fatalf("expected one repair retry, calls=%v", fr.calls)
	}
	if !strings.Contains(fr.prompts[1], "Format repair") {
		t.Fatalf("repair prompt missing: %q", fr.prompts[1])
	}
	if strings.Contains(rec.Body.String(), "TOOL_CALL") {
		t.Fatalf("protocol leaked to client: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"finish_reason":"tool_calls"`) ||
		!strings.Contains(rec.Body.String(), "main.go") {
		t.Fatalf("repaired call missing: %s", rec.Body.String())
	}
}

func TestToolRepairFailureStripsProtocol(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{replies: []string{
		"<<<TOOL_CALL>>> not json <<<END_TOOL_CALL>>>",
		"still <<<TOOL_CALL>>> broken",
	}}
	srv := testServer(fr)
	body := `{"messages":[{"role":"user","content":"go"}],
		"tools":[{"type":"function","function":{"name":"run","description":"Run",
		"parameters":{"type":"object"}}}]}`
	rec := post(t, srv, "/v1/chat/completions", body, "test-key")
	if rec.Code != 200 {
		t.Fatalf("strip: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "TOOL_CALL") {
		t.Fatalf("protocol leaked after failed repair: %s", rec.Body.String())
	}
}

func TestValidateCallsSchema(t *testing.T) {
	tools := []Tool{{Name: "run", Schema: json.RawMessage(
		`{"type":"object","required":["cmd"],"properties":{"cmd":{"type":"string"},"n":{"type":"integer"}},"additionalProperties":false}`)}}
	cases := []struct {
		args string
		ok   bool
	}{
		{`{"cmd":"ls"}`, true},
		{`{"cmd":"ls","n":2}`, true},
		{`{}`, false},                     // missing required
		{`{"cmd":3}`, false},              // wrong type
		{`{"cmd":"ls","n":1.5}`, false},   // not integer
		{`{"cmd":"ls","extra":1}`, false}, // unknown field forbidden
		{`["ls"]`, false},                 // not an object
	}
	for _, c := range cases {
		problem := validateCalls([]ToolCall{{Name: "run", Arguments: c.args}}, tools)
		if (problem == "") != c.ok {
			t.Fatalf("args %s: problem=%q want ok=%v", c.args, problem, c.ok)
		}
	}
	if validateCalls([]ToolCall{{Name: "ghost", Arguments: "{}"}}, tools) == "" {
		t.Fatal("unknown tool accepted")
	}
}

func TestHistoryCompressionCap(t *testing.T) {
	var turns []Turn
	for i := 0; i < 200; i++ {
		turns = append(turns, Turn{Role: "user",
			Text: fmt.Sprintf("question %d %s", i, strings.Repeat("detail ", 100))})
		turns = append(turns, Turn{Role: "assistant",
			Text: fmt.Sprintf("answer %d %s", i, strings.Repeat("result ", 100))})
	}
	turns = append(turns, Turn{Role: "user", Text: "FINAL_QUESTION"})
	prompt := buildPrompt("System rules here.", nil, "", turns)
	if runeLen(prompt) > maxPromptChars {
		t.Fatalf("prompt over cap: %d > %d", runeLen(prompt), maxPromptChars)
	}
	for _, want := range []string{"System rules here.", "Earlier history compressed",
		"summarized", "FINAL_QUESTION"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("compressed prompt missing %q", want)
		}
	}
	// Recent turns verbatim, oldest only summarized.
	if !strings.Contains(prompt, "question 199") {
		t.Fatal("recent turn not verbatim")
	}
}

func TestOfficialFallbackOffByDefault(t *testing.T) {
	setupHome(t, "a1")
	t.Setenv("ANTHROPIC_API_KEY", "fake-official-key")
	t.Setenv("CLAUDE_OFFICIAL_FALLBACK", "")
	called := false
	official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Write([]byte(`{"content":[{"type":"text","text":"official"}]}`))
	}))
	defer official.Close()
	fr := &fakeRunner{status: map[string]int{"a1": 403}}
	srv := testServer(fr)
	srv.OfficialBase = official.URL
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 403 {
		t.Fatalf("fallback off: got %d %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("official API called while fallback disabled")
	}
}

func TestOfficialFallbackOnAuthBlocked(t *testing.T) {
	setupHome(t, "a1")
	var gotKey string
	official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"content":[{"type":"text","text":"from official"},` +
			`{"type":"tool_use","id":"toolu_1","name":"run","input":{"cmd":"ls"}}]}`))
	}))
	defer official.Close()
	fr := &fakeRunner{status: map[string]int{"a1": 401}}
	srv := testServer(fr)
	srv.OfficialEnabled = true
	srv.officialSet = true
	srv.OfficialKey = "fake-official-key"
	srv.OfficialBase = official.URL
	body := `{"messages":[{"role":"user","content":"list"}],
		"tools":[{"type":"function","function":{"name":"run","description":"Run",
		"parameters":{"type":"object"}}}]}`
	rec := post(t, srv, "/v1/chat/completions", body, "test-key")
	if rec.Code != 200 {
		t.Fatalf("fallback on: %d %s", rec.Code, rec.Body.String())
	}
	if gotKey != "fake-official-key" {
		t.Fatalf("official key header: %q", gotKey)
	}
	if !strings.Contains(rec.Body.String(), "from official") ||
		!strings.Contains(rec.Body.String(), `"finish_reason":"tool_calls"`) {
		t.Fatalf("official result not mapped: %s", rec.Body.String())
	}
}

func TestOfficialFallbackNotOnRateLimit(t *testing.T) {
	setupHome(t, "a1")
	called := false
	official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.Write([]byte(`{"content":[{"type":"text","text":"official"}]}`))
	}))
	defer official.Close()
	fr := &fakeRunner{limited: map[string]bool{"a1": true}}
	srv := testServer(fr)
	srv.OfficialEnabled = true
	srv.officialSet = true
	srv.OfficialKey = "fake-official-key"
	srv.OfficialBase = official.URL
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 429 {
		t.Fatalf("rate limit: got %d %s", rec.Code, rec.Body.String())
	}
	if called {
		t.Fatal("official API called on rate limit")
	}
}

func TestUsageHeaderAndEndpoint(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{reply: "hi"})
	// Usage is cached/background (N9): first reply triggers the
	// refresh, a later reply carries the header.
	post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	var h string
	for i := 0; i < 50; i++ {
		rec := post(t, srv, "/v1/chat/completions",
			`{"messages":[{"role":"user","content":"hi2"}]}`, "test-key")
		h = rec.Header().Get("X-Claude-Pool-Usage")
		if h != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(h, "account=a1") || !strings.Contains(h, "five_hour=42%") ||
		!strings.Contains(h, "resets_at=") {
		t.Fatalf("usage header: %q", h)
	}
	// Endpoint requires auth and labels real vs estimate.
	req := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req)
	if rec2.Code != 401 {
		t.Fatalf("usage without key: %d", rec2.Code)
	}
	req.Header.Set("Authorization", "Bearer test-key")
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, req)
	body := rec3.Body.String()
	if rec3.Code != 200 || !strings.Contains(body, `"percent_used":42`) ||
		!strings.Contains(body, "estimates") {
		t.Fatalf("usage endpoint: %d %s", rec3.Code, body)
	}
}
