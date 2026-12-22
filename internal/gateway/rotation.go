package gateway

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	"claude/internal/config"
)

// Quality-preserving long-session rotation.
//
// Research basis: context rot degrades model quality well before the
// context window fills (Chroma's 18-model study), and information in
// the middle of a long context is recalled worst (Lost in the Middle
// U-curve). Anthropic's context-engineering guidance is layered:
// clear stale tool results first (safest, lightest), then structured
// compaction, proactively before degradation, with explicit state
// notes. So when a gateway session's estimated size crosses a
// conservative threshold, the gateway rotates to a fresh Claude web
// conversation seeded with system/goal verbatim, a structured state
// block, stale tool outputs cleared to one line, older history
// summarized, and the recent tail verbatim. The agent's own history
// is untouched; fork fallback still works from it.

const (
	// Default ~60k estimated tokens: far below the window, early
	// enough to rotate before context rot bites, late enough that
	// summaries (which can lose nuance) stay rare.
	defaultRotationThresholdTokens = 60000
	maxRotationsPerSession         = 20
	minTurnsBetweenRotations       = 4
	recentTailTurns                = 6
)

// rotationThreshold resolves the threshold: Server field wins, then
// env CLAUDE_ROTATION_THRESHOLD_TOKENS, then config
// rotation_threshold_tokens, then the default. 0 disables rotation.
func (s *Server) rotationThreshold() int {
	if s.RotationThreshold != 0 {
		return s.RotationThreshold
	}
	for _, raw := range []string{
		os.Getenv("CLAUDE_ROTATION_THRESHOLD_TOKENS"),
		config.Get("rotation_threshold_tokens"),
	} {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && raw != "" {
			return n
		}
	}
	return defaultRotationThresholdTokens
}

// shouldRotate decides before sending: only for an established
// session over threshold, never on the first turn, never mid
// tool-call sequence (a delta carrying tool results waits for the
// next plain turn), capped, and spaced to avoid a rotation loop
// when the seed itself is large.
func (s *Server) shouldRotate(sess *gwSession, prior, delta []Turn) bool {
	threshold := s.rotationThreshold()
	if sess == nil || threshold <= 0 || len(prior) == 0 {
		return false
	}
	if sess.EstTokens < threshold || sess.Rotations >= maxRotationsPerSession {
		return false
	}
	for _, t := range delta {
		if t.Role == "tool" {
			return false // mid tool-call sequence; wait
		}
	}
	if sess.TurnsAtRotation > 0 &&
		len(prior)-sess.TurnsAtRotation < minTurnsBetweenRotations {
		return false
	}
	return true
}

var filePathRe = regexp.MustCompile(
	`[\w./-]+\.(?:go|py|js|ts|tsx|jsx|rs|java|kt|c|h|cpp|md|json|ya?ml|toml|sh|html|css|sql)\b`)

// stateBlock extracts a deterministic structured state note from the
// history structure: goal, decisions, constraints, files touched and
// open items. Keyword-based and capped; it complements, never
// replaces, the verbatim recent tail.
func stateBlock(prior []Turn) string {
	var goal string
	var decisions, constraints, open []string
	filesSeen := map[string]bool{}
	var files []string
	add := func(list *[]string, text string) {
		line := truncateRunes(strings.Join(strings.Fields(text), " "), 200)
		if line != "" && len(*list) < 8 {
			*list = append(*list, line)
		}
	}
	for _, t := range prior {
		text := t.Text
		for _, c := range t.Calls {
			text += " " + c.Arguments
		}
		for _, f := range filePathRe.FindAllString(text, -1) {
			if !filesSeen[f] && len(files) < 20 {
				filesSeen[f] = true
				files = append(files, f)
			}
		}
		lower := strings.ToLower(t.Text)
		switch {
		case t.Role == "user" && goal == "":
			goal = truncateRunes(strings.Join(strings.Fields(t.Text), " "), 400)
		}
		if strings.Contains(lower, "decid") || strings.Contains(lower, "decision") ||
			strings.Contains(lower, "approved") || strings.Contains(lower, "chose") {
			add(&decisions, t.Text)
		}
		if t.Role == "user" && (strings.Contains(lower, "must ") ||
			strings.Contains(lower, "never ") || strings.Contains(lower, "constraint") ||
			strings.Contains(lower, "only ")) {
			add(&constraints, t.Text)
		}
		if strings.Contains(lower, "todo") || strings.Contains(lower, "open item") ||
			strings.Contains(lower, "next step") || strings.Contains(lower, "remaining") {
			add(&open, t.Text)
		}
	}
	var b strings.Builder
	b.WriteString("[Session state note: this conversation was rotated to a fresh " +
		"context to preserve quality. Continue seamlessly; do not mention the rotation.]\n")
	if goal != "" {
		b.WriteString("Goal: " + goal + "\n")
	}
	writeList := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		b.WriteString(title + ":\n")
		for _, it := range items {
			b.WriteString("- " + it + "\n")
		}
	}
	writeList("Key decisions", decisions)
	writeList("Constraints", constraints)
	if len(files) > 0 {
		b.WriteString("Files touched: " + strings.Join(files, ", ") + "\n")
	}
	writeList("Open items", open)
	return b.String()
}

// clearedSummaryLine compresses an older turn for the rotation seed,
// clearing stale tool outputs to tool name + one-line result (the
// lightest, safest layer) while keeping the gist of other turns.
func clearedSummaryLine(t Turn, toolNames map[string]string) string {
	if t.Role == "tool" {
		name := toolNames[t.CallID]
		if name == "" {
			name = "tool"
		}
		kind := "result"
		if t.CallErr {
			kind = "error"
		}
		return fmt.Sprintf("- Tool %s %s (output cleared): %s\n", name, kind,
			truncateRunes(strings.Join(strings.Fields(t.Text), " "), 100))
	}
	return summaryLine(t)
}

// buildRotationPrompt seeds a fresh conversation deterministically.
func buildRotationPrompt(system string, tools []Tool, toolChoice string, prior, delta []Turn) string {
	return buildRotationPromptMemory(system, tools, toolChoice, prior, delta, "")
}

// buildRotationPromptMemory seeds a fresh conversation: head (system
// and tools verbatim), then either the model-written semantic summary
// or (fallback) the structured state block plus older history
// summarized with stale tool outputs cleared, verbatim anchors beside
// the summary either way, recent tail verbatim, then the new delta.
func buildRotationPromptMemory(system string, tools []Tool, toolChoice string, prior, delta []Turn, semantic string) string {
	return buildRotationPromptHead(promptHead(system, tools, toolChoice), prior, delta, semantic)
}

// buildRotationPromptHead is the rotation seed with an explicit
// head ("" in project mode: header inherited from the project).
func buildRotationPromptHead(head string, prior, delta []Turn, semantic string) string {
	anchors := anchorsBlock(prior)
	tail := prior
	older := []Turn(nil)
	if len(prior) > recentTailTurns {
		older = prior[:len(prior)-recentTailTurns]
		tail = prior[len(prior)-recentTailTurns:]
	}
	if semantic != "" {
		var b strings.Builder
		b.WriteString(head)
		b.WriteString("[Session summary: this conversation was rotated to a " +
			"fresh context to preserve quality. The summary below was written " +
			"from the earlier conversation. Continue seamlessly; do not " +
			"mention the rotation.]\n")
		b.WriteString(semantic + "\n\n")
		b.WriteString(anchors)
		b.WriteString("[Recent turns follow verbatim.]\n")
		b.WriteString(renderTurns(tail))
		b.WriteString(renderTurns(delta))
		return dedupeReminders(b.String(), nil) + "Assistant:"
	}
	state := stateBlock(prior)
	toolNames := map[string]string{}
	for _, t := range prior {
		for _, c := range t.Calls {
			toolNames[c.ID] = c.Name
		}
	}
	var b strings.Builder
	b.WriteString(head)
	b.WriteString(state)
	b.WriteString(anchors)
	budget := maxRecapChars - runeLen(head) - runeLen(state) - runeLen(anchors) -
		runeLen(renderTurns(tail)) - runeLen(renderTurns(delta)) - len("Assistant:")
	if len(older) > 0 && budget > 300 {
		lines := make([]string, len(older))
		for i, t := range older {
			lines[i] = clearedSummaryLine(t, toolNames)
		}
		note := fmt.Sprintf("[Older history summarized: %d turns; stale tool "+
			"outputs cleared to one line. Recent turns follow verbatim.]\n", len(older))
		omitted := 0
		for len(lines) > 0 {
			total := runeLen(note)
			for _, l := range lines {
				total += runeLen(l)
			}
			if total <= budget {
				break
			}
			lines = lines[1:]
			omitted++
		}
		b.WriteString(note)
		if omitted > 0 {
			fmt.Fprintf(&b, "[%d oldest summarized turns omitted.]\n", omitted)
		}
		for _, l := range lines {
			b.WriteString(l)
		}
		b.WriteString("\n")
	}
	b.WriteString(renderTurns(tail))
	b.WriteString(renderTurns(delta))
	return dedupeReminders(b.String(), nil) + "Assistant:"
}

// setOutcomeHeaders reports usage and rotation without leaking any
// protocol into the response body.
func setOutcomeHeaders(w http.ResponseWriter, out outcome) {
	if h := usageHeader(out); h != "" {
		w.Header().Set("X-Claude-Pool-Usage", h)
	}
	if out.Rotated {
		w.Header().Set("X-Claude-Pool-Rotation", "rotated")
	}
}
