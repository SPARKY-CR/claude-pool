package gateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"claude/internal/transport"
)

func getModels(t *testing.T, srv *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer test-key")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestDynamicModelsFromClaude(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{catalog: map[string][]transport.ModelInfo{
		"a1": {
			{ID: "claude-new-9", DisplayName: "New 9", MinimumTier: "pro",
				Disabled: true, DisabledReason: "upgrade_required", InChatSelector: true},
			{ID: "claude-sonnet-9", DisplayName: "Sonnet 9", MinimumTier: "free",
				Default: true, InChatSelector: true},
		},
		"a2": {
			{ID: "claude-new-9", DisplayName: "New 9", MinimumTier: "pro", InChatSelector: true},
			{ID: "claude-extra-1", DisplayName: "Extra 1", MinimumTier: "free", InChatSelector: true},
		},
	}}
	srv := testServer(fr)
	rec := getModels(t, srv, "/v1/models", nil)
	body := rec.Body.String()
	if rec.Code != 200 || rec.Header().Get("X-Claude-Models-Source") != "claude" {
		t.Fatalf("models: %d %s", rec.Code, body)
	}
	// New model appears automatically; merge makes it available via a2.
	for _, want := range []string{"claude-new-9", "New 9", "claude-extra-1",
		`"minimum_tier":"pro"`, `"available":true`, `"default":true`} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q: %s", want, body)
		}
	}
	// Anthropic shape.
	rec = getModels(t, srv, "/v1/models", map[string]string{"anthropic-version": "2023-06-01"})
	body = rec.Body.String()
	for _, want := range []string{`"type":"model"`, `"display_name":"New 9"`, `"first_id":"claude-new-9"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("anthropic shape missing %q: %s", want, body)
		}
	}
	// Cache: second call within TTL does not refetch; refresh does.
	calls := fr.catalogCalls
	getModels(t, srv, "/v1/models", nil)
	if fr.catalogCalls != calls {
		t.Fatalf("cache miss: %d -> %d", calls, fr.catalogCalls)
	}
	// A newly released model appears on refresh, no code change.
	fr.catalog["a1"] = append(fr.catalog["a1"],
		transport.ModelInfo{ID: "claude-future-1", DisplayName: "Future 1",
			MinimumTier: "free", InChatSelector: true})
	rec = getModels(t, srv, "/v1/models?refresh=1", nil)
	if !strings.Contains(rec.Body.String(), "claude-future-1") {
		t.Fatalf("new model did not appear: %s", rec.Body.String())
	}
	// Stale cache refreshes after TTL.
	srv.modelsCache.fetchedAt = time.Now().Add(-time.Hour)
	calls = fr.catalogCalls
	getModels(t, srv, "/v1/models", nil)
	if fr.catalogCalls <= calls {
		t.Fatal("stale cache did not refresh")
	}
}

func TestModelsFallbackAndLastKnown(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{catalogErr: errors.New("down")}
	srv := testServer(fr)
	rec := getModels(t, srv, "/v1/models", nil)
	if rec.Header().Get("X-Claude-Models-Source") != "fallback" ||
		!strings.Contains(rec.Body.String(), Models[0]) {
		t.Fatalf("fallback: %s", rec.Body.String())
	}
	// Last-known cache wins over fallback when fetch later fails.
	fr.catalogErr = nil
	fr.catalog = map[string][]transport.ModelInfo{"a1": {
		{ID: "claude-live-1", DisplayName: "Live 1", InChatSelector: true}}}
	getModels(t, srv, "/v1/models?refresh=1", nil)
	fr.catalogErr = errors.New("down again")
	rec = getModels(t, srv, "/v1/models?refresh=1", nil)
	if rec.Header().Get("X-Claude-Models-Source") != "cache" ||
		!strings.Contains(rec.Body.String(), "claude-live-1") {
		t.Fatalf("last-known: %s", rec.Body.String())
	}
}

func TestCatalogModelSentVerbatimAndAccountPreferred(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{reply: "ok", catalog: map[string][]transport.ModelInfo{
		"a1": {{ID: "claude-pro-9", MinimumTier: "pro", Disabled: true,
			DisabledReason: "upgrade_required", InChatSelector: true}},
		"a2": {{ID: "claude-pro-9", MinimumTier: "pro", InChatSelector: true}},
	}}
	srv := testServer(fr)
	rec := post(t, srv, "/v1/chat/completions",
		`{"model":"claude-pro-9","messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}
	if len(fr.models) != 1 || fr.models[0] != "claude-pro-9" {
		t.Fatalf("web model sent: %q", fr.models)
	}
	if len(fr.calls) != 1 || fr.calls[0] != "a2" {
		t.Fatalf("should prefer account where model is enabled: %v", fr.calls)
	}
}
