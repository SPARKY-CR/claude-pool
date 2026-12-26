package gateway

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/config"
)

func postSession(t *testing.T, srv *Server, session, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	if session != "" {
		req.Header.Set("X-Session-Id", session)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("post session %s: %d %s", session, rec.Code, rec.Body.String())
	}
	return rec
}

func logServer(fr *fakeRunner) (*Server, *syncBuffer) {
	logs := &syncBuffer{}
	srv := testServer(fr)
	srv.LogWriter = logs
	srv.Impersonate = "off"
	return srv, logs
}

// Every new web conversation logs an explicit reason; delta reuse
// and forks are distinguishable in the log.
func TestConvReasonLogging(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{reply: "answer"}
	srv, logs := logServer(fr)

	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`)
	// Same session header, unrelated history: a fork.
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"other topic"}]}`)

	all := logs.String()
	for _, want := range []string{
		"event=session", "outcome=new",
		"event=conv_create", "reason=new_session", "mode=full",
		"outcome=delta", "event=conv_reuse", "reason=delta", "mode=delta",
		"outcome=fork", "reason=fork",
		"event=pool_decision", "reason=affinity",
		"event=upstream", "upstream_status=0", "error_code=-",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("log missing %q:\n%s", want, all)
		}
	}
	if strings.Count(all, "event=conv_create") != 2 {
		t.Fatalf("want 2 conv_create (new + fork):\n%s", all)
	}
}

func TestIsAuxiliary(t *testing.T) {
	cases := []struct {
		name string
		req  gwRequest
		want bool
	}{
		{"title system", gwRequest{
			System: "Generate a short title for this conversation.",
			Turns:  []Turn{{Role: "user", Text: "user asked about parsers"}},
		}, true},
		{"title user", gwRequest{
			Turns: []Turn{{Role: "user", Text: "Write a title for this conversation: hello world"}},
		}, true},
		{"title essay is a user turn", gwRequest{
			Turns: []Turn{{Role: "user", Text: "Write a title for my essay about rivers"}},
		}, false},
		{"summarize conversation", gwRequest{
			System: "Summarize the conversation so far.",
			Turns:  []Turn{{Role: "user", Text: "long transcript here"}},
		}, true},
		{"compression", gwRequest{
			System: "Compress the context of this conversation.",
			Turns:  []Turn{{Role: "user", Text: "transcript"}},
		}, true},
		{"normal question", gwRequest{
			Turns: []Turn{{Role: "user", Text: "What is a parser?"}},
		}, false},
		{"title in passing", gwRequest{
			Turns: []Turn{{Role: "user", Text: "Explain the title of this book chapter"}},
		}, false},
		{"with tools", gwRequest{
			System: "Generate a short title.",
			Tools:  []Tool{{Name: "run"}},
			Turns:  []Turn{{Role: "user", Text: "hi"}},
		}, false},
		{"long history", gwRequest{
			System: "Generate a short title.",
			Turns: []Turn{
				{Role: "user", Text: "a"}, {Role: "assistant", Text: "b"},
				{Role: "user", Text: "c"}, {Role: "assistant", Text: "d"},
			},
		}, false},
	}
	for _, tc := range cases {
		if got := isAuxiliary(tc.req); got != tc.want {
			t.Fatalf("%s: isAuxiliary = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Auxiliary title calls (no explicit session header) reuse one
// conversation and never overwrite the real session. An explicit
// X-Session-Id is never auxiliary (session isolation).
func TestAuxiliaryReuseAndSessionProtection(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{replies: []string{"answer", "My Title", "Other Title", "next answer"}}
	srv, logs := logServer(fr)

	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	// Title calls carry no session header.
	postSession(t, srv, "", `{"messages":[{"role":"system","content":"Generate a short title for this conversation."},`+
		`{"role":"user","content":"hi / answer"}]}`)
	postSession(t, srv, "", `{"messages":[{"role":"system","content":"Generate a short title for this conversation."},`+
		`{"role":"user","content":"another excerpt"}]}`)
	// Main conversation still deltas into its own chat.
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`)

	// Calls: main create, aux create, aux reuse, main delta reuse.
	wantConvs := []string{"", "", "conv-a1", "conv-a1"}
	if len(fr.convs) != len(wantConvs) {
		t.Fatalf("calls = %v", fr.convs)
	}
	for i, want := range wantConvs {
		if fr.convs[i] != want {
			t.Fatalf("call %d conv = %q, want %q (all %v)", i, fr.convs[i], want, fr.convs)
		}
	}
	all := logs.String()
	for _, want := range []string{
		"outcome=auxiliary", "reason=auxiliary", "reason=aux_reuse",
		"mode=auxiliary", "reason=delta",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("log missing %q:\n%s", want, all)
		}
	}
	if strings.Count(all, "event=conv_create") != 2 {
		t.Fatalf("want exactly main + aux conv_create:\n%s", all)
	}
	// Delta prompt after aux calls carries only the new turn.
	last := fr.prompts[len(fr.prompts)-1]
	if !strings.Contains(last, "next") || strings.Contains(last, "Generate a short title") {
		t.Fatalf("main delta polluted by aux: %q", last)
	}
}

// Regression (2026-12-22): a 429 on the first send of an
// inline-created conversation must not save/reuse that id later.
// Claude may never have created the chat; continuing it 404s.
func TestFailedInlineConversationNotReusedAfter429(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{limited: map[string]bool{"a1": true}, reply: "ok", retryAfter: "0"}
	srv, logs := logServer(fr)

	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	all := logs.String()
	for _, want := range []string{"kind=short_429_failover", "failover=true"} {
		if !strings.Contains(all, want) {
			t.Fatalf("log missing %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "conv_orphan_saved") {
		t.Fatalf("failed inline conversation was saved for reuse:\n%s", all)
	}
	createsBefore := strings.Count(all, "event=conv_create")

	fr.limited["a1"] = false
	accounts.ClearLimited("a1")
	postSession(t, srv, "s2", `{"messages":[{"role":"user","content":"hello"}]}`)
	if got := fr.convs[len(fr.convs)-1]; got != "" {
		t.Fatalf("failed inline conversation reused, conv = %q (calls %v)", got, fr.convs)
	}
	all = logs.String()
	if strings.Contains(all, "reason=orphan_reuse") {
		t.Fatalf("orphan reuse logged:\n%s", all)
	}
	if got := strings.Count(all, "event=conv_create"); got != createsBefore+1 {
		t.Fatalf("fresh chat not created: %d -> %d", createsBefore, got)
	}
	if accounts.IsInvalid("a1") {
		t.Fatal("healthy account marked invalid")
	}
}

// Switching accounts creates one chat per account; switching back
// reuses that account's chat for the session.
func TestAccountSwitchReuse(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{reply: "answer"}
	srv, logs := logServer(fr)
	hist := func(extra string) string {
		return `{"messages":[{"role":"user","content":"hi"}` + extra + `]}`
	}
	postSession(t, srv, "s1", hist(""))
	// a1 limited (fresh usage mark: trusted, no revalidation).
	accounts.MarkLimitedWithSource("a1", time.Now().Add(time.Hour).Unix(), "usage")
	postSession(t, srv, "s1", hist(`,{"role":"assistant","content":"answer"},{"role":"user","content":"q2"}`))
	// Now a2 limited, a1 free again: switch back must reuse conv-a1.
	accounts.ClearLimited("a1")
	accounts.MarkLimitedWithSource("a2", time.Now().Add(time.Hour).Unix(), "usage")
	postSession(t, srv, "s1", hist(`,{"role":"assistant","content":"answer"},{"role":"user","content":"q2"},`+
		`{"role":"assistant","content":"answer"},{"role":"user","content":"q3"}`))

	if got := fr.calls; len(got) != 3 || got[0] != "a1" || got[1] != "a2" || got[2] != "a1" {
		t.Fatalf("account sequence %v", got)
	}
	if got := fr.convs[2]; got != "conv-a1" {
		t.Fatalf("switch-back conv = %q, want conv-a1 reuse", got)
	}
	all := logs.String()
	for _, want := range []string{"reason=account_switch", "reason=account_switch_reuse", "mode=recap"} {
		if !strings.Contains(all, want) {
			t.Fatalf("log missing %q:\n%s", want, all)
		}
	}
	if strings.Count(all, "event=conv_create") != 2 {
		t.Fatalf("want one chat per account:\n%s", all)
	}
}

// A guessed limited mark on the affinity account is revalidated
// against usage; a free account keeps its session (no recap).
func TestStaleMarkRevalidatedFree(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{reply: "answer", usagePct: map[string]float64{"a1": 10}}
	srv, logs := logServer(fr)
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	accounts.MarkLimitedWithSource("a1", time.Now().Add(time.Hour).Unix(), "guessed")
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`)
	if fr.calls[1] != "a1" || fr.convs[1] != "conv-a1" {
		t.Fatalf("stale mark caused switch: calls=%v convs=%v", fr.calls, fr.convs)
	}
	if config.Get("limited_until_a1") != "" {
		t.Fatal("mark not cleared after revalidation")
	}
	if !strings.Contains(logs.String(), "kind=mark_cleared_revalidated") {
		t.Fatalf("revalidation not logged:\n%s", logs.String())
	}
}

// Revalidation that confirms the limit refreshes the mark from
// usage and the session switches with a recap, all logged.
func TestStaleMarkRevalidatedStillLimited(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{reply: "answer", usagePct: map[string]float64{"a1": 100}}
	srv, logs := logServer(fr)
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	accounts.MarkLimitedWithSource("a1", time.Now().Add(10*time.Minute).Unix(), "guessed")
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"},`+
		`{"role":"assistant","content":"answer"},{"role":"user","content":"next"}]}`)
	if fr.calls[1] != "a2" {
		t.Fatalf("still-limited account used: %v", fr.calls)
	}
	if src := config.Get("limited_source_a1"); src != "usage" {
		t.Fatalf("mark source = %q, want usage after revalidation", src)
	}
	all := logs.String()
	for _, want := range []string{
		"kind=still_limited_revalidated", "kind=affinity_limited_skip",
		"skipped_limited=a1:",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("log missing %q:\n%s", want, all)
		}
	}
}

// All-limited caused only by a stale guessed mark: revalidation
// frees the account instead of answering 429.
func TestAllLimitedStaleMarkCleared(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{reply: "ok", usagePct: map[string]float64{"a1": 5, "a2": 100}}
	srv, logs := logServer(fr)
	accounts.MarkLimitedWithSource("a1", time.Now().Add(time.Hour).Unix(), "guessed")
	accounts.MarkLimitedWithSource("a2", time.Now().Add(time.Hour).Unix(), "usage")
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	if len(fr.calls) != 1 || fr.calls[0] != "a1" {
		t.Fatalf("calls %v", fr.calls)
	}
	all := logs.String()
	if !strings.Contains(all, "kind=mark_cleared_revalidated") ||
		strings.Contains(all, "kind=all_limited") {
		t.Fatalf("log wrong:\n%s", all)
	}
}

// 429 reset source is recorded for long limits: Retry-After when
// usage has no reset. A short/no-Retry-After 429 is a burst limit
// and never marks the account.
func TestRateLimitResetSources(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{
		limited: map[string]bool{"a1": true}, reply: "ok",
		resetTime: -1, retryAfter: "120",
	}
	srv, logs := logServer(fr)
	before := time.Now().Unix()
	postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	if src := config.Get("limited_source_a1"); src != "retry_after" {
		t.Fatalf("source = %q, want retry_after", src)
	}
	if until := accounts.LimitedUntil("a1"); until < before+100 || until > before+140 {
		t.Fatalf("retry-after until = %d (before %d)", until, before)
	}
	if !strings.Contains(logs.String(), "reset_source=retry_after") {
		t.Fatalf("source not logged:\n%s", logs.String())
	}

	// Retry-After 0: a burst limit. The account is NOT marked
	// limited (that was the stale-mark bug); failover only.
	setupHome(t, "a1", "a2")
	fr2 := &fakeRunner{limited: map[string]bool{"a1": true}, reply: "ok", resetTime: -1, retryAfter: "0"}
	srv2, logs2 := logServer(fr2)
	postSession(t, srv2, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	if src := config.Get("limited_source_a1"); src != "" {
		t.Fatalf("short 429 marked account, source = %q", src)
	}
	if until := accounts.LimitedUntil("a1"); until > time.Now().Unix() {
		t.Fatalf("short 429 marked until %d", until)
	}
	if !strings.Contains(logs2.String(), "kind=short_429_failover") {
		t.Fatalf("short failover not logged:\n%s", logs2.String())
	}
}

// The log file is created chmod 600 and rotated at the cap.
func TestLogFileRotationAndPerms(t *testing.T) {
	setupHome(t, "a1")
	t.Setenv("CLAUDE_GATEWAY_LOG_STDOUT", "off")
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.log")
	fr := &fakeRunner{reply: "ok"}
	srv := testServer(fr)
	srv.Impersonate = "off"
	srv.LogPath = path
	srv.LogMaxBytes = 400
	for i := 0; i < 6; i++ {
		postSession(t, srv, "s1", `{"messages":[{"role":"user","content":"hi"}]}`)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("log perms %v", info.Mode().Perm())
	}
	old, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("rotated log missing: %v", err)
	}
	if old.Mode().Perm() != 0o600 {
		t.Fatalf("rotated log perms %v", old.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "event=request") {
		t.Fatalf("log file missing request events:\n%s", data)
	}
}
