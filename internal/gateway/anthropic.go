package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

type anBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Thinking  string          `json:"thinking"`
}

type anMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anRequest struct {
	Model     string          `json:"model"`
	System    json.RawMessage `json:"system"`
	Messages  []anMessage     `json:"messages"`
	MaxTokens int             `json:"max_tokens"`
	Stream    bool            `json:"stream"`
	Tools     []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
	} `json:"tools"`
	ToolChoice *struct {
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"tool_choice"`
	Thinking *struct {
		Type         string `json:"type"`
		BudgetTokens int    `json:"budget_tokens"`
	} `json:"thinking"`
}

func anBlocks(raw json.RawMessage) []anBlock {
	if len(raw) == 0 {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return []anBlock{{Type: "text", Text: s}}
	}
	var blocks []anBlock
	json.Unmarshal(raw, &blocks)
	return blocks
}

func anSystemText(raw json.RawMessage) string {
	var parts []string
	for _, b := range anBlocks(raw) {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// thinkingEffort maps an Anthropic thinking budget to a web effort
// level. A missing or non-positive budget (adaptive thinking without
// a budget) means "let the model decide", so it maps to the medium
// default rather than low; only an explicit small budget is low.
func thinkingEffort(budgetTokens int) string {
	switch {
	case budgetTokens >= 16000:
		return "high"
	case budgetTokens >= 4000, budgetTokens <= 0:
		return "medium"
	default:
		return "low"
	}
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, r, 405, "invalid_request_error", "Method not allowed.")
		return
	}
	var req anRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeAPIError(w, r, 400, "invalid_request_error", "Bad JSON body.")
		return
	}
	var turns []Turn
	for _, m := range req.Messages {
		var text []string
		var calls []ToolCall
		for _, b := range anBlocks(m.Content) {
			switch b.Type {
			case "text":
				text = append(text, b.Text)
			case "tool_use":
				args := string(b.Input)
				if args == "" {
					args = "{}"
				}
				calls = append(calls, ToolCall{ID: b.ID, Name: b.Name, Arguments: args})
			case "tool_result":
				turns = append(turns, Turn{
					Role: "tool", CallID: b.ToolUseID, CallErr: b.IsError,
					Text: anSystemText(b.Content),
				})
			}
		}
		if len(text) > 0 || len(calls) > 0 {
			role := "user"
			if m.Role == "assistant" {
				role = "assistant"
			}
			turns = append(turns, Turn{Role: role, Text: strings.Join(text, "\n"), Calls: calls})
		}
	}
	var tools []Tool
	for _, t := range req.Tools {
		if t.Name != "" {
			tools = append(tools, Tool{Name: t.Name, Description: t.Description, Schema: t.InputSchema})
		}
	}
	choice := ""
	if req.ToolChoice != nil {
		switch req.ToolChoice.Type {
		case "any":
			choice = "required"
		case "tool":
			choice = "name:" + req.ToolChoice.Name
		case "none":
			choice = "none"
		}
	}
	effort := ""
	think := false
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		effort = "off"
	}
	if req.Thinking != nil && (req.Thinking.Type == "enabled" || req.Thinking.Type == "adaptive") {
		think = true
		effort = thinkingEffort(req.Thinking.BudgetTokens)
	}
	model := req.Model
	if model == "" {
		model = s.defaultModel(r.Context())
	}
	id := "msg_" + transportlessID()
	gw := gwRequest{System: anSystemText(req.System), Tools: tools, ToolChoice: choice,
		Turns: turns, Model: model, RequestedModel: requestedOrDash(req.Model), Effort: effort, MaxTokens: req.MaxTokens, SessionID: sessionHeader(r)}
	usage := func(out outcome) map[string]any {
		return map[string]any{
			"input_tokens":                estimateTokens(out.PromptSent),
			"cache_creation_input_tokens": 0,
			"cache_read_input_tokens":     cacheReadTokens(out),
			"output_tokens":               estimateTokens(out.Result.Text),
		}
	}
	blocks := func(res Result) ([]any, string) {
		text, calls := res.Text, res.Calls
		var out []any
		if think && res.Thinking != "" {
			out = append(out, map[string]any{"type": "thinking", "thinking": res.Thinking, "signature": ""})
		}
		if text != "" {
			out = append(out, map[string]any{"type": "text", "text": text})
		}
		for _, c := range calls {
			var input any
			json.Unmarshal([]byte(c.Arguments), &input)
			if input == nil {
				input = map[string]any{}
			}
			out = append(out, map[string]any{
				"type": "tool_use", "id": c.ID,
				"name": c.Name, "input": input,
			})
		}
		if len(out) == 0 {
			out = append(out, map[string]any{"type": "text", "text": ""})
		}
		stop := "end_turn"
		if len(calls) > 0 {
			stop = "tool_use"
		}
		return out, stop
	}

	if !req.Stream {
		out, err := s.complete(r.Context(), gw, nil)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		res := out.Result
		setOutcomeHeaders(w, out)
		content, stop := blocks(res)
		writeJSON(w, 200, map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": model,
			"content": content, "stop_reason": stop, "stop_sequence": nil,
			"usage": usage(out),
		})
		return
	}

	flusher, _ := w.(http.Flusher)
	started := false
	event := func(name string, v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	begin := func() {
		if started {
			return
		}
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(200)
		event("message_start", map[string]any{"type": "message_start", "message": map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		}})
	}
	// Stream text live only when no tools and no thinking was
	// requested: tool protocol must not leak, and a thinking
	// block (known only once the reply completes) must precede
	// the text block, which live text at index 0 would preclude
	// -- it was silently dropped from the stream.
	textIndex := -1
	var onText func(string)
	if len(tools) == 0 && !think {
		onText = func(t string) {
			begin()
			if textIndex < 0 {
				textIndex = 0
				event("content_block_start", map[string]any{
					"type": "content_block_start", "index": 0,
					"content_block": map[string]any{"type": "text", "text": ""},
				})
			}
			event("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": 0,
				"delta": map[string]any{"type": "text_delta", "text": t},
			})
		}
	}
	out, err := s.complete(r.Context(), gw, onText)
	res := out.Result
	if err != nil {
		if !started {
			s.fail(w, r, err)
			return
		}
		event("error", map[string]any{"type": "error",
			"error": map[string]any{"type": "api_error", "message": friendlyErr(err)}})
		return
	}
	if !started {
		setOutcomeHeaders(w, out)
	}
	begin()
	content, stop := blocks(res)
	if textIndex >= 0 {
		event("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	} else {
		// Emit the Anthropic streaming shape: an empty start
		// block, then deltas carrying the content, then stop.
		// Sending the full block in content_block_start alone
		// leaves SDK accumulators that build text/input only
		// from deltas with empty content.
		for i, b := range content {
			block, _ := b.(map[string]any)
			start := map[string]any{"type": block["type"]}
			var delta map[string]any
			switch block["type"] {
			case "thinking":
				start["thinking"] = ""
				start["signature"] = ""
				delta = map[string]any{"type": "thinking_delta", "thinking": block["thinking"]}
			case "tool_use":
				start["id"] = block["id"]
				start["name"] = block["name"]
				start["input"] = map[string]any{}
				raw, _ := json.Marshal(block["input"])
				delta = map[string]any{"type": "input_json_delta", "partial_json": string(raw)}
			default: // text
				start["text"] = ""
				delta = map[string]any{"type": "text_delta", "text": block["text"]}
			}
			event("content_block_start", map[string]any{
				"type": "content_block_start", "index": i, "content_block": start,
			})
			event("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": i, "delta": delta,
			})
			event("content_block_stop", map[string]any{"type": "content_block_stop", "index": i})
		}
	}
	event("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": estimateTokens(res.Text)},
	})
	event("message_stop", map[string]any{"type": "message_stop"})
}

func cacheReadTokens(out outcome) int {
	if d := out.ContextTokens - estimateTokens(out.PromptSent); d > 0 {
		return d
	}
	return 0
}

// handleCountTokens estimates input tokens locally; no upstream call,
// no quota. Shape matches Anthropic count_tokens.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, r, 405, "invalid_request_error", "Method not allowed.")
		return
	}
	var req anRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeAPIError(w, r, 400, "invalid_request_error", "Bad JSON body.")
		return
	}
	var b strings.Builder
	b.WriteString(anSystemText(req.System))
	for _, m := range req.Messages {
		for _, blk := range anBlocks(m.Content) {
			b.WriteString(blk.Text)
			b.WriteString(string(blk.Input))
			b.WriteString(anSystemText(blk.Content))
		}
	}
	for _, t := range req.Tools {
		b.WriteString(t.Name + t.Description + string(t.InputSchema))
	}
	writeJSON(w, 200, map[string]any{"input_tokens": estimateTokens(b.String())})
}
