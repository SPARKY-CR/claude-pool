package gateway

import (
	"fmt"
	"strings"
	"testing"
)

func longHistory(extra string) string {
	var b strings.Builder
	b.WriteString(`{"messages":[{"role":"system","content":"Be careful. Never delete files."},`)
	b.WriteString(`{"role":"user","content":"GOAL_MARKER build the parser in main.go ` +
		strings.Repeat("detail ", 80) + `"},`)
	b.WriteString(`{"role":"assistant","content":"Decided: use a hand-written parser. ` +
		strings.Repeat("reasoning ", 80) + `"},`)
	b.WriteString(`{"role":"user","content":"continue ` + strings.Repeat("more ", 80) + `"}`)
	if extra != "" {
		b.WriteString("," + extra)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestRotationThresholdAndSeamlessContinuation(t *testing.T) {
	setupHome(t, "a1")
	summary := "Goal: build the parser in main.go\n" +
		"Decisions and reasons: hand-written parser, because control\n" +
		"Constraints: never delete files\n" +
		"Files and code state: main.go started\n" +
		"Open items: finish parser\n" +
		"Exact names, numbers and commands: main.go"
	fr := &fakeRunner{replies: []string{"answer one", summary, "answer two", "answer three"}}
	srv := testServer(fr)
	srv.RotationThreshold = 50 // tiny, to trigger in test

	rec := post(t, srv, "/v1/chat/completions", longHistory(""), "test-key")
	if rec.Code != 200 {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Claude-Pool-Rotation") != "" {
		t.Fatal("rotated on first turn")
	}

	// Second request crosses threshold: rotate to fresh conversation.
	hist2 := longHistory(`{"role":"assistant","content":"answer one"},` +
		`{"role":"user","content":"TAIL_MARKER next question"}`)
	rec = post(t, srv, "/v1/chat/completions", hist2, "test-key")
	if rec.Code != 200 {
		t.Fatalf("second: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Claude-Pool-Rotation") != "rotated" {
		t.Fatalf("rotation header missing: %v", rec.Header())
	}
	// Call 1 is the semantic-summary attempt in the old conversation;
	// call 2 is the rotation seed in a fresh conversation.
	if fr.convs[1] != "conv-a1" || !strings.Contains(fr.prompts[1], "Session summary request") {
		t.Fatalf("summary attempt wrong: convs=%v prompt=%q", fr.convs, fr.prompts[1])
	}
	if fr.convs[2] != "" {
		t.Fatalf("rotation reused old conversation: %v", fr.convs)
	}
	seed := fr.prompts[2]
	for _, want := range []string{
		"Be careful. Never delete files.", // system verbatim
		"Session summary", "Goal: build the parser",
		"Decisions and reasons:", "hand-written parser",
		"Verbatim anchors", "main.go",
		"TAIL_MARKER next question", // delta verbatim
	} {
		if !strings.Contains(seed, want) {
			t.Fatalf("seed missing %q:\n%s", want, seed)
		}
	}
	if strings.Contains(rec.Body.String(), "Session summary") ||
		strings.Contains(rec.Body.String(), "rotated") {
		t.Fatalf("rotation leaked to client: %s", rec.Body.String())
	}

	// Third request: pure delta into the rotated conversation, and
	// spacing prevents an immediate second rotation.
	hist3 := longHistory(`{"role":"assistant","content":"answer one"},` +
		`{"role":"user","content":"TAIL_MARKER next question"},` +
		`{"role":"assistant","content":"answer two"},` +
		`{"role":"user","content":"third question"}`)
	rec = post(t, srv, "/v1/chat/completions", hist3, "test-key")
	if rec.Code != 200 {
		t.Fatalf("third: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Claude-Pool-Rotation") != "" {
		t.Fatal("rotated again immediately (loop)")
	}
	last := fr.prompts[len(fr.prompts)-1]
	if !strings.Contains(last, "third question") ||
		strings.Contains(last, "Session summary") ||
		strings.Contains(last, "GOAL_MARKER") {
		t.Fatalf("continuation not pure delta: %q", last)
	}
	if fr.convs[len(fr.convs)-1] != "conv-a1" {
		t.Fatalf("continuation conversation: %v", fr.convs)
	}
}

func TestNoRotationMidToolCall(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{replies: []string{"done"}}
	srv := testServer(fr)
	srv.RotationThreshold = 10
	// Seed an over-threshold session whose last assistant turn called
	// a tool; the next request carries the tool result.
	userText := "read main.go " + strings.Repeat("please ", 60)
	prior := []Turn{
		{Role: "user", Text: userText},
		{Role: "assistant", Calls: []ToolCall{
			{ID: "call_1", Name: "read_file", Arguments: `{"path":"main.go"}`}}},
	}
	srv.sessions = map[string]*gwSession{
		"auto:x": {Key: "auto:x", Account: "a1", ConvID: "conv-a1",
			SystemHash: hashOf(""), TurnHashes: turnHashes(prior),
			EstTokens: 9999, UpdatedAt: 9999999999},
	}
	tools := `,"tools":[{"type":"function","function":{"name":"read_file",` +
		`"description":"Read","parameters":{"type":"object"}}}]}`
	body := `{"messages":[{"role":"user","content":"` + userText + `"},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function",` +
		`"function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"file body"}]` + tools + `}`
	rec := post(t, srv, "/v1/chat/completions", body, "test-key")
	if rec.Code != 200 {
		t.Fatalf("tool continuation: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Claude-Pool-Rotation") != "" {
		t.Fatal("rotated mid tool-call sequence")
	}
	if len(fr.convs) != 1 || fr.convs[0] != "conv-a1" {
		t.Fatalf("tool continuation left conversation: %v", fr.convs)
	}
}

func TestRotationSeedClearsStaleToolOutputs(t *testing.T) {
	var prior []Turn
	prior = append(prior, Turn{Role: "user", Text: "GOAL fix util.go, must keep API stable"})
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("call_%d", i)
		prior = append(prior, Turn{Role: "assistant", Calls: []ToolCall{
			{ID: id, Name: "read_file", Arguments: `{"path":"util.go"}`}}})
		prior = append(prior, Turn{Role: "tool", CallID: id,
			Text: "STALE_BLOB " + strings.Repeat("x", 500)})
	}
	prior = append(prior, Turn{Role: "user", Text: "TODO: remaining open item"})
	seed := buildRotationPrompt("System rules.", nil, "", prior,
		[]Turn{{Role: "user", Text: "next"}})
	for _, want := range []string{
		"System rules.", "Goal:", "GOAL fix util.go",
		"Constraints", "must keep API stable",
		"Files touched:", "util.go",
		"Open items", "remaining open item",
		"Tool read_file result (output cleared)",
		"Older history summarized",
	} {
		if !strings.Contains(seed, want) {
			t.Fatalf("seed missing %q:\n%s", want, seed)
		}
	}
	// Stale blobs only survive inside the verbatim recent tail
	// (last 6 turns = 3 tool results), not in the cleared summary.
	if n := strings.Count(seed, strings.Repeat("x", 500)); n > 3 {
		t.Fatalf("stale tool output not cleared: %d full blobs", n)
	}
}

func TestShouldRotateGuards(t *testing.T) {
	srv := testServer(&fakeRunner{})
	srv.RotationThreshold = 100
	prior := []Turn{{Role: "user", Text: "q"}}
	delta := []Turn{{Role: "user", Text: "next"}}
	if srv.shouldRotate(nil, prior, delta) {
		t.Fatal("rotated without session")
	}
	if srv.shouldRotate(&gwSession{EstTokens: 50}, prior, delta) {
		t.Fatal("rotated below threshold")
	}
	if srv.shouldRotate(&gwSession{EstTokens: 500}, nil, delta) {
		t.Fatal("rotated on first turn")
	}
	if srv.shouldRotate(&gwSession{EstTokens: 500, Rotations: maxRotationsPerSession},
		prior, delta) {
		t.Fatal("rotated past cap")
	}
	if !srv.shouldRotate(&gwSession{EstTokens: 500}, prior, delta) {
		t.Fatal("did not rotate over threshold")
	}
	srv.RotationThreshold = -1
	if srv.shouldRotate(&gwSession{EstTokens: 500}, prior, delta) {
		t.Fatal("rotated while disabled")
	}
}
