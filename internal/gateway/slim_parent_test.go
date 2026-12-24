package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSlimToolsSortsDedupesAndKeepsCore(t *testing.T) {
	tools := []Tool{
		{Name: "zeta", Description: "Zeta tool. Long tail that must go. More.",
			Schema: json.RawMessage(`{"type":"object","description":"root desc","properties":{"mode":{"type":"string","enum":["a","b"],"description":"the mode parameter with a very long explanation that keeps going and going and going beyond forty eight chars","default":"a","examples":["a"]},"nested":{"type":"object","properties":{"inner":{"type":"integer","description":"inner desc must drop"}}}},"required":["mode","mode"],"additionalProperties":false,"title":"T"}`)},
		{Name: "alpha", Description: "Alpha.", Schema: json.RawMessage(`{"type":"object","properties":{}}`)},
		{Name: "zeta", Description: "Duplicate zeta.", Schema: json.RawMessage(`{}`)},
	}
	out := slimTools(tools)
	if len(out) != 2 || out[0].Name != "alpha" || out[1].Name != "zeta" {
		t.Fatalf("order/dedupe wrong: %+v", out)
	}
	if out[1].Description != "Zeta tool." {
		t.Fatalf("desc = %q", out[1].Description)
	}
	s := string(out[1].Schema)
	for _, keep := range []string{`"enum":["a","b"]`, `"required":["mode"]`,
		`"additionalProperties":false`, `"type":"integer"`, `"mode"`, `"nested"`} {
		if !strings.Contains(s, keep) {
			t.Fatalf("schema lost %s: %s", keep, s)
		}
	}
	for _, drop := range []string{"default", "examples", "title", "root desc",
		"inner desc must drop", "beyond forty eight"} {
		if strings.Contains(s, drop) {
			t.Fatalf("schema kept %q: %s", drop, s)
		}
	}
	// Stable under input reordering: same hash, no delta resend.
	if toolsHash(tools) != toolsHash([]Tool{tools[1], tools[0]}) {
		t.Fatal("toolsHash not stable under reorder")
	}
}

func TestDedupeRemindersAcrossPrompt(t *testing.T) {
	rem := "<system-reminder>same note</system-reminder>"
	p := buildPrompt("sys "+rem, nil, "", []Turn{
		{Role: "user", Text: rem + " hello"},
		{Role: "user", Text: rem + " again <system-reminder>other</system-reminder>"},
	})
	if strings.Count(p, "same note") != 1 {
		t.Fatalf("reminder not deduped: %s", p)
	}
	if !strings.Contains(p, "other") || !strings.Contains(p, "hello") {
		t.Fatalf("content lost: %s", p)
	}
	// Delta dedupe against known hashes from earlier turns.
	d := dedupeReminders(rem+" new", reminderHashes(rem))
	if strings.Contains(d, "same note") || !strings.Contains(d, "new") {
		t.Fatalf("known reminder resent: %q", d)
	}
}

func TestDeltaCarriesParentUUID(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{reply: "hi"}
	srv := testServer(fr)
	body1 := `{"messages":[{"role":"user","content":"hello"}]}`
	post(t, srv, "/v1/chat/completions", body1, "test-key")
	body2 := `{"messages":[{"role":"user","content":"hello"},
	 {"role":"assistant","content":"hi"},{"role":"user","content":"next"}]}`
	post(t, srv, "/v1/chat/completions", body2, "test-key")
	if len(fr.parents) != 2 || fr.parents[0] != "" || fr.parents[1] != "parent-a1-1" {
		t.Fatalf("parents = %v, want [ parent-a1-1]", fr.parents)
	}
	if fr.convs[1] == "" {
		t.Fatal("second send must reuse conversation")
	}
}

func TestRecapHeadlessInProjectMode(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeProjectRunner{fakeRunner: fakeRunner{reply: "hi"}}
	srv := testServer(fr)
	on := true
	srv.ProjectMode = &on
	post(t, srv, "/v1/chat/completions", projectBody, "test-key")
	// Force failover to a2 on the continuation: recap must not
	// resend the seeded header.
	fr.limited = map[string]bool{"a1": true}
	fr.retryAfter = "3600"
	body2 := strings.Replace(projectBody, `"hello"`,
		`"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"next"`, 1)
	post(t, srv, "/v1/chat/completions", body2, "test-key")
	last := fr.prompts[len(fr.prompts)-1]
	if strings.Contains(last, "SECRET_RULE_XYZ") || strings.Contains(last, "read_file") {
		t.Fatalf("recap resent header: %s", last)
	}
}
