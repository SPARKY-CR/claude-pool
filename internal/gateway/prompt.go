package gateway

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"claude/internal/transport"
)

// Tool is one function the agent offers the model.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// Turn is one history entry, normalized from either API shape.
type Turn struct {
	Role    string // system, user, assistant, tool
	Text    string
	Calls   []ToolCall // assistant tool calls
	CallID  string     // tool result: id it answers
	CallErr bool
}

type ToolCall struct {
	ID        string
	Name      string
	Arguments string // JSON object text
}

const maxPromptChars = 120000
const maxRecapChars = 40000

func runeLen(s string) int { return len([]rune(s)) }

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 3 {
		return string(r[:n])
	}
	return string(r[:n-3]) + "..."
}

// renderTurn renders one history turn verbatim.
func renderTurn(t Turn) string {
	var b strings.Builder
	switch t.Role {
	case "system":
		b.WriteString("System: " + t.Text + "\n\n")
	case "user":
		b.WriteString("User: " + t.Text + "\n\n")
	case "assistant":
		if t.Text != "" {
			b.WriteString("Assistant: " + t.Text + "\n")
		}
		for _, c := range t.Calls {
			fmt.Fprintf(&b, "Assistant called tool %s (id %s) with arguments: %s\n", c.Name, c.ID, c.Arguments)
		}
		b.WriteString("\n")
	case "tool":
		kind := "Tool result"
		if t.CallErr {
			kind = "Tool error"
		}
		fmt.Fprintf(&b, "%s (id %s): %s\n\n", kind, t.CallID, t.Text)
	}
	return b.String()
}

func renderTurns(turns []Turn) string {
	var b strings.Builder
	for _, t := range turns {
		b.WriteString(renderTurn(t))
	}
	return b.String()
}

// summaryLine is the deterministic one-line compression of an old turn:
// role plus a truncated body; tool results are summarized shortest.
func summaryLine(t Turn) string {
	switch t.Role {
	case "tool":
		kind := "Tool result"
		if t.CallErr {
			kind = "Tool error"
		}
		return fmt.Sprintf("- %s (id %s): %s\n", kind, t.CallID,
			truncateRunes(strings.Join(strings.Fields(t.Text), " "), 120))
	case "assistant":
		var parts []string
		if t.Text != "" {
			parts = append(parts, truncateRunes(strings.Join(strings.Fields(t.Text), " "), 200))
		}
		for _, c := range t.Calls {
			parts = append(parts, fmt.Sprintf("called %s(%s)", c.Name,
				truncateRunes(c.Arguments, 120)))
		}
		return "- Assistant: " + strings.Join(parts, "; ") + "\n"
	case "system":
		return "- System: " + truncateRunes(strings.Join(strings.Fields(t.Text), " "), 200) + "\n"
	default:
		return "- User: " + truncateRunes(strings.Join(strings.Fields(t.Text), " "), 200) + "\n"
	}
}

// compressTurns renders turns within budget runes. Recent turns stay
// verbatim; older turns become one-line summaries under a clear note.
// The last turn is always kept verbatim.
func compressTurns(turns []Turn, budget int) string {
	if budget < 500 {
		budget = 500
	}
	full := renderTurns(turns)
	if runeLen(full) <= budget {
		return full
	}
	recentBudget := budget * 3 / 5
	split := len(turns)
	used := 0
	for split > 0 {
		n := runeLen(renderTurn(turns[split-1]))
		if used+n > recentBudget && split < len(turns) {
			break
		}
		used += n
		split--
		if used >= recentBudget {
			break
		}
	}
	if split == len(turns) {
		split = len(turns) - 1
	}
	older, recent := turns[:split], turns[split:]
	recentText := renderTurns(recent)
	if runeLen(recentText) > budget {
		r := []rune(recentText)
		recentText = "[...earlier part omitted...]\n" + string(r[len(r)-budget+30:])
	}
	summaryBudget := budget - runeLen(recentText)
	if summaryBudget <= 0 || len(older) == 0 {
		return recentText
	}
	lines := make([]string, len(older))
	for i, t := range older {
		lines[i] = summaryLine(t)
	}
	note := fmt.Sprintf("[Earlier history compressed: %d older turns summarized below; "+
		"recent turns follow verbatim.]\n", len(older))
	omitted := 0
	for len(lines) > 0 {
		total := runeLen(note)
		for _, l := range lines {
			total += runeLen(l)
		}
		if omitted > 0 {
			total += runeLen(fmt.Sprintf("[%d oldest summarized turns omitted.]\n", omitted))
		}
		if total <= summaryBudget {
			break
		}
		lines = lines[1:]
		omitted++
	}
	var b strings.Builder
	b.WriteString(note)
	if omitted > 0 {
		fmt.Fprintf(&b, "[%d oldest summarized turns omitted.]\n", omitted)
	}
	for _, l := range lines {
		b.WriteString(l)
	}
	b.WriteString("\n")
	b.WriteString(recentText)
	return b.String()
}

// dedupeReminders drops exact-duplicate <system-reminder>
// blocks after their first occurrence. Agents re-inject the
// same reminder into system text and later turns; the model
// only needs it once per prompt (or once per conversation,
// when knownHashes from earlier turns are supplied). Hashes
// only: reminder content is never stored.
func dedupeReminders(text string, knownHashes map[string]bool) string {
	seen := map[string]bool{}
	for h := range knownHashes {
		seen[h] = true
	}
	return reminderRe.ReplaceAllStringFunc(text, func(block string) string {
		h := hashOf(strings.Join(strings.Fields(block), " "))
		if seen[h] {
			return ""
		}
		seen[h] = true
		return block
	})
}

// reminderHashes collects hashes of reminder blocks in texts,
// for delta dedupe against what the web conversation already
// holds.
func reminderHashes(texts ...string) map[string]bool {
	out := map[string]bool{}
	for _, t := range texts {
		for _, block := range reminderRe.FindAllString(t, -1) {
			out[hashOf(strings.Join(strings.Fields(block), " "))] = true
		}
	}
	return out
}

var blankLinesRe = regexp.MustCompile(`\n{3,}`)

// slimSystem dedupes reminder blocks and collapses blank-line
// runs in system text. Wording is otherwise verbatim: system
// instructions are the agent's contract, not ours to rewrite.
func slimSystem(system string) string {
	return blankLinesRe.ReplaceAllString(
		strings.TrimSpace(dedupeReminders(system, nil)), "\n\n")
}

func promptHead(system string, tools []Tool, toolChoice string) string {
	var head strings.Builder
	if strings.TrimSpace(system) != "" {
		head.WriteString("System instructions:\n" + slimSystem(system) + "\n\n")
	}
	if len(tools) > 0 {
		head.WriteString(toolProtocol(slimTools(tools), toolChoice))
	}
	return head.String()
}

// buildPrompt renders system + tools + full history as one compact
// prompt for a fresh Claude web conversation, compressing older turns
// when over the cap. System and the last turn always stay.
func buildPrompt(system string, tools []Tool, toolChoice string, turns []Turn) string {
	return buildPromptCap(system, tools, toolChoice, turns, maxPromptChars)
}

func buildPromptCap(system string, tools []Tool, toolChoice string, turns []Turn, capChars int) string {
	return buildPromptWithHead(promptHead(system, tools, toolChoice), turns, capChars)
}

// buildPromptWithHead is buildPromptCap with an explicit head
// ("" in project mode: the header lives in project knowledge).
func buildPromptWithHead(head string, turns []Turn, capChars int) string {
	budget := capChars - runeLen(head) - len("Assistant:")
	return dedupeReminders(head+compressTurns(turns, budget), nil) + "Assistant:"
}

// buildRecapPrompt is sent once to a new account after a switch: head
// plus a compressed recap of prior turns, then the new delta verbatim.
func buildRecapPrompt(system string, tools []Tool, toolChoice string, prior, delta []Turn) string {
	return buildRecapPromptHead(promptHead(system, tools, toolChoice), prior, delta)
}

func buildRecapPromptHead(head string, prior, delta []Turn) string {
	var b strings.Builder
	b.WriteString(head)
	b.WriteString("[Context recap: the account changed, so earlier conversation " +
		"is summarized here. Continue the task seamlessly.]\n")
	budget := maxRecapChars - runeLen(head) - runeLen(renderTurns(delta)) - len("Assistant:")
	b.WriteString(compressTurns(prior, budget))
	b.WriteString(renderTurns(delta))
	return dedupeReminders(b.String(), nil) + "Assistant:"
}

// buildDeltaPrompt sends only the new turns into an existing web
// conversation that already holds system, tools and earlier history.
func buildDeltaPrompt(tools []Tool, toolChoice string, toolsChanged bool, delta []Turn) string {
	var b strings.Builder
	if toolsChanged && len(tools) == 0 {
		b.WriteString("[Tools updated: no tools are available now. Do not call any tool.]\n")
	} else if toolsChanged && len(tools) > 0 {
		b.WriteString("[Tools updated. Use this tool list from now on.]\n")
		b.WriteString(toolProtocol(slimTools(tools), toolChoice))
	} else if toolChoice != "" && toolChoice != "auto" && len(tools) > 0 {
		b.WriteString(choiceLine(toolChoice))
	}
	b.WriteString(renderTurns(delta))
	return dedupeReminders(b.String(), nil) + "Assistant:"
}

func choiceLine(choice string) string {
	switch {
	case choice == "none":
		return "Do not call any tool in this reply.\n\n"
	case choice == "required":
		return "You must call at least one tool in this reply.\n\n"
	case strings.HasPrefix(choice, "name:"):
		return fmt.Sprintf("You must call the tool %s in this reply.\n\n",
			strings.TrimPrefix(choice, "name:"))
	}
	return ""
}

// Strict delimited tool-call format. Legacy fenced/<tool_call> blocks
// are still parsed defensively, but the model is only taught this one.
const (
	toolCallOpen  = "<<<TOOL_CALL>>>"
	toolCallClose = "<<<END_TOOL_CALL>>>"
)

func toolProtocol(tools []Tool, choice string) string {
	var b strings.Builder
	b.WriteString("You can call tools. Available tools:\n")
	for _, t := range tools {
		schema := string(t.Schema)
		if schema == "" {
			schema = "{}"
		}
		fmt.Fprintf(&b, "- %s: %s\n  Arguments JSON schema: %s\n", t.Name, t.Description, schema)
	}
	b.WriteString("\nTo call a tool, output exactly this delimited block, " +
		"with one JSON object between the markers and nothing else inside:\n" +
		toolCallOpen + "\n" +
		`{"name": "tool_name", "arguments": {"key": "value"}}` + "\n" +
		toolCallClose + "\n" +
		"Rules: the name must be one of the tools above; arguments must be a " +
		"JSON object matching the schema, including every required field; " +
		"output one block per call, several blocks in a row for parallel " +
		"calls; do not wrap blocks in code fences; do not explain a tool " +
		"call instead of emitting it. After tool results arrive, continue " +
		"the task. When no tool is needed, answer normally in plain text " +
		"without any tool-call block.\n")
	b.WriteString(choiceLine(choice))
	b.WriteString("\n")
	return b.String()
}

var toolCallRe = regexp.MustCompile("(?s)" +
	regexp.QuoteMeta(toolCallOpen) + `\s*(\{.*?\})\s*` + regexp.QuoteMeta(toolCallClose) +
	"|```tool_call\\s*(\\{.*?\\})\\s*```|<tool_call>\\s*(\\{.*?\\})\\s*</tool_call>")

// parseToolCalls extracts tool calls from model output and returns the
// remaining plain text. Malformed blocks stay in the text; callers that
// validate use validateToolOutput to detect and repair them.
func parseToolCalls(text string) (string, []ToolCall) {
	var calls []ToolCall
	rest := toolCallRe.ReplaceAllStringFunc(text, func(block string) string {
		m := toolCallRe.FindStringSubmatch(block)
		raw := ""
		for _, g := range m[1:] {
			if g != "" {
				raw = g
				break
			}
		}
		call, ok := parseOneCall(raw)
		if !ok {
			return block
		}
		calls = append(calls, call)
		return ""
	})
	return strings.TrimSpace(rest), calls
}

func parseOneCall(raw string) (ToolCall, bool) {
	var obj struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Input     json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj.Name == "" {
		return ToolCall{}, false
	}
	args := obj.Arguments
	if len(args) == 0 {
		args = obj.Input
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	var asString string
	if err := json.Unmarshal(args, &asString); err == nil && asString != "" {
		if json.Valid([]byte(asString)) {
			args = json.RawMessage(asString)
		}
	}
	return ToolCall{
		ID:        "call_" + transportlessID(),
		Name:      obj.Name,
		Arguments: string(args),
	}, true
}

// looksLikeToolAttempt reports output that tried to call a tool but did
// not parse cleanly (dangling markers or malformed JSON blocks).
func looksLikeToolAttempt(text string) bool {
	return strings.Contains(text, toolCallOpen) ||
		strings.Contains(text, toolCallClose) ||
		strings.Contains(text, "```tool_call") ||
		strings.Contains(text, "<tool_call>")
}

// stripToolProtocol removes any tool-call markers/blocks so the client
// never sees the protocol, even after a failed repair.
func stripToolProtocol(text string) string {
	rest, _ := parseToolCalls(text)
	rest = strings.ReplaceAll(rest, toolCallOpen, "")
	rest = strings.ReplaceAll(rest, toolCallClose, "")
	rest = regexp.MustCompile("(?s)```tool_call.*?```").ReplaceAllString(rest, "")
	rest = regexp.MustCompile("(?s)<tool_call>.*?</tool_call>").ReplaceAllString(rest, "")
	return strings.TrimSpace(rest)
}

// validateCalls checks calls against the offered tools: known name,
// arguments a JSON object, required fields present, declared property
// types respected, no unknown fields when the schema forbids them.
// Returns "" when valid, else a short problem description for repair.
func validateCalls(calls []ToolCall, tools []Tool) string {
	byName := map[string]Tool{}
	for _, t := range tools {
		byName[t.Name] = t
	}
	for _, c := range calls {
		tool, ok := byName[c.Name]
		if !ok {
			return fmt.Sprintf("tool %q is not in the available tool list", c.Name)
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(c.Arguments), &args); err != nil || args == nil {
			return fmt.Sprintf("arguments for %q are not a JSON object", c.Name)
		}
		var schema struct {
			Required   []string `json:"required"`
			Properties map[string]struct {
				Type string `json:"type"`
				Enum []any  `json:"enum"`
			} `json:"properties"`
			AdditionalProperties *bool `json:"additionalProperties"`
		}
		if len(tool.Schema) > 0 {
			json.Unmarshal(tool.Schema, &schema)
		}
		for _, req := range schema.Required {
			if _, ok := args[req]; !ok {
				return fmt.Sprintf("arguments for %q miss required field %q", c.Name, req)
			}
		}
		for key, val := range args {
			prop, known := schema.Properties[key]
			if !known {
				if schema.AdditionalProperties != nil && !*schema.AdditionalProperties {
					return fmt.Sprintf("arguments for %q contain unknown field %q", c.Name, key)
				}
				continue
			}
			if len(prop.Enum) > 0 {
				okEnum := false
				for _, e := range prop.Enum {
					eb, _ := json.Marshal(e)
					vb, _ := json.Marshal(val)
					if string(eb) == string(vb) {
						okEnum = true
					}
				}
				if !okEnum {
					return fmt.Sprintf("field %q of %q must be one of the allowed values", key, c.Name)
				}
			}
			if prop.Type != "" && !jsonTypeMatches(val, prop.Type) {
				return fmt.Sprintf("field %q of %q must be %s", key, c.Name, prop.Type)
			}
		}
	}
	return ""
}

func jsonTypeMatches(val any, typ string) bool {
	switch typ {
	case "string":
		_, ok := val.(string)
		return ok
	case "number":
		_, ok := val.(float64)
		return ok
	case "integer":
		f, ok := val.(float64)
		return ok && f == float64(int64(f))
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "null":
		return val == nil
	}
	return true
}

// validateToolOutput parses and validates model output. problem is ""
// when the output is clean (plain text or valid calls only).
func validateToolOutput(text string, tools []Tool) (string, []ToolCall, string) {
	return validateToolOutputChoice(text, tools, "")
}
func validateToolOutputChoice(text string, tools []Tool, choice string) (clean string, calls []ToolCall, problem string) {
	clean, calls = parseToolCalls(text)
	if len(tools) == 0 || choice == "none" {
		if len(calls) > 0 || looksLikeToolAttempt(clean) {
			return stripToolProtocol(text), nil, "tool call not allowed in this reply"
		}
		return clean, nil, ""
	}
	if choice == "required" && len(calls) == 0 {
		return clean, calls, "a tool call is required in this reply"
	}
	if strings.HasPrefix(choice, "name:") {
		want := strings.TrimPrefix(choice, "name:")
		if len(calls) == 0 || calls[0].Name != want {
			return clean, calls, "tool " + want + " must be called in this reply"
		}
	}
	if looksLikeToolAttempt(clean) {
		return clean, calls, "a tool-call block was malformed or incomplete"
	}
	if p := validateCalls(calls, tools); p != "" {
		return clean, calls, p
	}
	return clean, calls, ""
}

// repairPrompt asks the model, inside the same conversation, to re-emit
// its reply in the strict format. The client never sees this exchange.
func repairPrompt(problem, previous string, tools []Tool) string {
	var names []string
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return fmt.Sprintf("[Format repair: your previous reply could not be used "+
		"because %s. Available tools: %s. Reply again with either a plain-text "+
		"answer, or one %s ... %s block per tool call containing exactly one "+
		"JSON object {\"name\": ..., \"arguments\": {...}} matching the schema. "+
		"Do not mention this repair.]\nYour previous reply was:\n%s\nAssistant:",
		problem, strings.Join(names, ", "), toolCallOpen, toolCallClose,
		truncateRunes(previous, 4000))
}

func transportlessID() string {
	return strings.ReplaceAll(transport.UUID(), "-", "")[:16]
}
