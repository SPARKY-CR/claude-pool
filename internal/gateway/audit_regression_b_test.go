package gateway

// Regression tests for the 2026-12-24 audit items B3, B5, B6, B8,
// B9, B11, B13, B14, B15, B16, B17: a PASS means the fixed
// behaviour.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/transport"
)

// B3: a no-tools reply that merely mentions a tool-call tag is
// plain text: no hidden repair turn, text delivered as-is.
func TestRegressionNoToolsTagMentionNoRepair(t *testing.T) {
	setupHome(t, "a")
	r := &regressionRunner{reply: "In XML you would write <tool_call>...</tool_call> like that."}
	s := regressionServer(r)
	rec := post(t, s, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"explain tool tags"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if len(r.calls) != 1 {
		t.Fatalf("upstream calls = %d, want 1 (no repair): prompts %q", len(r.calls), r.prompts)
	}
	if !strings.Contains(rec.Body.String(), "tool_call") {
		t.Fatalf("reply text altered: %s", rec.Body.String())
	}
}

type slowProjectRunner struct {
	regressionRunner
	ensureCalls atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (f *slowProjectRunner) EnsureProject(ctx context.Context, account, header, hash string) (string, bool, error) {
	f.ensureCalls.Add(1)
	n := f.inFlight.Add(1)
	for {
		m := f.maxInFlight.Load()
		if n <= m || f.maxInFlight.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	f.inFlight.Add(-1)
	return "proj-" + account, true, nil
}

// B5: concurrent first requests for the same account+header share
// one EnsureProject instead of creating duplicate projects.
func TestRegressionEnsureProjectSingleFlight(t *testing.T) {
	setupHome(t, "a")
	fr := &slowProjectRunner{}
	fr.reply = "ok"
	s := regressionServer(fr)
	header, hash := projectHeader("You are an agent.", nil)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	uuids := make([]string, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uuids[i], _, errs[i] = s.ensureProject(context.Background(), "a", header, hash)
		}(i)
	}
	wg.Wait()
	for i := range errs {
		if errs[i] != nil || uuids[i] != "proj-a" {
			t.Fatalf("caller %d: uuid=%q err=%v", i, uuids[i], errs[i])
		}
	}
	if got := fr.ensureCalls.Load(); got != 1 {
		t.Fatalf("EnsureProject calls = %d, want 1", got)
	}
	if got := fr.maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent EnsureProject = %d, want 1", got)
	}
}

// B6: a 429 with an HTTP-date Retry-After marks the account until
// that date (source retry_after), not with a 300s guess.
func TestRegressionRetryAfterHTTPDateMarking(t *testing.T) {
	setupHome(t, "a")
	r := &regressionRunner{reply: "ok"} // ResetTime 0: no usage reset
	s := regressionServer(r)
	reset := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	te := &transport.Error{Status: 429, Msg: "limited",
		RetryAfter: reset.Format(http.TimeFormat)}
	s.markLimitedFromError(context.Background(), nil, "a", te)
	mark := accounts.MarkOf("a")
	if mark.Source != "retry_after" {
		t.Fatalf("mark source = %q, want retry_after (mark %+v)", mark.Source, mark)
	}
	if diff := mark.Until - reset.Unix(); diff < -5 || diff > 5 {
		t.Fatalf("mark until = %d, want ~%d", mark.Until, reset.Unix())
	}
}

// B8: a short-429 retry of a rotation send keeps the compact
// rotation seed instead of replacing it with the full history.
func TestRegressionShort429RetryKeepsRotationSeed(t *testing.T) {
	setupHome(t, "a")
	t.Setenv("CLAUDE_SEMANTIC_SUMMARY", "off")
	t.Setenv("CLAUDE_429_RETRY_SECONDS", "1")
	r := &regressionRunner{reply: "ok"}
	s := regressionServer(r)
	s.RotationThreshold = -1
	msgs := func(n int) string {
		out := `{"role":"user","content":"u1"}`
		for i := 2; i <= n; i++ {
			out += fmt.Sprintf(`,{"role":"assistant","content":"ok"},{"role":"user","content":"u%d"}`, i)
		}
		return `{"messages":[` + out + `]}`
	}
	postSession(t, s, "S", msgs(1))
	postSession(t, s, "S", msgs(2))
	s.RotationThreshold = 1
	r.mu.Lock()
	r.errs = []error{&transport.Error{Status: 429, Msg: "burst", RetryAfter: "1"}}
	r.mu.Unlock()
	postSession(t, s, "S", msgs(3)) // rotation, short 429, retry
	if len(r.prompts) != 4 {
		t.Fatalf("calls = %d prompts %q", len(r.prompts), r.prompts)
	}
	for _, i := range []int{2, 3} {
		if !strings.Contains(r.prompts[i], "Session state note") {
			t.Fatalf("prompt %d lost the rotation seed: %q", i, r.prompts[i])
		}
	}
	if r.convs[3] != "" {
		t.Fatalf("retry must mint a fresh chat, conv = %q", r.convs[3])
	}
}

// B9 + B16: Anthropic streaming emits the thinking block (before
// text) and the proper empty-start + delta shape for text and
// tool_use blocks.
func TestRegressionAnthropicStreamThinkingAndDeltas(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{reply: "hello"} // Thinking: "thinking text"
	srv := testServer(fr)
	off := false
	srv.ProjectMode = &off
	rec := post(t, srv, "/v1/messages",
		`{"model":"claude-sonnet-5-6","max_tokens":100,"stream":true,`+
			`"thinking":{"type":"enabled","budget_tokens":4000},`+
			`"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	body := rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, body)
	}
	for _, want := range []string{
		`"type":"thinking"`, `"type":"thinking_delta"`, "thinking text",
		`"type":"text_delta"`, "hello",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q:\n%s", want, body)
		}
	}
	if strings.Index(body, "thinking_delta") > strings.Index(body, "text_delta") {
		t.Fatalf("thinking block must precede text:\n%s", body)
	}

	// Tool use: start block carries input:{}, the arguments arrive
	// as an input_json_delta.
	setupHome(t, "a1")
	fr2 := &fakeRunner{reply: toolCallOpen + "\n" +
		`{"name":"run","arguments":{"cmd":"ls"}}` + "\n" + toolCallClose}
	srv2 := testServer(fr2)
	srv2.ProjectMode = &off
	rec = post(t, srv2, "/v1/messages",
		`{"model":"claude-sonnet-5-6","max_tokens":100,"stream":true,`+
			`"tools":[{"name":"run","description":"run","input_schema":{"type":"object"}}],`+
			`"messages":[{"role":"user","content":"list"}]}`, "test-key")
	body = rec.Body.String()
	if rec.Code != 200 {
		t.Fatalf("tool stream status %d %s", rec.Code, body)
	}
	for _, want := range []string{
		`"type":"tool_use"`, `"input":{}`, `"type":"input_json_delta"`,
		`"partial_json":"{\"cmd\":\"ls\"}"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("tool stream missing %q:\n%s", want, body)
		}
	}
}

// B11: ordinary first user turns that mention a title or a summary
// are not auxiliary; agent side calls (system signal, or about the
// conversation) still are.
func TestRegressionAuxiliaryFalsePositives(t *testing.T) {
	cases := []struct {
		name string
		req  gwRequest
		want bool
	}{
		{"essay title", gwRequest{Turns: []Turn{
			{Role: "user", Text: "Write a title for my essay about rivers"}}}, false},
		{"article summary", gwRequest{Turns: []Turn{
			{Role: "user", Text: "Please summarize the context of this article for me"}}}, false},
		{"title system", gwRequest{
			System: "Generate a short title for this conversation.",
			Turns:  []Turn{{Role: "user", Text: "user asked about parsers"}}}, true},
		{"title user about conversation", gwRequest{Turns: []Turn{
			{Role: "user", Text: "Write a title for this conversation: hello world"}}}, true},
		{"summarize conversation user", gwRequest{Turns: []Turn{
			{Role: "user", Text: "Summarize the conversation so far"}}}, true},
		{"compress context system", gwRequest{
			System: "Compress the context for continuation.",
			Turns:  []Turn{{Role: "user", Text: "transcript"}}}, true},
	}
	for _, tc := range cases {
		if got := isAuxiliary(tc.req); got != tc.want {
			t.Fatalf("%s: isAuxiliary = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// B13: rotated-out excerpts are indexed under the session's own
// (preserved) key, so retrieval still finds them after the
// request's store key changed with the system text.
func TestRegressionRotationMemorySurvivesStoreKeyChange(t *testing.T) {
	setupHome(t, "a")
	t.Setenv("CLAUDE_SEMANTIC_SUMMARY", "off")
	r := &regressionRunner{reply: "ok"}
	s := regressionServer(r)
	s.RotationThreshold = -1
	// First turn carries the entity that will rotate out.
	body1 := `{"messages":[{"role":"system","content":"You are an agent. Session started 2026-12-24T10:00:00Z"},` +
		`{"role":"user","content":"The ZEBRA_QUOTA_42 calibration value is 17 units"}]}`
	post(t, s, "/v1/chat/completions", body1, "test-key")
	hist := `{"role":"user","content":"The ZEBRA_QUOTA_42 calibration value is 17 units"},` +
		`{"role":"assistant","content":"ok"}`
	// Continuation with a changed system timestamp (different raw
	// store key, same canonical session), forcing rotation.
	s.RotationThreshold = 1
	body2 := `{"messages":[{"role":"system","content":"You are an agent. Session started 2026-12-24T11:00:00Z"},` +
		hist + `,{"role":"user","content":"u2"}]}`
	post(t, s, "/v1/chat/completions", body2, "test-key")
	if !strings.Contains(r.prompts[1], "Session state note") {
		t.Fatalf("second send was not a rotation: %q", r.prompts[1])
	}
	// Next delta asks about the rotated-out entity: retrieval must
	// inject the original excerpt.
	s.RotationThreshold = -1
	body3 := `{"messages":[{"role":"system","content":"You are an agent. Session started 2026-12-24T12:00:00Z"},` +
		hist + `,{"role":"user","content":"u2"},{"role":"assistant","content":"ok"},` +
		`{"role":"user","content":"What was the ZEBRA_QUOTA_42 calibration value?"}]}`
	post(t, s, "/v1/chat/completions", body3, "test-key")
	last := r.prompts[len(r.prompts)-1]
	if !strings.Contains(last, "Retrieved earlier context") ||
		!strings.Contains(last, "17 units") {
		t.Fatalf("retrieval lost after store-key change: %q", last)
	}
}

// B14: the official fallback sends the client's max_tokens and an
// API model id, never the defaulted web-catalog id.
func TestRegressionOfficialMaxTokensAndModel(t *testing.T) {
	setupHome(t, "a1")
	var got map[string]any
	official := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		json.Unmarshal(data, &got)
		w.Write([]byte(`{"content":[{"type":"text","text":"official"}]}`))
	}))
	defer official.Close()
	fr := &fakeRunner{status: map[string]int{"a1": 401}}
	srv := testServer(fr)
	off := false
	srv.ProjectMode = &off
	srv.OfficialEnabled = true
	srv.officialSet = true
	srv.OfficialKey = "fake-official-key"
	srv.OfficialBase = official.URL
	// No model (web default would be claude-sonnet-5-6), explicit cap.
	rec := post(t, srv, "/v1/messages",
		`{"max_tokens":777,"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if got["max_tokens"] != float64(777) {
		t.Fatalf("official max_tokens = %v, want 777", got["max_tokens"])
	}
	if got["model"] != "claude-sonnet-4-5" {
		t.Fatalf("official model = %v, want API alias claude-sonnet-4-5", got["model"])
	}
	// A client-requested API-style id passes through unchanged.
	rec = post(t, srv, "/v1/messages",
		`{"model":"claude-sonnet-4-5-20250929","max_tokens":50,`+
			`"messages":[{"role":"user","content":"hi again"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if got["model"] != "claude-sonnet-4-5-20250929" || got["max_tokens"] != float64(50) {
		t.Fatalf("official payload = %v", got)
	}
}

// B15: legacy OpenAI function calling keeps its call link: the
// assistant function_call and the role:"function" result (name, no
// tool_call_id) render with the same id, not "(id )".
func TestRegressionLegacyFunctionCallLink(t *testing.T) {
	setupHome(t, "a")
	r := &regressionRunner{reply: "done"}
	s := regressionServer(r)
	body := `{"messages":[{"role":"user","content":"weather?"},` +
		`{"role":"assistant","content":null,"function_call":{"name":"get_weather","arguments":"{\"city\":\"Zabol\"}"}},` +
		`{"role":"function","name":"get_weather","content":"sunny"}]}`
	rec := post(t, s, "/v1/chat/completions", body, "test-key")
	if rec.Code != 200 {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	prompt := r.prompts[0]
	if !strings.Contains(prompt, "Tool result (id get_weather): sunny") {
		t.Fatalf("legacy function result lost its link: %q", prompt)
	}
	if strings.Contains(prompt, "(id )") {
		t.Fatalf("empty call id rendered: %q", prompt)
	}
	if !strings.Contains(prompt, "called tool get_weather (id get_weather)") {
		t.Fatalf("legacy function_call not rendered: %q", prompt)
	}
}

// B17: two gateway processes (two Servers, one state file) do not
// lose each other's sessions/aux state on save, and a claimed
// orphan is not resurrected by the other process's stale copy.
func TestRegressionTwoProcessesMergeState(t *testing.T) {
	setupHome(t, "a")
	r1 := &regressionRunner{reply: "ok"}
	s1 := regressionServer(r1)
	r2 := &regressionRunner{reply: "ok"}
	s2 := regressionServer(r2)
	// Both processes load state (empty) up front.
	s1.mu.Lock()
	s1.loadSessionsLocked()
	s1.mu.Unlock()
	s2.mu.Lock()
	s2.loadSessionsLocked()
	s2.mu.Unlock()
	// Process 1 creates a session and an orphan.
	postSession(t, s1, "S1", `{"messages":[{"role":"user","content":"one"}]}`)
	s1.recordOrphan("a", "orphan-1")
	// Process 2 (stale in-memory state) creates its own session;
	// its save must not erase process 1's session or orphan.
	postSession(t, s2, "S2", `{"messages":[{"role":"user","content":"two"}]}`)
	// A fresh process sees both sessions; the orphan survives in
	// the state file (load deliberately drops orphans in memory).
	s3 := regressionServer(&regressionRunner{reply: "ok"})
	s3.mu.Lock()
	s3.loadSessionsLocked()
	nSessions := len(s3.sessions)
	s3.mu.Unlock()
	if nSessions != 2 {
		t.Fatalf("sessions after merge = %d, want 2", nSessions)
	}
	if orphan := readStoredState().Orphans["a"]; orphan != "orphan-1" {
		t.Fatalf("orphan after merge = %q, want orphan-1", orphan)
	}
	// Process 2 merged the orphan into memory on its save and
	// claims it; process 1's next save (its stale copy still
	// holds the orphan) must not resurrect it.
	if got := s2.claimOrphan("a"); got != "orphan-1" {
		t.Fatalf("claimOrphan = %q", got)
	}
	postSession(t, s1, "S1", `{"messages":[{"role":"user","content":"one"},`+
		`{"role":"assistant","content":"ok"},{"role":"user","content":"more"}]}`)
	if orphan := readStoredState().Orphans["a"]; orphan != "" {
		t.Fatalf("claimed orphan resurrected: %q", orphan)
	}
	s4 := regressionServer(&regressionRunner{reply: "ok"})
	s4.mu.Lock()
	s4.loadSessionsLocked()
	nSessions = len(s4.sessions)
	s4.mu.Unlock()
	if nSessions != 2 {
		t.Fatalf("sessions after claim+save = %d, want 2", nSessions)
	}
	// Memory index merges the same way.
	s1.mu.Lock()
	s1.indexRotatedLocked("auto:one", []Turn{{Role: "user", Text: "alpha entity ZEBRA_ONE_1 value"}})
	s1.mu.Unlock()
	s2.mu.Lock()
	s2.indexRotatedLocked("auto:two", []Turn{{Role: "user", Text: "beta entity ZEBRA_TWO_2 value"}})
	s2.mu.Unlock()
	s5 := regressionServer(&regressionRunner{reply: "ok"})
	s5.mu.Lock()
	s5.loadMemoryLocked()
	nMem := len(s5.memory)
	s5.mu.Unlock()
	if nMem != 2 {
		t.Fatalf("memory entries after merge = %d, want 2", nMem)
	}
}
