package transport

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompletionPayloadBrowserShape(t *testing.T) {
	body := string(completionPayload("hi", SendOptions{Model: "claude-sonnet-5-6"}, true))
	keys := []string{`"prompt"`, `"timezone"`, `"locale"`, `"model"`, `"effort":"medium"`,
		`"thinking_mode":"auto"`, `"turn_message_uuids"`, `"attachments"`, `"files"`,
		`"sync_sources"`, `"completion_request_id"`, `"rendering_mode"`,
		`"create_conversation_params"`, `"paprika_mode":"auto"`, `"tools"`}
	last := -1
	for _, k := range keys {
		i := strings.Index(body, k)
		if i < 0 {
			t.Fatalf("missing %s in %s", k, body)
		}
		if i < last {
			t.Fatalf("field %s out of browser order", k)
		}
		last = i
	}
	if strings.Contains(body, "extended") || strings.Contains(body, "personalized_styles") {
		t.Fatal("old shape leaked")
	}
	follow := string(completionPayload("hi", SendOptions{Model: "claude-haiku-5-5", Parent: "p1"}, false))
	if strings.Contains(follow, "create_conversation_params") || !strings.Contains(follow, `"parent_message_uuid":"p1"`) {
		t.Fatal("follow-up shape wrong")
	}
	// fresh completion_request_id per request
	a := string(completionPayload("hi", SendOptions{}, false))
	b := string(completionPayload("hi", SendOptions{}, false))
	if a == b {
		t.Fatal("completion_request_id not fresh")
	}
}

func TestParseMessageLimit(t *testing.T) {
	ws := ParseMessageLimit(map[string]any{
		"type": "message_limit",
		"message_limit": map[string]any{"windows": map[string]any{
			"7d":     map[string]any{"utilization": 0.42, "resets_at": float64(1798000000)},
			"5h":     map[string]any{"utilization": 0.97, "resets_at": float64(1797900000)},
			"sonnet": map[string]any{"utilization": 1.0, "resets_at": "2026-12-22T10:00:00Z"},
		}},
	})
	if len(ws) != 3 || ws[0].Name != "5h" || ws[1].Name != "7d" {
		t.Fatalf("windows: %+v", ws)
	}
	if ws[0].ResetsAt != 1797900000 || ws[0].Utilization != 0.97 {
		t.Fatalf("5h: %+v", ws[0])
	}
	if ws[2].ResetsAt == 0 {
		t.Fatal("string resets_at not parsed")
	}
}

func TestStreamGzipAndClientHeaders(t *testing.T) {
	var gotBody []byte
	var gotHeader http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Error(err)
			}
			gotBody, _ = io.ReadAll(zr)
		} else {
			gotBody = raw
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_limit\ndata: {\"type\":\"message_limit\",\"message_limit\":{\"windows\":{\"5h\":{\"utilization\":0.5,\"resets_at\":1797900000}}}}\n\n")
	}))
	defer srv.Close()
	t.Setenv("CLAUDE_BASE_URL", srv.URL)
	t.Setenv("HOME", t.TempDir())
	c, err := NewFull("sessionKey=fake", "", "off")
	if err != nil {
		t.Fatal(err)
	}
	var limits []LimitWindow
	err = c.Stream(context.Background(), "org", "conv", "hi",
		SendOptions{Model: "claude-sonnet-5-6", NewConversation: true},
		func(ev Event) { limits = ev.MessageLimit() })
	if err != nil {
		t.Fatal(err)
	}
	if gotHeader.Get("Content-Encoding") != "gzip" {
		t.Fatal("body not gzipped")
	}
	for _, h := range []string{"Anthropic-Client-Sha", "Anthropic-Client-Build",
		"Anthropic-Client-Platform", "Anthropic-Client-Capabilities", "Anthropic-Device-Id"} {
		if gotHeader.Get(h) == "" {
			t.Fatalf("missing header %s", h)
		}
	}
	if !strings.Contains(string(gotBody), `"completion_request_id"`) {
		t.Fatal("payload shape missing")
	}
	if len(limits) != 1 || limits[0].Name != "5h" {
		t.Fatalf("message_limit not parsed: %+v", limits)
	}
}

func TestCompletionPayloadNestedOrderAndEmptyModel(t *testing.T) {
	body := string(completionPayload("hi", SendOptions{
		Parent: "p1", HumanUUID: "h1", AssistantUUID: "a1"}, true))
	hi := strings.Index(body, `"human_message_uuid":"h1"`)
	ai := strings.Index(body, `"assistant_message_uuid":"a1"`)
	if hi < 0 || ai < 0 || hi > ai {
		t.Fatalf("turn uuid order wrong: %s", body)
	}
	if strings.Contains(body, `"model":""`) || strings.Contains(body, `"model":`) {
		t.Fatalf("empty model must be omitted: %s", body)
	}
	ni := strings.Index(body, `"name":""`)
	pi := strings.Index(body, `"paprika_mode"`)
	ti := strings.Index(body, `"tool_search_mode"`)
	if !(ni >= 0 && ni < pi && pi < ti) {
		t.Fatalf("create_conversation_params order wrong: %s", body)
	}
}

func TestEventMessageUUID(t *testing.T) {
	ev := Event{Type: "message_start", Data: map[string]any{
		"message": map[string]any{"uuid": "m-1"}}}
	if ev.MessageUUID() != "m-1" {
		t.Fatalf("uuid = %q", ev.MessageUUID())
	}
	if (Event{Data: map[string]any{}}).MessageUUID() != "" {
		t.Fatal("absent uuid must be empty")
	}
}
