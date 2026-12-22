package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/health"
	"claude/internal/transport"
)

func TestAccountsEndpointAuthAndStatuses(t *testing.T) {
	setupHome(t, "a1", "a2", "a3", "a4", "a5")
	srv := testServer(&fakeRunner{reply: "hi"})
	srv.Impersonate = "off"
	statuses := map[string]string{
		"a1": "ok", "a2": "invalid", "a3": "limited",
		"a4": "cloudflare", "a5": "network",
	}
	srv.HealthProbe = func(ctx context.Context, account string) health.Result {
		return health.Result{Account: account, Status: statuses[account],
			DefaultModel: "claude-sonnet-5-6", CheckedAt: time.Now().Unix()}
	}
	// Auth required.
	req := httptest.NewRequest(http.MethodGet, "/v1/accounts", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("no key: %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/accounts", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("accounts: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "fake-cookie") {
		t.Fatal("accounts payload leaked cookie")
	}
	var body struct {
		Accounts []health.Result `json:"accounts"`
		Summary  map[string]int  `json:"summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Accounts) != 5 {
		t.Fatalf("accounts = %+v", body.Accounts)
	}
	for _, s := range []string{"ok", "invalid", "limited", "cloudflare", "network"} {
		if body.Summary[s] != 1 {
			t.Errorf("summary[%s] = %d", s, body.Summary[s])
		}
	}
	// Deep /health carries the per-account summary, no secrets,
	// and stays ok (restart cannot fix a dead cookie).
	code, hbody := getHealth(t, srv)
	if code != 200 || hbody["status"] != "ok" {
		t.Fatalf("health: %d %v", code, hbody)
	}
	ah, ok := hbody["account_health"].(map[string]any)
	if !ok {
		t.Fatalf("account_health missing: %v", hbody)
	}
	st, ok := ah["statuses"].(map[string]any)
	if !ok || st["a2"] != "invalid" || st["a1"] != "ok" {
		t.Fatalf("statuses = %v", ah)
	}
	// Invalid account is skipped by completions.
	runner := &fakeRunner{reply: "hi"}
	srv.Runner = runner
	rec = post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("completion: %d %s", rec.Code, rec.Body.String())
	}
	for _, call := range runner.calls {
		if call == "a2" {
			t.Fatal("invalid account was used")
		}
	}
}

func TestAuthFailureBenchesAndSuccessReadmits(t *testing.T) {
	setupHome(t, "a1", "a2")
	runner := &fakeRunner{reply: "hi", status: map[string]int{"a1": 401}}
	srv := testServer(runner)
	srv.Impersonate = "off"
	// Force a1 first via pool order.
	srv.Pool = &accounts.Pool{OrderCfg: "a1 a2"}
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("failover completion: %d %s", rec.Code, rec.Body.String())
	}
	if !accounts.IsInvalid("a1") {
		t.Fatal("401 did not bench a1 as invalid")
	}
	// Fresh valid check readmits.
	srv.HealthProbe = func(ctx context.Context, account string) health.Result {
		return health.Result{Account: account, Status: "ok", CheckedAt: time.Now().Unix()}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/accounts", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || accounts.IsInvalid("a1") {
		t.Fatalf("readmission: %d invalid=%v", rec.Code, accounts.IsInvalid("a1"))
	}
}

func TestAllInvalidClearError(t *testing.T) {
	setupHome(t, "a1")
	accounts.MarkHealth("a1", accounts.HealthInvalid, "cookie invalid", "", time.Now())
	srv := testServer(&fakeRunner{reply: "hi"})
	srv.Impersonate = "off"
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 401 || !strings.Contains(rec.Body.String(), "invalid or expired") {
		t.Fatalf("all invalid: %d %s", rec.Code, rec.Body.String())
	}
}

// Regression (2026-12-22): a completion 404 means the conversation
// is gone, not that the account cookie died.
func TestCompletion404DoesNotBenchAccount(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{reply: "hi"})
	srv.noteAccountOutcome(&reqLogInfo{}, "a1",
		&transport.Error{Status: 404, Msg: "conversation not found"})
	if accounts.IsInvalid("a1") {
		t.Fatal("completion 404 marked healthy account invalid")
	}
}
