package gateway

import (
	"strings"
	"testing"
)

// Regression (Orcinus report, 2026-12-26): a request with a fresh
// explicit X-Session-Id must never be diverted to the shared
// auxiliary conversation, and a long ordinary system document that
// merely contains "SUMMARY" and "context" must not classify as an
// auxiliary side call.
func TestAuxiliarySessionIsolation(t *testing.T) {
	longDoc := "You are a coding agent.\n" +
		strings.Repeat("File listing with context lines and notes. ", 300) +
		"\nSUMMARY.md\nmore context lines here\n"
	cases := []struct {
		name string
		req  gwRequest
		want bool
	}{
		{"explicit session id, aux-looking system", gwRequest{
			SessionID: "fresh-session-1",
			System:    "Summarize the conversation and compress the context.",
			Turns:     []Turn{{Role: "user", Text: "hello"}},
		}, false},
		{"explicit session id, title system", gwRequest{
			SessionID: "fresh-session-2",
			System:    "Generate a short title for this chat.",
			Turns:     []Turn{{Role: "user", Text: "hello"}},
		}, false},
		{"long ordinary system doc with SUMMARY and context", gwRequest{
			System: longDoc,
			Turns:  []Turn{{Role: "user", Text: "fix the bug"}},
		}, false},
		{"long doc plus explicit session", gwRequest{
			SessionID: "fresh-session-3",
			System:    longDoc,
			Turns:     []Turn{{Role: "user", Text: "fix the bug"}},
		}, false},
		// Happy path: real auxiliary calls still detected.
		{"real summarization side call, no session", gwRequest{
			System: "You summarize conversations. Compress the chat history into a summary.",
			Turns:  []Turn{{Role: "user", Text: "user: hi\nassistant: hello"}},
		}, true},
		{"real title side call, no session", gwRequest{
			System: "Generate a short title for the conversation.",
			Turns:  []Turn{{Role: "user", Text: "hi"}},
		}, true},
		{"ordinary chat, no session", gwRequest{
			System: "You are a helpful assistant.",
			Turns:  []Turn{{Role: "user", Text: "summarize the context of this article"}},
		}, false},
	}
	for _, tc := range cases {
		if got := isAuxiliary(tc.req); got != tc.want {
			t.Errorf("%s: isAuxiliary = %v, want %v", tc.name, got, tc.want)
		}
	}
}
