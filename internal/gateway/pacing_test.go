package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/limits"
	"claude/internal/transport"
)

// flakyRunner fails with 429 the first failTimes calls, then succeeds.
type flakyRunner struct {
	fakeRunner
	failTimes  int
	retryAfter string
}

func (f *flakyRunner) Run(ctx context.Context, account string, req CoreRequest, onText func(string)) (Result, error) {
	if f.failTimes > 0 {
		f.failTimes--
		f.calls = append(f.calls, account)
		f.convs = append(f.convs, req.ConversationID)
		conv := req.ConversationID
		if conv == "" {
			conv = "conv-" + account
		}
		return Result{ConvID: conv}, &transport.Error{
			Status: 429, Msg: "Rate limit reached.", RetryAfter: f.retryAfter}
	}
	return f.fakeRunner.Run(ctx, account, req, onText)
}

func TestShort429RetriedInsideGateway(t *testing.T) {
	setupHome(t, "a1")
	t.Setenv("CLAUDE_429_RETRY_SECONDS", "0,0,0")
	fr := &flakyRunner{failTimes: 2, retryAfter: "0"}
	fr.reply = "recovered"
	srv := testServer(fr)
	srv.Telemetry = &limits.Store{Path: filepath.Join(t.TempDir(), "t.json")}
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "recovered") {
		t.Fatalf("retry: %d %s calls=%v", rec.Code, rec.Body.String(), fr.calls)
	}
	if len(fr.calls) != 3 {
		t.Fatalf("expected 3 attempts, got %v", fr.calls)
	}
	// Regression (2026-12-22): a short 429 on the first send of an
	// inline-created conversation must retry with a FRESH
	// conversation. Adopting the failed id continued a chat Claude
	// may never have created, producing 404 and benching the account.
	for i, conv := range fr.convs {
		if conv != "" {
			t.Fatalf("attempt %d continued incomplete conversation %q (convs=%v)", i, conv, fr.convs)
		}
	}
	if accounts.IsInvalid("a1") {
		t.Fatal("healthy account marked invalid after short 429 retry")
	}
	// Short 429 must not mark the account limited.
	if until := accounts.LimitedUntil("a1"); until > time.Now().Unix() {
		t.Fatalf("account marked limited until %d", until)
	}
	// Telemetry recorded all three attempts, no content.
	records := srv.Telemetry.Load()
	if len(records) != 3 || records[0].Outcome != "rate_limited" ||
		records[2].Outcome != "success" || records[0].RetryAfterSec != 0 {
		t.Fatalf("telemetry: %+v", records)
	}
}

func TestLong429MarksLimitedNoRetry(t *testing.T) {
	setupHome(t, "a1")
	t.Setenv("CLAUDE_429_RETRY_SECONDS", "0,0,0")
	fr := &flakyRunner{failTimes: 5, retryAfter: "3600"}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 429 {
		t.Fatalf("long 429: %d %s", rec.Code, rec.Body.String())
	}
	if len(fr.calls) != 1 {
		t.Fatalf("long 429 must not retry in gateway, calls=%v", fr.calls)
	}
}

func TestLimitsEndpoint(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{reply: "hi"})
	srv.Telemetry = &limits.Store{Path: filepath.Join(t.TempDir(), "t.json")}
	srv.Pacer = &limits.Pacer{Initial: 20 * time.Second, Enabled: true}
	post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")

	req := httptest.NewRequest(http.MethodGet, "/v1/limits", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `"samples":1`) ||
		!strings.Contains(body, "self-measured") {
		t.Fatalf("limits: %d %s", rec.Code, body)
	}
	// Auth required.
	req = httptest.NewRequest(http.MethodGet, "/v1/limits", nil)
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("limits without key: %d", rec.Code)
	}
	// Telemetry file is private.
	info, err := os.Stat(srv.Telemetry.Path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("telemetry perms: %v %v", info, err)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	if retryAfterSeconds("") != -1 || retryAfterSeconds("0") != 0 ||
		retryAfterSeconds("45") != 45 {
		t.Fatal("seconds parsing")
	}
	if !shortRateLimit(&transport.Error{Status: 429, RetryAfter: "0"}) ||
		!shortRateLimit(&transport.Error{Status: 429}) ||
		shortRateLimit(&transport.Error{Status: 429, RetryAfter: "3600"}) {
		t.Fatal("short classification")
	}
}

func TestToolRoundRewriteStillDeltas(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{reply: "ok"}
	srv := testServer(fr)
	hdr := map[string]string{"X-Session-Id": "sess-1"}
	postH := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-key")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	first := `{"messages":[
		{"role":"system","content":"You are Hermes. Date: 2026-12-22 03:00:00 Session: 11111111-2222-3333-4444-555555555555"},
		{"role":"user","content":"search google"}]}`
	if code := postH(first); code != 200 {
		t.Fatalf("first %d", code)
	}
	// Tool round: system timestamp/session changed, reminder turn
	// inserted, assistant echo + tool result appended.
	second := `{"messages":[
		{"role":"system","content":"You are Hermes. Date: 2026-12-22 03:05:00 Session: 99999999-8888-7777-6666-555555555555"},
		{"role":"user","content":"search google"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"<system-reminder>be brief</system-reminder>"},
		{"role":"user","content":"now summarize"}]}`
	if code := postH(second); code != 200 {
		t.Fatalf("second %d", code)
	}
	if len(fr.convs) != 2 || fr.convs[1] == "" {
		t.Fatalf("tool round forked to new chat: convs=%v prompts=%v", fr.convs, fr.prompts)
	}
	if strings.Contains(fr.prompts[1], "search google") && strings.Contains(fr.prompts[1], "User: search") {
		t.Fatalf("delta resent history: %q", fr.prompts[1])
	}
	if !strings.Contains(fr.prompts[1], "now summarize") {
		t.Fatalf("delta missing new turn: %q", fr.prompts[1])
	}
}
