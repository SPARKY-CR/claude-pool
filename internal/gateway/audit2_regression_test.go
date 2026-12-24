package gateway

// Regression tests for Orcinus audit2 (N1-N10). Full inverted
// reproductions were run during the fix; these guard the core
// invariants in-tree.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegression2ProjectHashCanonical(t *testing.T) {
	_, h1 := projectHeader("sys at 2026-12-24 10:00:00", nil)
	_, h2 := projectHeader("sys at 2026-12-24 11:30:00", nil)
	if h1 != h2 {
		t.Fatalf("volatile system minted new project hash: %s vs %s", h1, h2)
	}
}

func TestRegression2ForgetConvClearsCurrent(t *testing.T) {
	setupHome(t, "a1")
	s := testServer(&fakeRunner{reply: "ok"})
	s.mu.Lock()
	s.loadSessionsLocked()
	s.sessions["k"] = &gwSession{Key: "k", Account: "a1", ConvID: "gone",
		Convs: map[string]string{"a1": "gone"}, Parents: map[string]string{"a1": "p"}}
	s.mu.Unlock()
	s.forgetConv("a1", "gone")
	s.mu.Lock()
	defer s.mu.Unlock()
	got := s.sessions["k"]
	if got != nil && (got.ConvID != "" || got.Account != "" || got.Convs["a1"] != "") {
		t.Fatalf("forgotten conv resurrected: %+v", got)
	}
}

func TestRegression2HealthXAPIKey(t *testing.T) {
	setupHome(t, "a1")
	s := testServer(&fakeRunner{reply: "ok"})
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("x-api-key", "test-key")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "accounts") {
		t.Fatalf("health x-api-key: %s", rec.Body.String())
	}
}
