package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type oaMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []oaToolCall    `json:"tool_calls"`
	// Legacy function calling: assistant carries function_call,
	// the result message carries name (no tool_call_id).
	FunctionCall *struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function_call"`
	ToolCallID string `json:"tool_call_id"`
	Name       string `json:"name"`
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaRequest struct {
	Model           string          `json:"model"`
	Messages        []oaMessage     `json:"messages"`
	Stream          bool            `json:"stream"`
	Tools           []oaTool        `json:"tools"`
	ToolChoice      json.RawMessage `json:"tool_choice"`
	MaxTokens       int             `json:"max_tokens"`
	MaxCompletion   int             `json:"max_completion_tokens"`
	ReasoningEffort string          `json:"reasoning_effort"`
	Reasoning       *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// contentText flattens OpenAI content (string or part list) to text.
// Non-text parts (images) are noted, not sent; the web endpoint here
// has no image upload.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return ""
	}
	var out []string
	for _, p := range parts {
		if p.Text != "" {
			out = append(out, p.Text)
		} else if p.Type != "" && p.Type != "text" {
			out = append(out, "["+p.Type+" attachment omitted]")
		}
	}
	return strings.Join(out, "\n")
}

func oaToolChoice(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s // auto, none, required
	}
	var obj struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		name := obj.Function.Name
		if name == "" {
			name = obj.Name
		}
		if name != "" {
			return "name:" + name
		}
	}
	return ""
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, r, 405, "invalid_request_error", "Method not allowed.")
		return
	}
	var req oaRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
		writeAPIError(w, r, 400, "invalid_request_error", "Bad JSON body.")
		return
	}
	var system string
	var turns []Turn
	for _, m := range req.Messages {
		switch m.Role {
		case "system", "developer":
			if system != "" {
				system += "\n"
			}
			system += contentText(m.Content)
		case "tool", "function":
			callID := m.ToolCallID
			if callID == "" {
				// Legacy role:"function" results name the
				// function instead of carrying a call id; use
				// the name so the result stays linked to the
				// call instead of rendering "(id )".
				callID = m.Name
			}
			turns = append(turns, Turn{Role: "tool", Text: contentText(m.Content), CallID: callID})
		case "assistant":
			t := Turn{Role: "assistant", Text: contentText(m.Content)}
			for _, c := range m.ToolCalls {
				t.Calls = append(t.Calls, ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: c.Function.Arguments})
			}
			if m.FunctionCall != nil && m.FunctionCall.Name != "" {
				// Synthetic id = function name, matching the
				// legacy result message's name above.
				t.Calls = append(t.Calls, ToolCall{ID: m.FunctionCall.Name, Name: m.FunctionCall.Name, Arguments: m.FunctionCall.Arguments})
			}
			turns = append(turns, t)
		default:
			turns = append(turns, Turn{Role: "user", Text: contentText(m.Content)})
		}
	}
	var tools []Tool
	for _, t := range req.Tools {
		if t.Function.Name != "" {
			tools = append(tools, Tool{Name: t.Function.Name, Description: t.Function.Description, Schema: t.Function.Parameters})
		}
	}
	effort := effortFrom(req.ReasoningEffort)
	if effort == "" && req.Reasoning != nil {
		effort = effortFrom(req.Reasoning.Effort)
	}
	model := req.Model
	if model == "" {
		model = s.defaultModel(r.Context())
	}
	id := "chatcmpl-" + transportlessID()
	created := time.Now().Unix()

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = req.MaxCompletion
	}
	gw := gwRequest{System: system, Tools: tools, ToolChoice: oaToolChoice(req.ToolChoice),
		Turns: turns, Model: model, RequestedModel: requestedOrDash(req.Model), Effort: effort, MaxTokens: maxTokens, SessionID: sessionHeader(r)}
	if !req.Stream {
		out, err := s.complete(r.Context(), gw, nil)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		res := out.Result
		setOutcomeHeaders(w, out)
		text, calls := res.Text, res.Calls
		msg := map[string]any{"role": "assistant", "content": text}
		finish := "stop"
		if len(calls) > 0 {
			finish = "tool_calls"
			var tcs []any
			for _, c := range calls {
				tcs = append(tcs, oaCallJSON(c))
			}
			msg["tool_calls"] = tcs
			if text == "" {
				msg["content"] = nil
			}
		}
		writeJSON(w, 200, map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
			"usage": map[string]any{
				"prompt_tokens":         estimateTokens(out.PromptSent),
				"completion_tokens":     estimateTokens(res.Text),
				"total_tokens":          estimateTokens(out.PromptSent) + estimateTokens(res.Text),
				"prompt_tokens_details": map[string]any{"cached_tokens": cacheReadTokens(out)},
			},
		})
		return
	}

	// Streaming. With tools, buffer first so the tool-call protocol
	// never leaks into the text stream; then emit parsed calls.
	flusher, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		}
	}
	started := false
	begin := func() {
		if started {
			return
		}
		started = true
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(200)
		send(chunk(map[string]any{"role": "assistant", "content": ""}, nil))
	}
	var onText func(string)
	if len(tools) == 0 {
		onText = func(t string) {
			begin()
			send(chunk(map[string]any{"content": t}, nil))
		}
	}
	out, err := s.complete(r.Context(), gw, onText)
	res := out.Result
	if err != nil {
		if !started {
			s.fail(w, r, err)
			return
		}
		send(map[string]any{"error": map[string]any{"message": friendlyErr(err), "type": "api_error"}})
		fmt.Fprint(w, "data: [DONE]\n\n")
		return
	}
	if !started {
		setOutcomeHeaders(w, out)
	}
	begin()
	text, calls := res.Text, res.Calls
	if len(tools) > 0 && text != "" {
		send(chunk(map[string]any{"content": text}, nil))
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
		var tcs []any
		for i, c := range calls {
			m := oaCallJSON(c)
			m["index"] = i
			tcs = append(tcs, m)
		}
		send(chunk(map[string]any{"tool_calls": tcs}, nil))
	}
	send(chunk(map[string]any{}, finish))
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

func oaCallJSON(c ToolCall) map[string]any {
	return map[string]any{
		"id": c.ID, "type": "function",
		"function": map[string]any{"name": c.Name, "arguments": c.Arguments},
	}
}
