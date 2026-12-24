package transport

// Browser-shaped completion requests, matching what the claude.ai
// web client itself sends (public capture reported by OmniRoute
// PR #22391, 2026-12-07 free-account browser): same fields in the
// same order, fresh completion_request_id per request, thinking
// "auto" with medium effort by default, gzip body, client build
// headers. Older-shaped requests were rate limited on the second
// message while the browser was not.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"claude/internal/config"
)

const clientCapabilities = "mfa_sms_v1, mfa_email_v1, plugin_reach_v2, saved_notice_line_v1, greeting_timed_line_v1, tawny_sandpiper_v1"

// orderedField is one JSON object field, marshaled in slice order.
type orderedField struct {
	key string
	val any
}

// orderedObject marshals as a JSON object in field order, so
// nested objects (turn_message_uuids, create_conversation_params)
// keep browser field order instead of Go map key sorting.
type orderedObject []orderedField

func (o orderedObject) MarshalJSON() ([]byte, error) {
	return marshalOrdered(o), nil
}

func marshalOrdered(fields []orderedField) []byte {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := json.Marshal(f.key)
		v, _ := json.Marshal(f.val)
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// completionPayload builds the browser-ordered completion body.
// newConv adds create_conversation_params (inline creation);
// follow-ups carry parent_message_uuid instead when known.
func completionPayload(prompt string, opts SendOptions, newConv bool) []byte {
	effort := opts.Effort
	thinking := any("auto")
	if effort == "off" {
		effort = "medium"
		thinking = nil
	} else if effort == "" {
		effort = "medium"
	}
	model := opts.Model
	fields := []orderedField{{"prompt", prompt}}
	if opts.Parent != "" {
		fields = append(fields, orderedField{"parent_message_uuid", opts.Parent})
	}
	fields = append(fields,
		orderedField{"timezone", localTimezone()},
		orderedField{"locale", "en-US"},
	)
	if model != "" {
		fields = append(fields, orderedField{"model", model})
	}
	humanUUID, assistantUUID := opts.HumanUUID, opts.AssistantUUID
	if humanUUID == "" {
		humanUUID = UUID()
	}
	if assistantUUID == "" {
		assistantUUID = UUID()
	}
	fields = append(fields,
		orderedField{"effort", effort},
		orderedField{"thinking_mode", thinking},
		orderedField{"turn_message_uuids", orderedObject{
			{"human_message_uuid", humanUUID},
			{"assistant_message_uuid", assistantUUID},
		}},
		orderedField{"attachments", []any{}},
		orderedField{"files", []any{}},
		orderedField{"sync_sources", []any{}},
		orderedField{"completion_request_id", UUID()},
		orderedField{"rendering_mode", "messages"},
	)
	if newConv {
		paprika := thinking
		params := orderedObject{{"name", ""}}
		if model != "" {
			params = append(params, orderedField{"model", model})
		}
		params = append(params,
			orderedField{"include_conversation_preferences", true},
			orderedField{"paprika_mode", paprika},
			orderedField{"compass_mode", nil},
			orderedField{"tool_search_mode", "auto"},
			orderedField{"is_temporary", false},
			orderedField{"enabled_imagine", true},
		)
		if opts.ProjectUUID != "" {
			params = append(params, orderedField{"project_uuid", opts.ProjectUUID})
		}
		fields = append(fields, orderedField{"create_conversation_params", params})
	}
	fields = append(fields, orderedField{"tools", []any{}})
	return marshalOrdered(fields)
}

func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(b)
	w.Close()
	return buf.Bytes()
}

// ---- client build stamp (anthropic-client-sha / -build) ----

var (
	buildMu     sync.Mutex
	buildSHA    = "unknown"
	buildStamp  = "unknown"
	buildExpiry time.Time
)

var (
	gitHashRe = regexp.MustCompile(`data-git-hash="([^"]+)"`)
	buildTsRe = regexp.MustCompile(`data-build-timestamp="([^"]+)"`)
)

// parseBuildStamp extracts the stamp from the page <html> attrs.
func parseBuildStamp(html string) (sha, build string) {
	sha, build = "unknown", "unknown"
	if m := gitHashRe.FindStringSubmatch(html); m != nil {
		sha = m[1]
	}
	if m := buildTsRe.FindStringSubmatch(html); m != nil {
		build = m[1]
	}
	return
}

// clientBuild returns the cached stamp, refreshing from /new at
// most every 30 minutes (5 on failure). Best effort: any failure
// keeps "unknown", the web client's own fallback.
func (c *Client) clientBuild(ctx context.Context) (string, string) {
	buildMu.Lock()
	if time.Now().Before(buildExpiry) {
		sha, b := buildSHA, buildStamp
		buildMu.Unlock()
		return sha, b
	}
	buildMu.Unlock()
	sha, stamp := "unknown", "unknown"
	ok := false
	if c.Base == BaseURL {
		rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		resp, err := c.do(rctx, "GET", "/new", "text/html", nil)
		if err == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			sha, stamp = parseBuildStamp(string(body))
			ok = sha != "unknown"
		}
		cancel()
	}
	buildMu.Lock()
	buildSHA, buildStamp = sha, stamp
	if ok {
		buildExpiry = time.Now().Add(30 * time.Minute)
	} else {
		buildExpiry = time.Now().Add(5 * time.Minute)
	}
	buildMu.Unlock()
	return sha, stamp
}

// localTimezone is the IANA name sent in the completion payload.
// It used to be hard-coded to Asia/Tehran for every user, which is
// both wrong elsewhere and a fingerprint that conflicts with the
// egress IP/locale (C-26). Resolution order: CLAUDE_TIMEZONE env,
// "timezone" config key, TZ env, the local zone's own name, the
// /etc/localtime symlink target. If none yields a name, a +03:30
// offset still maps to Asia/Tehran (the historical default, and
// the only common zone at that offset year-round); anything else
// falls back to UTC rather than claiming Tehran.
func localTimezone() string {
	if v := os.Getenv("CLAUDE_TIMEZONE"); validZoneName(v) {
		return v
	}
	if v := config.Get("timezone"); validZoneName(v) {
		return v
	}
	link := ""
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		link = target
	}
	_, offset := time.Now().Zone()
	return timezoneName(os.Getenv("TZ"), time.Local.String(), link, offset)
}

// validZoneName reports whether v is a loadable IANA zone name.
func validZoneName(v string) bool {
	if v == "" || v == "Local" {
		return false
	}
	_, err := time.LoadLocation(v)
	return err == nil
}

// timezoneName is the pure part of localTimezone, split for tests.
func timezoneName(tzEnv, localName, localtimeLink string, offsetSeconds int) string {
	if v := strings.TrimPrefix(tzEnv, ":"); validZoneName(v) {
		return v
	}
	if validZoneName(localName) {
		return localName
	}
	if i := strings.Index(localtimeLink, "zoneinfo/"); i >= 0 {
		if v := localtimeLink[i+len("zoneinfo/"):]; validZoneName(v) {
			return v
		}
	}
	if offsetSeconds == 3*3600+1800 {
		return "Asia/Tehran"
	}
	return "UTC"
}

var (
	deviceMu sync.Mutex
	device   string
)

// deviceID is a stable per-install id, like the browser's. The
// read-then-create is serialised in-process and the file is
// created with O_EXCL, so concurrent first calls (or two
// processes) converge on one id instead of each minting its own
// and the last write winning (C-36).
func deviceID() string {
	deviceMu.Lock()
	defer deviceMu.Unlock()
	if device != "" {
		return device
	}
	path := filepath.Join(config.Home(), ".claude_device_id")
	read := func() string {
		if b, err := os.ReadFile(path); err == nil {
			return strings.TrimSpace(string(b))
		}
		return ""
	}
	if id := read(); id != "" {
		device = id
		return id
	}
	id := UUID()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			_, _ = f.WriteString(id + "\n")
			_ = f.Close()
			device = id
			return id
		}
	}
	// Lost the create race (or the dir is unwritable): prefer
	// whatever is on disk now; only keep our id if still nothing.
	if existing := read(); existing != "" {
		device = existing
		return existing
	}
	device = id
	return id
}

// ---- message_limit event ----

// LimitWindow is one rate-limit window from the stream's
// message_limit event (the only place a free account's windows
// and reset times appear; /usage returns nulls there).
type LimitWindow struct {
	Name        string  `json:"name"`
	Utilization float64 `json:"utilization"` // fraction 0..1 as sent
	ResetsAt    int64   `json:"resets_at"`   // unix seconds, 0 unknown
}

// ParseMessageLimit extracts windows from a message_limit event.
// Shape: {type:"message_limit", message_limit:{windows:{
// "5h":{utilization,resets_at}, "7d":{...}, ...}}}. Tolerant of
// extra windows (per-model buckets) and string timestamps.
func ParseMessageLimit(data map[string]any) []LimitWindow {
	ml, _ := data["message_limit"].(map[string]any)
	if ml == nil {
		ml = data
	}
	windows, _ := ml["windows"].(map[string]any)
	if windows == nil {
		return nil
	}
	var out []LimitWindow
	for name, v := range windows {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		w := LimitWindow{Name: name}
		if u, ok := m["utilization"].(float64); ok {
			w.Utilization = u
		}
		switch r := m["resets_at"].(type) {
		case float64:
			w.ResetsAt = int64(r)
			if w.ResetsAt > 1e12 { // milliseconds
				w.ResetsAt /= 1000
			}
		case string:
			if t, err := time.Parse(time.RFC3339, r); err == nil {
				w.ResetsAt = t.Unix()
			}
		}
		out = append(out, w)
	}
	// stable order: 5h, 7d, rest alphabetical
	rank := func(n string) int {
		switch n {
		case "5h":
			return 0
		case "7d":
			return 1
		}
		return 2
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if rank(out[j].Name) < rank(out[i].Name) ||
				(rank(out[j].Name) == rank(out[i].Name) && out[j].Name < out[i].Name) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// MessageUUID extracts the assistant message uuid from a
// stream event when the server sends one (message_start /
// message_delta shapes vary). "" when absent: the caller then
// falls back to the client-generated turn assistant uuid,
// which is what the browser itself uses as the next parent.
func (e Event) MessageUUID() string {
	for _, key := range []string{"assistant_message_uuid", "message_uuid"} {
		if s, ok := e.Data[key].(string); ok && s != "" {
			return s
		}
	}
	if msg, ok := e.Data["message"].(map[string]any); ok {
		for _, key := range []string{"uuid", "id"} {
			if s, ok := msg[key].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func (e Event) MessageLimit() []LimitWindow {
	if e.Type != "message_limit" {
		return nil
	}
	return ParseMessageLimit(e.Data)
}
