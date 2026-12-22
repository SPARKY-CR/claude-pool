package gateway

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validSummary = "Goal: ship the parser\n" +
	"Decisions and reasons: hand-written, for control\n" +
	"Constraints: never delete files\n" +
	"Files and code state: main.go half done\n" +
	"Open items: finish lexer\n" +
	"Exact names, numbers and commands: go test ./... port 8787"

func TestValidateSemanticSummary(t *testing.T) {
	if got := validateSemanticSummary(validSummary); got != validSummary {
		t.Fatalf("valid summary rejected: %q", got)
	}
	bad := []string{
		"just a paragraph about the work so far, no template at all here",
		"Goal: x\nConstraints: y\nDecisions and reasons: z\n" +
			"Files and code state: a\nOpen items: b\nExact names, numbers and commands: c",
		"Here is the summary:\n" + validSummary,
		"Goal:\nDecisions and reasons: x\nConstraints: y\n" +
			"Files and code state: a\nOpen items: b\nExact names, numbers and commands: c",
		"Goal: x\nDecisions and reasons: y\nConstraints: z\n" +
			"Files and code state: a\nOpen items: b",
	}
	for i, text := range bad {
		if got := validateSemanticSummary(text); got != "" {
			t.Fatalf("bad summary %d accepted: %q", i, got)
		}
	}
	long := validSummary + strings.Repeat(" extra detail", 2000)
	got := validateSemanticSummary(long)
	if got == "" || runeLen(got) > maxSemanticSummaryChars+40 {
		t.Fatalf("oversize summary not capped: %d chars", runeLen(got))
	}
	// Tool protocol in a summary is stripped, never carried over.
	withProto := strings.Replace(validSummary, "ship the parser",
		"ship the parser "+toolCallOpen+`{"name":"x","arguments":{}}`+toolCallClose, 1)
	if got := validateSemanticSummary(withProto); strings.Contains(got, toolCallOpen) {
		t.Fatalf("tool protocol survived summary: %q", got)
	}
}

func TestExtractAnchorsDedupCapAndSecrets(t *testing.T) {
	prior := []Turn{
		{Role: "user", Text: "You must never delete files.\n" +
			"You must never delete files.\n" +
			"Run `go test ./...` then ./claude serve --port 8787\n" +
			"sessionKey is fake-secret-value, cookie: abc\n" +
			"Config key rotation_threshold_tokens in main.go"},
		{Role: "assistant", Text: "```go\nfunc main() { println(\"hi\") }\n```"},
	}
	anchors := extractAnchors(prior)
	joined := strings.Join(anchors, "\n")
	for _, want := range []string{
		"You must never delete files.",
		"go test ./...",
		"rotation_threshold_tokens",
		"main.go",
		"func main()",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("anchor missing %q:\n%s", want, joined)
		}
	}
	if strings.Count(joined, "You must never delete files.") != 1 {
		t.Fatalf("anchor not deduped:\n%s", joined)
	}
	if strings.Contains(joined, "fake-secret-value") ||
		strings.Contains(strings.ToLower(joined), "sessionkey") {
		t.Fatalf("secret anchored:\n%s", joined)
	}
	// Caps hold under a flood of distinct instructions.
	var flood []Turn
	for i := 0; i < 200; i++ {
		flood = append(flood, Turn{Role: "user",
			Text: fmt.Sprintf("You must always keep rule number %d exactly as written here", i)})
	}
	capped := extractAnchors(flood)
	total := 0
	for _, a := range capped {
		total += runeLen(a)
	}
	if len(capped) > maxAnchors || total > maxAnchorChars {
		t.Fatalf("anchor caps broken: %d anchors, %d chars", len(capped), total)
	}
}

func TestRetrievalHitAndNoHit(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{})
	older := []Turn{
		{Role: "user", Text: "The ZEBRA_QUOTA_42 calibration value is 17 units " +
			"for the flux capacitor module."},
		{Role: "assistant", Text: "Noted. sessionKey=fake-secret " +
			toolCallOpen + `{"name":"x","arguments":{}}` + toolCallClose},
	}
	srv.indexRotatedLocked("auto:test", older)
	sess := &gwSession{Key: "auto:test"}

	// Entity reference hits and injects the original excerpt, sanitized.
	block, ids := srv.retrieveLocked(sess, []Turn{
		{Role: "user", Text: "What was the ZEBRA_QUOTA_42 calibration value?"}})
	if block == "" || len(ids) == 0 {
		t.Fatal("retrieval missed an entity reference")
	}
	if !strings.Contains(block, "17 units") ||
		!strings.Contains(block, "Retrieved earlier context") {
		t.Fatalf("retrieval block wrong:\n%s", block)
	}
	if strings.Contains(block, "fake-secret") || strings.Contains(block, toolCallOpen) {
		t.Fatalf("retrieval leaked secret/protocol:\n%s", block)
	}
	// Same segment is not injected again.
	sess.RetrievedIDs = ids
	if block, _ := srv.retrieveLocked(sess, []Turn{
		{Role: "user", Text: "ZEBRA_QUOTA_42 again please"}}); block != "" {
		t.Fatalf("retrieval repeated same segment:\n%s", block)
	}
	// Unrelated message does not hit.
	sess.RetrievedIDs = nil
	if block, _ := srv.retrieveLocked(sess, []Turn{
		{Role: "user", Text: "Write a poem about autumn leaves falling"}}); block != "" {
		t.Fatalf("retrieval hit on unrelated message:\n%s", block)
	}
	// One common word alone is below threshold.
	if block, _ := srv.retrieveLocked(sess, []Turn{
		{Role: "user", Text: "calibration"}}); block != "" {
		t.Fatalf("retrieval hit below threshold:\n%s", block)
	}
}

func TestMemoryIndexPrivacyAndCaps(t *testing.T) {
	setupHome(t, "a1")
	srv := testServer(&fakeRunner{})
	var older []Turn
	for i := 0; i < 200; i++ {
		older = append(older, Turn{Role: "user",
			Text: fmt.Sprintf("segment filler %d %s", i, strings.Repeat("word ", 60))})
	}
	srv.indexRotatedLocked("auto:private-session", older)
	info, err := os.Stat(filepath.Join(os.Getenv("HOME"), memoryFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("memory file mode %v, want 600", info.Mode().Perm())
	}
	b, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), memoryFile))
	if strings.Contains(string(b), "private-session") {
		t.Fatal("raw session key stored in memory index")
	}
	entry := srv.memory[hashOf("auto:private-session")]
	if entry == nil {
		t.Fatal("memory entry missing")
	}
	total := 0
	for _, seg := range entry.Segments {
		total += runeLen(seg.Text)
		if runeLen(seg.Text) > maxSegmentChars {
			t.Fatalf("segment over cap: %d", runeLen(seg.Text))
		}
	}
	if len(entry.Segments) > maxSegmentsPerSess || total > maxIndexCharsPerSes {
		t.Fatalf("index caps broken: %d segments, %d chars", len(entry.Segments), total)
	}
}

func TestRotationSemanticFallbackDeterministic(t *testing.T) {
	setupHome(t, "a1")
	// Summary reply is not in template form: rotation must fall back
	// to the deterministic state note and still succeed seamlessly.
	fr := &fakeRunner{replies: []string{"answer one", "sorry, no template here at all, just prose", "answer two"}}
	srv := testServer(fr)
	srv.RotationThreshold = 50
	rec := post(t, srv, "/v1/chat/completions", longHistory(""), "test-key")
	if rec.Code != 200 {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	hist2 := longHistory(`{"role":"assistant","content":"answer one"},` +
		`{"role":"user","content":"next question"}`)
	rec = post(t, srv, "/v1/chat/completions", hist2, "test-key")
	if rec.Code != 200 {
		t.Fatalf("second: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Claude-Pool-Rotation") != "rotated" {
		t.Fatal("rotation header missing on fallback")
	}
	seed := fr.prompts[len(fr.prompts)-1]
	if !strings.Contains(seed, "Session state note") ||
		!strings.Contains(seed, "Verbatim anchors") {
		t.Fatalf("fallback seed missing state/anchors:\n%s", seed)
	}
	if strings.Contains(rec.Body.String(), "sorry, no template") {
		t.Fatalf("failed summary leaked to client: %s", rec.Body.String())
	}
}

func TestRetrievalAfterRotationEndToEnd(t *testing.T) {
	setupHome(t, "a1")
	fr := &fakeRunner{replies: []string{"answer one", validSummary, "answer two", "answer three"}}
	srv := testServer(fr)
	srv.RotationThreshold = 50
	// Long history whose oldest turn carries a unique entity; enough
	// turns that it rotates out of the verbatim tail.
	var b strings.Builder
	b.WriteString(`{"messages":[{"role":"user","content":"ZEBRA_QUOTA_42 calibration is 17 units ` +
		strings.Repeat("detail ", 60) + `"},`)
	for i := 0; i < 4; i++ {
		b.WriteString(fmt.Sprintf(`{"role":"assistant","content":"step %d %s"},`, i, strings.Repeat("work ", 40)))
		b.WriteString(fmt.Sprintf(`{"role":"user","content":"continue %d %s"},`, i, strings.Repeat("more ", 40)))
	}
	b.WriteString(`{"role":"assistant","content":"ready"}]}`)
	hist1 := b.String()
	rec := post(t, srv, "/v1/chat/completions", hist1, "test-key")
	if rec.Code != 200 {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	// Rotation turn.
	hist2 := strings.TrimSuffix(hist1, "]}") +
		`,{"role":"assistant","content":"answer one"},{"role":"user","content":"next step"}]}`
	rec = post(t, srv, "/v1/chat/completions", hist2, "test-key")
	if rec.Code != 200 || rec.Header().Get("X-Claude-Pool-Rotation") != "rotated" {
		t.Fatalf("rotation: %d %s", rec.Code, rec.Body.String())
	}
	// Later delta referencing the rotated-out entity retrieves it.
	hist3 := strings.TrimSuffix(hist2, "]}") +
		`,{"role":"assistant","content":"answer two"},` +
		`{"role":"user","content":"Remind me of the ZEBRA_QUOTA_42 calibration"}]}`
	rec = post(t, srv, "/v1/chat/completions", hist3, "test-key")
	if rec.Code != 200 {
		t.Fatalf("third: %d %s", rec.Code, rec.Body.String())
	}
	last := fr.prompts[len(fr.prompts)-1]
	if !strings.Contains(last, "Retrieved earlier context") ||
		!strings.Contains(last, "17 units") {
		t.Fatalf("retrieval not injected into delta:\n%s", last)
	}
	if strings.Contains(rec.Body.String(), "Retrieved earlier") {
		t.Fatalf("retrieval leaked to client: %s", rec.Body.String())
	}
}
