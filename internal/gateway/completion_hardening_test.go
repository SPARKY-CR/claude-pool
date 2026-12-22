package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCountTokensAndCacheUsage(t *testing.T) {
	srv := &Server{APIKey: "k"}
	req := httptest.NewRequest("POST", "/v1/messages/count_tokens", strings.NewReader(`{"model":"x","system":"hello world","messages":[{"role":"user","content":"hi there"}]}`))
	req.Header.Set("x-api-key", "k")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("count_tokens %d %s", rec.Code, rec.Body)
	}
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["input_tokens"].(float64) <= 0 {
		t.Fatal(out)
	}
	if got := cacheReadTokens(outcome{PromptSent: "1234", ContextTokens: 10}); got != 9 {
		t.Fatal(got)
	}
	_ = http.MethodPost
}

func TestSlimPromptAndEnumRepair(t *testing.T) {
	tools := []Tool{{Name: "pick", Description: "Pick. " + strings.Repeat("long ", 100), Schema: json.RawMessage(`{"type":"object","properties":{"mode":{"type":"string","enum":["a","b"]}},"required":["mode"]}`)}}
	head := promptHead("sys", tools, "")
	if strings.Contains(head, strings.Repeat("long ", 20)) {
		t.Fatal("prompt not slimmed")
	}
	_, _, problem := validateToolOutput("<<<TOOL_CALL>>>\n{\"name\":\"pick\",\"arguments\":{\"mode\":\"c\"}}\n<<<END_TOOL_CALL>>>", tools)
	if problem == "" {
		t.Fatal("enum not validated")
	}
}

func TestToolChoiceEnforced(t *testing.T) {
	tools := []Tool{{Name: "a", Schema: []byte(`{"type":"object"}`)}}
	call := "<<<TOOL_CALL>>>\n{\"name\":\"a\",\"arguments\":{}}\n<<<END_TOOL_CALL>>>"
	if _, _, p := validateToolOutputChoice(call, tools, "none"); p == "" {
		t.Fatal("none not enforced")
	}
	if _, _, p := validateToolOutputChoice("plain", tools, "required"); p == "" {
		t.Fatal("required not enforced")
	}
	if _, _, p := validateToolOutputChoice(call, nil, ""); p == "" {
		t.Fatal("no-tools leak")
	}
	if effortFrom("none") != "off" {
		t.Fatal("effort none")
	}
}
