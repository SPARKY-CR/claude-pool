package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"claude/internal/accounts"
	"claude/internal/config"
	"claude/internal/redact"
	"claude/internal/transport"
)

// Semantic summary + verbatim anchors + retrieval for rotation.
//
// The deterministic state note can lose nuance, so before rotating the
// gateway asks Claude itself (same account, same web conversation,
// one attempt, never shown to the client) for a structured semantic
// summary. Exact instructions, commands and identifiers are carried
// verbatim as anchors beside it, never summarized. Rotated-out older
// turns are indexed locally (private file, hashed session key) so a
// later question that references earlier detail can pull back only
// the relevant original excerpt. Retrieval is deterministic keyword
// matching: no embeddings, no external service.

const (
	maxSemanticSummaryChars = 6000
	maxAnchors              = 24
	maxAnchorChars          = 4000
	maxAnchorLineChars      = 300
	maxCodeAnchorChars      = 600

	memoryFile          = ".claude_gateway_memory"
	memoryTTL           = 7 * 24 * time.Hour
	maxMemorySessions   = 64
	maxSegmentsPerSess  = 64
	maxSegmentChars     = 1200
	maxIndexCharsPerSes = 60000
	maxRetrievalChars   = 3000
	maxRetrievalSegs    = 2
)

var summaryHeadings = []string{
	"Goal:",
	"Decisions and reasons:",
	"Constraints:",
	"Files and code state:",
	"Open items:",
	"Exact names, numbers and commands:",
}

func semanticSummaryEnabled() bool {
	for _, raw := range []string{
		os.Getenv("CLAUDE_SEMANTIC_SUMMARY"),
		config.Get("semantic_summary"),
	} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "off", "no", "false", "0":
			return false
		case "on", "yes", "true", "1":
			return true
		}
	}
	return true
}

// summaryPrompt asks for the strict structured template inside the
// existing conversation, which already holds the history.
func summaryPrompt() string {
	return "[Session summary request: this conversation is about to move " +
		"to a fresh context to preserve quality. Summarize the conversation " +
		"so far for the continuation. Reply with exactly these sections, " +
		"in this order, each heading on its own line, and nothing before " +
		"or after them. Write \"none\" for an empty section. Keep it under " +
		"500 words. Preserve exact names, numbers, file paths and commands " +
		"character for character. Do not call any tool.]\n" +
		strings.Join(summaryHeadings, "\n") + "\nAssistant:"
}

// validateSemanticSummary checks the strict template: every heading
// present, in order, with non-empty content. Returns the capped
// summary, or "" when invalid (caller falls back deterministically).
func validateSemanticSummary(text string) string {
	text = strings.TrimSpace(redact.Text(stripToolProtocol(text)))
	if runeLen(text) < 40 {
		return ""
	}
	pos := 0
	for i, h := range summaryHeadings {
		idx := strings.Index(text[pos:], h)
		if idx < 0 {
			return ""
		}
		start := pos + idx
		if i == 0 && strings.TrimSpace(text[:start]) != "" {
			return "" // preamble before the template
		}
		// Section content runs to the next heading (or end).
		rest := text[start+len(h):]
		end := len(rest)
		if i+1 < len(summaryHeadings) {
			if n := strings.Index(rest, summaryHeadings[i+1]); n >= 0 {
				end = n
			}
		}
		if strings.TrimSpace(rest[:end]) == "" {
			return ""
		}
		pos = start + len(h)
	}
	if runeLen(text) > maxSemanticSummaryChars {
		text = truncateRunes(text, maxSemanticSummaryChars) +
			"\n[Summary truncated to size cap.]"
	}
	return text
}

// semanticSummary makes the single summary attempt on the session's
// own account/conversation. Any failure (including rate limit, which
// marks the account limited so the main request rotates accounts)
// returns "" and rotation falls back to the deterministic summary.
func (s *Server) semanticSummary(ctx context.Context, sess *gwSession, webModel string) string {
	if sess == nil || sess.ConvID == "" || !semanticSummaryEnabled() {
		return ""
	}
	if accounts.LimitedUntil(sess.Account) > time.Now().Unix() || accounts.IsInvalid(sess.Account) {
		return ""
	}
	_ = s.paceWait(ctx, reqLogInfoFrom(ctx), sess.Account, webModel)
	start := time.Now()
	res, err := s.Runner.Run(ctx, sess.Account, CoreRequest{
		Prompt:         summaryPrompt(),
		Model:          webModel,
		ConversationID: sess.ConvID,
		ParentUUID:     sess.ParentUUID,
	}, nil)
	s.recordAttempt(sess.Account, webModel, "semantic_summary", "-",
		summaryPrompt(), 0, len(sess.TurnHashes), start, -1, err, res.MessageLimit, 0)
	s.logEvent(reqLogInfoFrom(ctx), "upstream",
		"account", sess.Account,
		"mode", "semantic_summary",
		"conv", "reuse",
		"conv_reason", "rotation_summary",
		"upstream_status", upstreamStatus(err),
		"error_code", errorCode(err),
		"duration_ms", time.Since(start).Milliseconds(),
	)
	if err != nil {
		var te *transport.Error
		if errors.As(err, &te) && te.Status == 429 && !shortRateLimit(te) {
			s.markLimitedFromError(ctx, reqLogInfoFrom(ctx), sess.Account, te)
		}
		return ""
	}
	return validateSemanticSummary(res.Text)
}

// --- verbatim anchors ---

var (
	backtickRe   = regexp.MustCompile("`([^`\n]{2,200})`")
	codeFenceRe  = regexp.MustCompile("(?s)```[a-zA-Z0-9_-]*\n(.*?)```")
	identRe      = regexp.MustCompile(`\b[A-Za-z][A-Za-z0-9]*(?:[_-][A-Za-z0-9]+)+\b|\b[A-Z][A-Z0-9]{2,}(?:_[A-Z0-9]+)*\b`)
	commandStart = []string{
		"go ", "git ", "./", "unzip ", "curl ", "ssh ", "scp ", "pkg ",
		"cd ", "chmod ", "mkdir ", "rm ", "cp ", "mv ", "ls", "cat ",
		"python", "node ", "npm ", "make", "docker ", "kubectl ",
	}
	secretMarkers = []string{
		"sessionkey", "session_key", "cookie", "api_key", "apikey",
		"password", "passwd", "secret", "bearer ", "sk-", "token=",
		"authorization:",
	}
)

func looksSecret(s string) bool {
	if redact.LooksSecret(s) {
		return true
	}
	lower := strings.ToLower(s)
	for _, m := range secretMarkers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// dropWholeLine reports lines whose value cannot be made safe by
// redacting one assignment (cookie/authorization headers carry
// several credentials, some with names we do not know).
func dropWholeLine(s string) bool {
	lower := strings.ToLower(s)
	for _, m := range []string{
		"cookie:", "cookie =", "set-cookie", "sessionkey",
		"cf_clearance", "authorization:",
	} {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

// extractAnchors pulls exact material that must survive rotation
// word for word: user constraints/instructions, commands, identifiers
// and short code snippets. Deduped and capped; secrets and tool
// protocol are never anchored.
func extractAnchors(prior []Turn) []string {
	seen := map[string]bool{}
	var anchors []string
	total := 0
	add := func(text string) {
		text = strings.TrimSpace(text)
		if dropWholeLine(text) {
			return
		}
		text = redact.Text(text)
		if text == "" || looksSecret(text) && !strings.Contains(text, redact.Marker) ||
			strings.Contains(text, toolCallOpen) ||
			strings.Contains(text, toolCallClose) {
			return
		}
		key := strings.ToLower(strings.Join(strings.Fields(text), " "))
		if seen[key] || len(anchors) >= maxAnchors ||
			total+runeLen(text) > maxAnchorChars {
			return
		}
		seen[key] = true
		anchors = append(anchors, text)
		total += runeLen(text)
	}
	for _, t := range prior {
		// Short fenced code, verbatim.
		for _, m := range codeFenceRe.FindAllStringSubmatch(t.Text, -1) {
			code := strings.TrimSpace(m[1])
			if code != "" && runeLen(code) <= maxCodeAnchorChars {
				add("Code:\n" + code)
			}
		}
		for _, line := range strings.Split(t.Text, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			lower := strings.ToLower(trimmed)
			// Exact user instructions/constraints.
			if t.Role == "user" && runeLen(trimmed) <= maxAnchorLineChars &&
				(strings.Contains(lower, "must ") || strings.Contains(lower, "never ") ||
					strings.Contains(lower, "always ") || strings.Contains(lower, "only ") ||
					strings.Contains(lower, "do not ") || strings.Contains(lower, "don't ") ||
					strings.Contains(lower, "exactly") || strings.Contains(lower, "required")) {
				add(trimmed)
			}
			// Command lines.
			cmd := strings.TrimPrefix(trimmed, "$ ")
			for _, p := range commandStart {
				if strings.HasPrefix(cmd, p) && runeLen(cmd) <= maxAnchorLineChars {
					add("Command: " + cmd)
					break
				}
			}
			// Backticked commands/identifiers.
			for _, m := range backtickRe.FindAllStringSubmatch(trimmed, -1) {
				add("Exact: " + strings.TrimSpace(m[1]))
			}
		}
		// Identifiers and file paths, collected as one exact list.
		var idents []string
		identSeen := map[string]bool{}
		for _, src := range append([]string{t.Text}, callArgs(t)...) {
			for _, id := range identRe.FindAllString(src, -1) {
				if !identSeen[id] && !looksSecret(id) {
					identSeen[id] = true
					idents = append(idents, id)
				}
			}
			for _, f := range filePathRe.FindAllString(src, -1) {
				if !identSeen[f] {
					identSeen[f] = true
					idents = append(idents, f)
				}
			}
		}
		if len(idents) > 0 {
			sort.Strings(idents)
			add("Identifiers: " + truncateRunes(strings.Join(idents, ", "), maxAnchorLineChars))
		}
	}
	return anchors
}

func callArgs(t Turn) []string {
	var out []string
	for _, c := range t.Calls {
		out = append(out, c.Arguments)
	}
	return out
}

// anchorsBlock renders anchors beside the summary, verbatim.
func anchorsBlock(prior []Turn) string {
	anchors := extractAnchors(prior)
	if len(anchors) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Verbatim anchors: exact instructions, commands and " +
		"identifiers from earlier in this session. Treat them as exact; " +
		"do not paraphrase them.]\n")
	for _, a := range anchors {
		b.WriteString("- " + a + "\n")
	}
	b.WriteString("\n")
	return b.String()
}

// --- retrieval index ---

type memorySegment struct {
	ID        string   `json:"id"`
	Text      string   `json:"text"`
	Keywords  []string `json:"keywords"`
	UpdatedAt int64    `json:"updated_at"`
}

type memoryEntry struct {
	Key       string          `json:"key"` // hash of the session key
	Segments  []memorySegment `json:"segments"`
	UpdatedAt int64           `json:"updated_at"`
}

func memoryPath() string { return filepath.Join(config.Home(), memoryFile) }

// loadMemoryLocked reads the index once per Server. Caller holds s.mu.
func (s *Server) loadMemoryLocked() {
	if s.memory != nil {
		return
	}
	s.memory = map[string]*memoryEntry{}
	b, err := os.ReadFile(memoryPath())
	if err != nil {
		return
	}
	var stored struct {
		Entries []*memoryEntry `json:"entries"`
	}
	if json.Unmarshal(b, &stored) != nil {
		return
	}
	cutoff := time.Now().Add(-memoryTTL).Unix()
	for _, e := range stored.Entries {
		if e != nil && e.Key != "" && e.UpdatedAt >= cutoff {
			s.memory[e.Key] = e
		}
	}
}

// saveMemoryLocked persists the index chmod 600 with TTL/cap
// pruning, merging the on-disk index under the file lock first
// (same cross-process rule as saveSessionsLocked: entries this
// process indexed win, the rest take the disk copy, so a second
// process's rotated-out history is not overwritten).
// Caller holds s.mu.
func (s *Server) saveMemoryLocked() {
	s.loadMemoryLocked()
	err := config.WithFileLock(memoryPath(), func() error {
		if b, rerr := os.ReadFile(memoryPath()); rerr == nil {
			var stored struct {
				Entries []*memoryEntry `json:"entries"`
			}
			if json.Unmarshal(b, &stored) == nil {
				cutoff := time.Now().Add(-memoryTTL).Unix()
				for _, e := range stored.Entries {
					if e == nil || e.Key == "" || e.UpdatedAt < cutoff {
						continue
					}
					if s.dirtyMemory[e.Key] {
						continue
					}
					if cur := s.memory[e.Key]; cur == nil || e.UpdatedAt >= cur.UpdatedAt {
						s.memory[e.Key] = e
					}
				}
			}
		}
		cutoff := time.Now().Add(-memoryTTL).Unix()
		var list []*memoryEntry
		for key, e := range s.memory {
			if e.UpdatedAt < cutoff {
				delete(s.memory, key)
				continue
			}
			list = append(list, e)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].UpdatedAt > list[j].UpdatedAt })
		if len(list) > maxMemorySessions {
			for _, e := range list[maxMemorySessions:] {
				delete(s.memory, e.Key)
			}
			list = list[:maxMemorySessions]
		}
		b, err := json.Marshal(struct {
			Entries []*memoryEntry `json:"entries"`
		}{list})
		if err != nil {
			return err
		}
		return config.WritePrivate(memoryPath(), b)
	})
	if err == nil {
		s.dirtyMemory = nil
	}
}

var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true,
	"this": true, "from": true, "what": true, "when": true, "where": true,
	"which": true, "about": true, "there": true, "their": true, "then": true,
	"than": true, "into": true, "your": true, "you": true, "are": true,
	"was": true, "were": true, "have": true, "has": true, "had": true,
	"not": true, "but": true, "all": true, "any": true, "can": true,
	"could": true, "would": true, "should": true, "please": true,
	"earlier": true, "before": true, "again": true, "tell": true,
	"give": true, "show": true, "does": true, "did": true, "how": true,
	"why": true, "who": true, "its": true, "it": true, "is": true,
	"in": true, "on": true, "of": true, "to": true, "a": true, "an": true,
}

var wordRe = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9_./-]*`)

// keywordsOf extracts deterministic match terms: meaningful words and
// identifiers, lowercased, deduped. Rare/entity terms (containing a
// digit, underscore, dot, slash, or digit) are marked with a leading *
// so retrieval can weight them.
func keywordsOf(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range wordRe.FindAllString(text, -1) {
		lower := strings.ToLower(strings.Trim(w, "./-"))
		if len(lower) < 4 || stopwords[lower] {
			continue
		}
		entity := strings.ContainsAny(lower, "_./") ||
			strings.ContainsAny(lower, "0123456789")
		term := lower
		if entity {
			term = "*" + lower
		}
		if !seen[term] {
			seen[term] = true
			out = append(out, term)
		}
	}
	return out
}

// sanitizeForMemory strips tool protocol and credentials so
// neither is ever indexed or injected. Cookie/authorization lines
// are dropped whole; other credential-shaped values are redacted
// in place so the surrounding context survives (I1).
func sanitizeForMemory(text string) string {
	text = stripToolProtocol(text)
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if dropWholeLine(line) {
			continue
		}
		lines = append(lines, redact.Text(line))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// indexRotatedLocked stores rotated-out older turns as capped
// segments under the hashed session key. Caller holds s.mu.
func (s *Server) indexRotatedLocked(sessionStoreKey string, older []Turn) {
	if sessionStoreKey == "" || len(older) == 0 {
		return
	}
	s.loadMemoryLocked()
	key := hashOf(sessionStoreKey)
	entry := s.memory[key]
	if entry == nil {
		entry = &memoryEntry{Key: key}
		s.memory[key] = entry
	}
	now := time.Now().Unix()
	// Chunk turns into segments of bounded size.
	var chunk strings.Builder
	flush := func() {
		text := sanitizeForMemory(chunk.String())
		chunk.Reset()
		if text == "" {
			return
		}
		entry.Segments = append(entry.Segments, memorySegment{
			ID:        hashOf(key, text)[:16],
			Text:      truncateRunes(text, maxSegmentChars),
			Keywords:  keywordsOf(text),
			UpdatedAt: now,
		})
	}
	for _, t := range older {
		rendered := renderTurn(t)
		if chunk.Len() > 0 && chunk.Len()+len(rendered) > maxSegmentChars {
			flush()
		}
		chunk.WriteString(rendered)
	}
	flush()
	// Dedup by segment id (same content re-indexed on later rotations).
	seen := map[string]bool{}
	var deduped []memorySegment
	for _, seg := range entry.Segments {
		if !seen[seg.ID] {
			seen[seg.ID] = true
			deduped = append(deduped, seg)
		}
	}
	entry.Segments = deduped
	// Caps: newest segments win, total chars bounded.
	for len(entry.Segments) > maxSegmentsPerSess {
		entry.Segments = entry.Segments[1:]
	}
	total := 0
	for _, seg := range entry.Segments {
		total += runeLen(seg.Text)
	}
	for total > maxIndexCharsPerSes && len(entry.Segments) > 1 {
		total -= runeLen(entry.Segments[0].Text)
		entry.Segments = entry.Segments[1:]
	}
	entry.UpdatedAt = now
	s.markDirtyLocked(&s.dirtyMemory, key)
	s.saveMemoryLocked()
}

// retrieveLocked finds original excerpts relevant to the newest user
// turn in delta. Relevance threshold: at least two distinct keyword
// matches, or one entity match. Segments already injected for this
// session are skipped so retrieval does not repeat every turn.
// Returns the framed block and the segment ids used. Caller holds s.mu.
func (s *Server) retrieveLocked(sess *gwSession, delta []Turn) (string, []string) {
	if sess == nil {
		return "", nil
	}
	query := ""
	for i := len(delta) - 1; i >= 0; i-- {
		if delta[i].Role == "user" {
			query = delta[i].Text
			break
		}
	}
	if query == "" {
		return "", nil
	}
	qTerms := keywordsOf(query)
	if len(qTerms) == 0 {
		return "", nil
	}
	s.loadMemoryLocked()
	entry := s.memory[hashOf(sess.Key)]
	if entry == nil {
		return "", nil
	}
	already := map[string]bool{}
	for _, id := range sess.RetrievedIDs {
		already[id] = true
	}
	type scored struct {
		seg   memorySegment
		score int
	}
	var hits []scored
	for _, seg := range entry.Segments {
		if already[seg.ID] {
			continue
		}
		segTerms := map[string]bool{}
		for _, k := range seg.Keywords {
			segTerms[k] = true
		}
		matches, entityMatches := 0, 0
		for _, q := range qTerms {
			if segTerms[q] {
				matches++
				if strings.HasPrefix(q, "*") {
					entityMatches++
				}
			}
		}
		if matches >= 2 || entityMatches >= 1 {
			hits = append(hits, scored{seg, matches + entityMatches})
		}
	}
	if len(hits) == 0 {
		return "", nil
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	var b strings.Builder
	b.WriteString("[Retrieved earlier context: original excerpts from " +
		"earlier in this session that match the new message. Use them " +
		"as exact history.]\n")
	var ids []string
	used := 0
	for _, h := range hits {
		if len(ids) >= maxRetrievalSegs {
			break
		}
		text := sanitizeForMemory(h.seg.Text)
		if text == "" || used+runeLen(text) > maxRetrievalChars {
			continue
		}
		fmt.Fprintf(&b, "--- excerpt ---\n%s\n", text)
		used += runeLen(text)
		ids = append(ids, h.seg.ID)
	}
	if len(ids) == 0 {
		return "", nil
	}
	b.WriteString("[End retrieved earlier context.]\n\n")
	return b.String(), ids
}

// injectRetrieval places the retrieved block just before the final
// Assistant: cue, after the delta turns.
func injectRetrieval(prompt, block string) string {
	if block == "" {
		return prompt
	}
	if strings.HasSuffix(prompt, "Assistant:") {
		return strings.TrimSuffix(prompt, "Assistant:") + block + "Assistant:"
	}
	return prompt + "\n" + block
}
