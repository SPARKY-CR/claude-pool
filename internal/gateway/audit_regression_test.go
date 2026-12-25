package gateway

// Regression tests converted from the 2026-12-24 audit bug tests
// (B1, B2, B4, B7, B10): assertions are inverted, so a PASS means
// the fixed behaviour. B12's test lives in project_test.go.

import (
	"context"
	"fmt"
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

// regressionRunner mints a unique conversation id per new
// conversation and can fail scripted calls with an error.
type regressionRunner struct {
	mu      sync.Mutex
	n       int
	reply   string
	errs    []error // consumed one per Run call (nil = success)
	calls   []string
	convs   []string
	prompts []string
	delay   time.Duration
}

func (r *regressionRunner) Run(ctx context.Context, account string, req CoreRequest, onText func(string)) (Result, error) {
	r.mu.Lock()
	r.n++
	n := r.n
	r.calls = append(r.calls, account)
	r.convs = append(r.convs, req.ConversationID)
	r.prompts = append(r.prompts, req.Prompt)
	var err error
	if len(r.errs) > 0 {
		err = r.errs[0]
		r.errs = r.errs[1:]
	}
	reply, delay := r.reply, r.delay
	r.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	conv := req.ConversationID
	if conv == "" {
		conv = fmt.Sprintf("new-%s-%d", account, n)
	}
	if err != nil {
		return Result{ConvID: conv}, err
	}
	if onText != nil {
		onText(reply)
	}
	return Result{Text: reply, ConvID: conv,
		ParentUUID: fmt.Sprintf("parent-%d", n)}, nil
}

func (r *regressionRunner) ResetTime(ctx context.Context, account string) int64 { return 0 }

func (r *regressionRunner) Usage(ctx context.Context, account string) ([]transport.UsageWindow, error) {
	return nil, nil
}

func regressionServer(r Runner) *Server {
	off := false
	s := testServer(r)
	s.ProjectMode = &off
	s.LogWriter = &syncBuffer{}
	s.Impersonate = "off"
	return s
}

// B1: after a rotation, a later switch back to the other account
// must open a fresh chat, not append a recap into that account's
// pre-rotation (large) chat.
func TestRegressionRotationClearsStaleOtherAccountConv(t *testing.T) {
	setupHome(t, "a", "b")
	t.Setenv("CLAUDE_SEMANTIC_SUMMARY", "off")
	r := &regressionRunner{reply: "ok"}
	s := regressionServer(r)
	s.RotationThreshold = -1
	h := `{"role":"user","content":"u1"}`
	msgs := func(n int) string {
		out := h
		for i := 2; i <= n; i++ {
			out += fmt.Sprintf(`,{"role":"assistant","content":"ok"},{"role":"user","content":"u%d"}`, i)
		}
		return `{"messages":[` + out + `]}`
	}
	postSession(t, s, "S", msgs(1)) // new chat on a
	accounts.MarkLimitedWithSource("a", time.Now().Add(time.Hour).Unix(), "usage")
	postSession(t, s, "S", msgs(2)) // recap on b
	accounts.ClearLimited("a")
	s.RotationThreshold = 1
	postSession(t, s, "S", msgs(3)) // rotation on b -> fresh chat
	s.RotationThreshold = -1
	accounts.MarkLimitedWithSource("b", time.Now().Add(time.Hour).Unix(), "usage")
	postSession(t, s, "S", msgs(4)) // switch back to a
	if len(r.calls) != 4 {
		t.Fatalf("calls %v convs %v", r.calls, r.convs)
	}
	if r.convs[2] != "" {
		t.Fatalf("rotation did not open a fresh chat: %v", r.convs)
	}
	if r.calls[3] != "a" || r.convs[3] != "" {
		t.Fatalf("post-rotation switch must open a fresh chat on a, not reuse the pre-rotation chat; calls=%v convs=%v", r.calls, r.convs)
	}
}

// B2: an empty tool result (a command with no output) is new
// content: the continuation deltas into the same web chat and the
// delta prompt carries the (empty) tool result.
func TestRegressionEmptyToolResultDeltas(t *testing.T) {
	run := func(toolContent string) ([]string, []string) {
		setupHome(t, "a")
		r := &regressionRunner{reply: toolCallOpen + "\n" + `{"name":"sh","arguments":{"cmd":"mkdir x"}}` + "\n" + toolCallClose}
		s := regressionServer(r)
		tools := `"tools":[{"type":"function","function":{"name":"sh","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}}]`
		postSession(t, s, "S", `{`+tools+`,"messages":[{"role":"user","content":"make dir x"}]}`)
		r.reply = "done"
		postSession(t, s, "S", `{`+tools+`,"messages":[{"role":"user","content":"make dir x"},`+
			`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"sh","arguments":"{\"cmd\":\"mkdir x\"}"}}]},`+
			`{"role":"tool","tool_call_id":"call_1","content":`+toolContent+`}]}`)
		return r.convs, r.prompts
	}
	withOutput, _ := run(`"ok"`)
	empty, emptyPrompts := run(`""`)
	if withOutput[1] != "new-a-1" {
		t.Fatalf("control failed: non-empty tool result did not delta: %v", withOutput)
	}
	if empty[1] != "new-a-1" {
		t.Fatalf("empty tool result must delta into the same chat, got convs %v", empty)
	}
	if !strings.Contains(emptyPrompts[1], "Tool result (id call_1):") {
		t.Fatalf("delta prompt must carry the empty tool result: %q", emptyPrompts[1])
	}
}

// B4: the delta-mode snapshot must not share the stored session's
// Parents/Convs maps. Run with -race: a concurrent forgetConv
// (another request's 404 on the same conversation) must not race
// with the completion's read of sess.Parents.
func TestRegressionParentsMapSnapshotNoRace(t *testing.T) {
	setupHome(t, "a")
	r := &regressionRunner{reply: "ok"}
	s := regressionServer(r)
	postSession(t, s, "S", `{"messages":[{"role":"user","content":"u1"}]}`)
	r.mu.Lock()
	r.delay = 300 * time.Millisecond
	r.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		postSession(t, s, "S", `{"messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"ok"},{"role":"user","content":"u2"}]}`)
	}()
	time.Sleep(150 * time.Millisecond) // completion is inside Run
	for i := 0; i < 20; i++ {
		s.forgetConv("a", "new-a-1")
	}
	<-done
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.convs) != 2 || r.convs[1] != "new-a-1" {
		t.Fatalf("delta completion disturbed by forgetConv: convs=%v", r.convs)
	}
}

// B7: the official API fallback (opt-in, billed) fires only when
// every account failed auth/blocked -- never on a 5xx/network
// error, and never while another account is merely rate-limited
// (that answers 429 with Retry-After instead).
func TestRegressionOfficialFallbackOnlyOnAuthEverywhere(t *testing.T) {
	var hits int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"content":[{"type":"text","text":"from-official"}]}`))
	}))
	defer ts.Close()
	official := func(r Runner) *Server {
		s := regressionServer(r)
		s.OfficialEnabled, s.officialSet, s.OfficialKey = true, true, "k"
		s.OfficialBase, s.OfficialHTTP = ts.URL, ts.Client()
		return s
	}
	body := `{"messages":[{"role":"user","content":"hi"}]}`

	// Case 1: single account, upstream 503 -> 503, no official.
	setupHome(t, "a")
	s := official(&regressionRunner{errs: []error{&transport.Error{Status: 503, Msg: "unavailable"}}})
	rec := post(t, s, "/v1/chat/completions", body, "test-key")
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "from-official") {
		t.Fatalf("503-only must not use official fallback: %d %s", rec.Code, rec.Body.String())
	}

	// Case 2: a -> 401, b -> long 429 -> 429, no official.
	setupHome(t, "a", "b")
	s = official(&regressionRunner{errs: []error{
		&transport.Error{Status: 401, Msg: "auth"},
		&transport.Error{Status: 429, Msg: "limit", RetryAfter: "3600"},
	}})
	rec = post(t, s, "/v1/chat/completions", body, "test-key")
	if rec.Code != 429 || strings.Contains(rec.Body.String(), "from-official") {
		t.Fatalf("401+rate-limited must answer 429, not official: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 answer must carry Retry-After")
	}

	// Case 3: a -> 401 while b is already marked limited -> 429.
	setupHome(t, "a", "b")
	accounts.MarkLimitedWithSource("b", time.Now().Add(time.Hour).Unix(), "usage")
	s = official(&regressionRunner{errs: []error{&transport.Error{Status: 401, Msg: "auth"}}})
	rec = post(t, s, "/v1/chat/completions", body, "test-key")
	if rec.Code != 429 || strings.Contains(rec.Body.String(), "from-official") {
		t.Fatalf("401+pre-limited must answer 429, not official: %d %s", rec.Code, rec.Body.String())
	}

	// Case 4: mixed 401 + 503 -> no official (not auth everywhere).
	setupHome(t, "a", "b")
	s = official(&regressionRunner{errs: []error{
		&transport.Error{Status: 401, Msg: "auth"},
		&transport.Error{Status: 503, Msg: "unavailable"},
	}})
	rec = post(t, s, "/v1/chat/completions", body, "test-key")
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "from-official") {
		t.Fatalf("401+503 must not use official fallback: %d %s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&hits); got != 0 {
		t.Fatalf("official API hit %d times in non-auth cases", got)
	}

	// Case 5: 401 + bare 403 (WAF block, no auth-invalid
	// evidence) -> no official billing, no invalid bench.
	setupHome(t, "a", "b")
	s = official(&regressionRunner{errs: []error{
		&transport.Error{Status: 401, Msg: "auth"},
		&transport.Error{Status: 403, Msg: "blocked"},
	}})
	rec = post(t, s, "/v1/chat/completions", body, "test-key")
	if rec.Code == 200 || strings.Contains(rec.Body.String(), "from-official") {
		t.Fatalf("bare 403 must not use official fallback: %d %s", rec.Code, rec.Body.String())
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("official API hit %d times in bare-403 case", hits)
	}

	// Control: proven auth failure on every account -> official.
	setupHome(t, "a", "b")
	s = official(&regressionRunner{errs: []error{
		&transport.Error{Status: 401, Msg: "auth"},
		&transport.Error{Status: 403, Msg: "invalid session", AuthInvalid: true},
	}})
	rec = post(t, s, "/v1/chat/completions", body, "test-key")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "from-official") {
		t.Fatalf("auth on every account must use official fallback: %d %s", rec.Code, rec.Body.String())
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("official hits = %d, want 1 (control only)", got)
	}
}

// B10: the session store/lock key uses the canonical system text,
// so a volatile timestamp in the system prompt does not change it.
func TestRegressionStoreKeyUsesCanonicalSystem(t *testing.T) {
	a := gwRequest{System: "You are X. Now: 2026-12-24 10:00:00", Turns: []Turn{{Role: "user", Text: "hi"}}}
	b := gwRequest{System: "You are X. Now: 2026-12-24 10:05:00", Turns: []Turn{{Role: "user", Text: "hi"}}}
	if systemHash(a.System) != systemHash(b.System) {
		t.Fatal("canonical hashes differ (control)")
	}
	if sessionStoreKey(a) != sessionStoreKey(b) {
		t.Fatalf("store/lock keys must match for canonical-equal system text: %s vs %s",
			sessionHashShort(sessionStoreKey(a)), sessionHashShort(sessionStoreKey(b)))
	}
	// A genuinely different system prompt still keys differently.
	c := gwRequest{System: "You are Y. Now: 2026-12-24 10:00:00", Turns: []Turn{{Role: "user", Text: "hi"}}}
	if sessionStoreKey(a) == sessionStoreKey(c) {
		t.Fatal("different system prompts must not share a store key")
	}
}

// B10b: two concurrent requests of the same conversation (system
// timestamps differ) are serialized on the matched session: only
// one deltas into the stored web chat; the other then sees the
// updated history and forks instead of double-sending a delta.
func TestRegressionStoreKeyConcurrentSameConvSerialized(t *testing.T) {
	setupHome(t, "a")
	r := &regressionRunner{reply: "ok"}
	s := regressionServer(r)
	first := `{"messages":[{"role":"system","content":"You are X. Now: 2026-12-24 10:00:00"},{"role":"user","content":"u1"}]}`
	post(t, s, "/v1/chat/completions", first, "test-key")
	r.mu.Lock()
	r.delay = 300 * time.Millisecond
	r.mu.Unlock()
	start := time.Now()
	var wg sync.WaitGroup
	for i, ts := range []string{"10:01:00", "10:02:00"} {
		wg.Add(1)
		go func(i int, ts string) {
			defer wg.Done()
			body := fmt.Sprintf(`{"messages":[{"role":"system","content":"You are X. Now: 2026-12-24 %s"},{"role":"user","content":"u1"},{"role":"assistant","content":"ok"},{"role":"user","content":"u2-%d"}]}`, ts, i)
			post(t, s, "/v1/chat/completions", body, "test-key")
		}(i, ts)
	}
	wg.Wait()
	elapsed := time.Since(start)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.convs) != 3 {
		t.Fatalf("convs=%v", r.convs)
	}
	deltas := 0
	for _, c := range r.convs[1:] {
		if c == "new-a-1" {
			deltas++
		} else if c != "" {
			t.Fatalf("unexpected conv %q in %v", c, r.convs)
		}
	}
	if deltas != 1 {
		t.Fatalf("exactly one concurrent request may delta into new-a-1, got convs=%v", r.convs)
	}
	if elapsed < 550*time.Millisecond {
		t.Fatalf("concurrent same-conversation requests were not serialized: %v", elapsed)
	}
}
