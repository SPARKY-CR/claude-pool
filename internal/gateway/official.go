package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"claude/internal/config"
	"claude/internal/netutil"
	"claude/internal/transport"
)

// Official Anthropic API fallback. Off by default. It is used only when
// explicitly enabled (config official_fallback=on or env
// CLAUDE_OFFICIAL_FALLBACK=1), an ANTHROPIC_API_KEY is configured, and
// the web route fails with proven auth-invalid (401, or 403 with
// explicit session-dead evidence) on every account -- a bare 403
// WAF/network block never bills the official API --
// never for rate limits, which the pool already handles. The cookie is
// never sent anywhere; this path uses only the official API key and is
// billed separately by Anthropic.

func officialFallbackEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_OFFICIAL_FALLBACK"))) {
	case "1", "on", "true", "yes":
		return true
	case "0", "off", "false", "no":
		return false
	}
	return config.Get("official_fallback") == "on"
}

func (s *Server) officialReady() bool {
	enabled := s.OfficialEnabled
	if !s.officialSet {
		enabled = officialFallbackEnabled()
	}
	key := s.OfficialKey
	if key == "" {
		key = os.Getenv("ANTHROPIC_API_KEY")
	}
	return enabled && key != ""
}

func (s *Server) officialBase() string {
	if s.OfficialBase != "" {
		return strings.TrimSuffix(s.OfficialBase, "/")
	}
	if v := os.Getenv("ANTHROPIC_BASE_URL"); v != "" {
		return strings.TrimSuffix(strings.TrimSpace(v), "/")
	}
	return "https://api.anthropic.com"
}

// validateOfficialBase is the ANTHROPIC_BASE_URL allowlist: https
// to any host (official API or a user-chosen gateway), http only
// to loopback (local proxy/tests), never userinfo/query/fragment.
// The API key must never travel in plaintext or to a URL tricked
// up with embedded credentials.
func validateOfficialBase(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("official fallback: bad ANTHROPIC_BASE_URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("official fallback: ANTHROPIC_BASE_URL must not carry credentials, query or fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if IsLoopbackHost(u.Hostname()) {
			return nil
		}
	}
	return fmt.Errorf("official fallback: ANTHROPIC_BASE_URL must be https (http only to loopback)")
}

// officialCall sends the request to the official Anthropic Messages API
// with native tools, returning the same Result shape as the web route.
func (s *Server) officialCall(ctx context.Context, req gwRequest) (Result, error) {
	key := s.OfficialKey
	if key == "" {
		key = os.Getenv("ANTHROPIC_API_KEY")
	}
	if key == "" {
		return Result{}, fmt.Errorf("official fallback: no ANTHROPIC_API_KEY configured")
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	payload := map[string]any{
		"model":      officialModel(req),
		"max_tokens": maxTokens,
		"messages":   officialMessages(req.Turns),
	}
	if strings.TrimSpace(req.System) != "" {
		payload["system"] = req.System
	}
	if len(req.Tools) > 0 {
		var tools []any
		for _, t := range req.Tools {
			schema := json.RawMessage(`{"type":"object"}`)
			if len(t.Schema) > 0 {
				schema = t.Schema
			}
			tools = append(tools, map[string]any{
				"name": t.Name, "description": t.Description, "input_schema": schema,
			})
		}
		payload["tools"] = tools
	}
	if err := validateOfficialBase(s.officialBase()); err != nil {
		return Result{}, err
	}
	body, _ := json.Marshal(payload)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.officialBase()+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", key)
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	client := s.OfficialHTTP
	if client != nil && client.CheckRedirect == nil {
		// Copy: never mutate the caller's client. Redirects must
		// stay on the same https host so x-api-key cannot be
		// bounced to a third party.
		copied := *client
		base := s.officialBase()
		copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("official fallback: too many redirects")
			}
			if err := validateOfficialBase(req.URL.Scheme + "://" + req.URL.Host); err != nil {
				return err
			}
			if bu, err := url.Parse(base); err == nil &&
				!strings.EqualFold(req.URL.Host, bu.Host) {
				return fmt.Errorf("official fallback: cross-host redirect refused")
			}
			return nil
		}
		client = &copied
	}
	if client == nil {
		// No client Timeout: the completion context (upstream
		// timeout + client disconnect) bounds this call.
		base := s.officialBase()
		client = &http.Client{
			Transport: &http.Transport{ForceAttemptHTTP2: true, DialContext: netutil.DialContext},
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 3 {
					return fmt.Errorf("official fallback: too many redirects")
				}
				if bu, err := url.Parse(base); err == nil &&
					!strings.EqualFold(req.URL.Host, bu.Host) {
					return fmt.Errorf("official fallback: cross-host redirect refused")
				}
				return nil
			},
		}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return Result{}, fmt.Errorf("official fallback request failed: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return Result{}, &transport.Error{
			Status: resp.StatusCode,
			Msg:    fmt.Sprintf("Official API fallback failed (HTTP %d): %s", resp.StatusCode, msg),
		}
	}
	var out struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Thinking string          `json:"thinking"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
		} `json:"content"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return Result{}, fmt.Errorf("official fallback: bad response: %w", err)
	}
	var res Result
	for _, b := range out.Content {
		switch b.Type {
		case "text":
			res.Text += b.Text
		case "thinking":
			res.Thinking += b.Thinking
		case "tool_use":
			args := string(b.Input)
			if args == "" {
				args = "{}"
			}
			id := b.ID
			if id == "" {
				id = "call_" + transportlessID()
			}
			res.Calls = append(res.Calls, ToolCall{ID: id, Name: b.Name, Arguments: args})
		}
	}
	res.Text = strings.TrimSpace(res.Text)
	return res, nil
}

// officialModel picks the model id sent to api.anthropic.com. An
// explicit official_model config / CLAUDE_OFFICIAL_MODEL wins.
// A client-requested id is passed through (agents send API-style
// ids), unless it is one of the claude.ai web-catalog ids, which
// the official API does not know; those -- and the defaulted
// web model when the client sent none -- map by family to the
// current API alias for that family.
func officialModel(req gwRequest) string {
	if v := strings.TrimSpace(os.Getenv("CLAUDE_OFFICIAL_MODEL")); v != "" {
		return v
	}
	if v := strings.TrimSpace(config.Get("official_model")); v != "" {
		return v
	}
	requested := strings.TrimSpace(req.RequestedModel)
	if requested != "" && requested != "-" && !isWebCatalogModel(requested) {
		return requested
	}
	family := strings.ToLower(requested + " " + req.Model)
	switch {
	case strings.Contains(family, "opus"):
		return "claude-opus-4-5"
	case strings.Contains(family, "haiku"):
		return "claude-haiku-4-5"
	default:
		return "claude-sonnet-4-5"
	}
}

// isWebCatalogModel reports whether id is a claude.ai catalog id
// (the built-in fallback list; live catalog ids share the
// claude-<family>-<major>-<minor> shape with no date suffix, so
// also match that shape when it is not a known API alias).
func isWebCatalogModel(id string) bool {
	for _, m := range Models {
		if id == m {
			return true
		}
	}
	// claude-sonnet-5-6 style: family + two numeric parts and
	// nothing else. API aliases (claude-sonnet-4-5) share the
	// shape, so only treat versions beyond the API aliases
	// above as web ids.
	parts := strings.Split(id, "-")
	if len(parts) == 4 && parts[0] == "claude" {
		switch parts[1] {
		case "opus", "sonnet", "haiku":
			major, err1 := strconv.Atoi(parts[2])
			minor, err2 := strconv.Atoi(parts[3])
			if err1 == nil && err2 == nil {
				return major > 4 || (major == 4 && minor > 5)
			}
		}
	}
	return false
}

// officialMessages converts normalized turns to Anthropic messages,
// merging consecutive same-role turns (the API requires alternation).
func officialMessages(turns []Turn) []any {
	type msg struct {
		role   string
		blocks []any
	}
	var msgs []msg
	add := func(role string, block any) {
		if len(msgs) > 0 && msgs[len(msgs)-1].role == role {
			msgs[len(msgs)-1].blocks = append(msgs[len(msgs)-1].blocks, block)
			return
		}
		msgs = append(msgs, msg{role, []any{block}})
	}
	for _, t := range turns {
		switch t.Role {
		case "user", "system":
			if t.Text != "" {
				add("user", map[string]any{"type": "text", "text": t.Text})
			}
		case "assistant":
			if t.Text != "" {
				add("assistant", map[string]any{"type": "text", "text": t.Text})
			}
			for _, c := range t.Calls {
				var input any
				if json.Unmarshal([]byte(c.Arguments), &input) != nil || input == nil {
					input = map[string]any{}
				}
				add("assistant", map[string]any{
					"type": "tool_use", "id": c.ID, "name": c.Name, "input": input,
				})
			}
		case "tool":
			add("user", map[string]any{
				"type": "tool_result", "tool_use_id": t.CallID,
				"content": t.Text, "is_error": t.CallErr,
			})
		}
	}
	if len(msgs) == 0 {
		msgs = append(msgs, msg{"user", []any{map[string]any{"type": "text", "text": "Hello"}}})
	}
	out := make([]any, len(msgs))
	for i, m := range msgs {
		out[i] = map[string]any{"role": m.role, "content": m.blocks}
	}
	return out
}
