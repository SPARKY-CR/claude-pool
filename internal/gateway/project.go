package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"claude/internal/config"
)

// Claude Projects mode: one fixed project per pooled account is
// the agent's home. The system+tools header (slimmed) is seeded
// once into project knowledge; every new/rotated chat is created
// inside the project and inherits it, so the heavy header is not
// resent. Delta reuse inside a chat is unchanged; rotation is a
// new chat in the same project plus summary/anchors; an account
// switch uses that account's project. Any project API failure
// falls back to the previous full-header mode, logged.

const (
	projectName       = "agent-gateway"
	projectHeaderDoc  = "agent-header.md"
	projectHeaderMark = "<!-- agent-header-hash: "

	// Growth safeguards. The header is replaced, never appended,
	// and capped: an oversized header would eat the context window
	// of every chat in the project, so past the cap the gateway
	// falls back to sending the header in the prompt instead.
	defaultProjectHeaderMaxChars    = 120000
	defaultProjectKnowledgeMaxChars = 200000
	// Free accounts allow five projects; gateway projects stay
	// under that, leaving room for the user's own project.
	defaultMaxGatewayProjects = 4
	// Cached project UUIDs expire so a project the user deleted
	// or renamed is re-discovered instead of failing forever.
	projectCacheTTL     = 6 * time.Hour
	maxProjectCacheSize = 32
	projectHealthFile   = ".claude_gateway_project_health"
)

func projectIntConfig(env, key string, def int) int {
	for _, raw := range []string{os.Getenv(env), config.Get(key)} {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func projectHeaderMaxChars() int {
	return projectIntConfig("CLAUDE_PROJECT_HEADER_MAX_CHARS", "project_header_max_chars", defaultProjectHeaderMaxChars)
}

func projectKnowledgeMaxChars() int {
	return projectIntConfig("CLAUDE_PROJECT_KNOWLEDGE_MAX_CHARS", "project_knowledge_max_chars", defaultProjectKnowledgeMaxChars)
}

func maxGatewayProjects() int {
	return projectIntConfig("CLAUDE_PROJECT_MAX_PROJECTS", "project_max_projects", defaultMaxGatewayProjects)
}

// projectNameForHash splits different agent headers into their
// own projects so two agents never overwrite each other's seeded
// header. The original unsuffixed project is still reused when
// its seeded hash matches (see runner).
func projectNameForHash(hash string) string {
	if len(hash) > 8 {
		hash = hash[:8]
	}
	return projectName + "-" + hash
}

func isGatewayProject(name string) bool {
	return name == projectName || strings.HasPrefix(name, projectName+"-")
}

// projectHealth is the private on-disk record `claude limits`
// reads. No content, no UUIDs, no secrets: sizes and outcomes.
type projectHealth struct {
	Account     string `json:"account"`
	HeaderHash  string `json:"header_hash"`
	HeaderChars int    `json:"header_chars"`
	Seeded      bool   `json:"seeded"`
	Fallbacks   int    `json:"fallbacks"`
	LastError   string `json:"last_error,omitempty"`
	UpdatedAt   int64  `json:"updated_at"`
}

func recordProjectHealth(account, hash string, headerChars int, seeded bool, err error) {
	path := filepath.Join(config.Home(), projectHealthFile)
	_ = config.WithFileLock(path, func() error {
		var list []projectHealth
		if b, e := os.ReadFile(path); e == nil {
			_ = json.Unmarshal(b, &list)
		}
		found := false
		for i := range list {
			if list[i].Account == account {
				list[i].HeaderHash = hash
				list[i].HeaderChars = headerChars
				list[i].Seeded = seeded
				list[i].UpdatedAt = time.Now().Unix()
				if err != nil {
					list[i].Fallbacks++
					list[i].LastError = errorCode(err)
				} else {
					list[i].LastError = ""
				}
				found = true
			}
		}
		if !found {
			h := projectHealth{Account: account, HeaderHash: hash,
				HeaderChars: headerChars, Seeded: seeded, UpdatedAt: time.Now().Unix()}
			if err != nil {
				h.Fallbacks = 1
				h.LastError = errorCode(err)
			}
			list = append(list, h)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Account < list[j].Account })
		b, e := json.Marshal(list)
		if e != nil {
			return e
		}
		return config.WritePrivate(path, b)
	})
}

// ProjectRunner is implemented by the real runner; fakes in tests
// implement it to exercise project flow/fallback.
type ProjectRunner interface {
	EnsureProject(ctx context.Context, account, header, hash string) (projectUUID string, seeded bool, err error)
}

func (s *Server) projectMode() bool {
	if s.ProjectMode != nil {
		return *s.ProjectMode
	}
	for _, raw := range []string{os.Getenv("CLAUDE_PROJECT_MODE"), config.Get("project_mode")} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "off", "0", "false", "no":
			return false
		case "on", "1", "true", "yes":
			return true
		}
	}
	return false // opt-in only (audit L6)
}

// slimTools shortens tool definitions for seeding and for every
// prompt header: tools are sorted by name (stable header hash
// even when the agent reorders its list), duplicate names keep
// the first definition, descriptions keep only the first
// sentence (capped), and schemas keep only structural keys.
// Names, parameter names/types, required fields and enums stay,
// so calls still validate against the original schemas
// client-side. Measured on Claude Code (2026-12-22): 12 tools,
// 18258 description + 12726 schema chars raw.
func slimTools(tools []Tool) []Tool {
	sorted := append([]Tool(nil), tools...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	out := make([]Tool, 0, len(sorted))
	seen := map[string]bool{}
	for _, t := range sorted {
		if seen[t.Name] {
			continue
		}
		seen[t.Name] = true
		desc := strings.Join(strings.Fields(t.Description), " ")
		if idx := strings.Index(desc, ". "); idx > 0 && idx < 140 {
			desc = desc[:idx+1]
		}
		desc = truncateRunes(desc, 140)
		out = append(out, Tool{Name: t.Name, Description: desc, Schema: slimSchema(t.Schema)})
	}
	return out
}

// schemaKeepKeys are the JSON-schema keys the model needs to
// form a valid call. Everything else (descriptions beyond a
// short top-level property hint, examples, defaults, titles,
// vendor extensions) is dropped: it cost thousands of chars
// per header and the gateway validates against the original
// schema anyway.
var schemaKeepKeys = map[string]bool{
	"type": true, "properties": true, "required": true,
	"enum": true, "const": true, "items": true,
	"prefixItems": true, "anyOf": true, "oneOf": true,
	"allOf": true, "not": true, "additionalProperties": true,
	"$defs": true, "definitions": true, "$ref": true,
	"format": true, "pattern": true,
	"minimum": true, "maximum": true,
	"exclusiveMinimum": true, "exclusiveMaximum": true,
	"minLength": true, "maxLength": true,
	"minItems": true, "maxItems": true, "minProperties": true,
}

func slimSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	b, err := json.Marshal(slimValue(v, 0))
	if err != nil {
		return raw
	}
	return b
}

// slimValue keeps only schemaKeepKeys. A short description
// survives only on top-level properties (depth 1), where the
// parameter's meaning often lives nowhere else; nested
// descriptions are dropped. Required lists are deduplicated
// in their original order; enum values pass through verbatim.
func slimValue(v any, depth int) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			if k == "description" {
				if depth == 1 {
					if s, ok := val.(string); ok {
						out[k] = truncateRunes(strings.Join(strings.Fields(s), " "), 48)
					}
				}
				continue
			}
			if !schemaKeepKeys[k] {
				continue
			}
			switch k {
			case "properties", "$defs", "definitions":
				if props, ok := val.(map[string]any); ok {
					kept := map[string]any{}
					for name, schema := range props {
						kept[name] = slimValue(schema, depth+1)
					}
					out[k] = kept
					continue
				}
			case "required":
				if arr, ok := val.([]any); ok {
					seen := map[string]bool{}
					kept := []any{}
					for _, e := range arr {
						if s, ok := e.(string); ok {
							if seen[s] {
								continue
							}
							seen[s] = true
						}
						kept = append(kept, e)
					}
					out[k] = kept
					continue
				}
			case "enum", "const":
				out[k] = val
				continue
			case "additionalProperties":
				if _, isBool := val.(bool); isBool {
					out[k] = val
					continue
				}
			}
			out[k] = slimValue(val, depth+1)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = slimValue(e, depth+1)
		}
		return out
	}
	return v
}

// projectHeader is the seeded header text plus its version hash.
func projectHeader(system string, tools []Tool) (string, string) {
	head := promptHead(system, slimTools(tools), "")
	return head, hashOf(canonicalText(head))
}

var errProjectNegativeCached = fmt.Errorf("project ensure recently failed (negative cache)")

type projectCacheEntry struct {
	uuid string
	at   time.Time
}

// projectFlightCall is one in-flight ensureProject; waiters share
// its result instead of running EnsureProject again.
type projectFlightCall struct {
	done   chan struct{}
	uuid   string
	seeded bool
	err    error
}

// ensureProject returns the project UUID for this account/header,
// using the per-server cache so steady-state requests make no
// project API calls. Cache entries expire (deleted/renamed
// project recovery) and the cache is size-capped. An oversized
// header is refused here so the caller falls back instead of
// seeding a knowledge doc that fills every chat's context.
func (s *Server) ensureProject(ctx context.Context, account, header, hash string) (string, bool, error) {
	if runeLen(header) > projectHeaderMaxChars() {
		err := fmt.Errorf("project header too large: %d chars over cap %d", runeLen(header), projectHeaderMaxChars())
		recordProjectHealth(account, hash[:8], runeLen(header), false, err)
		return "", false, err
	}
	key := account + "|" + hash
	// Single-flight per key: concurrent first requests for the
	// same account+header share one EnsureProject instead of each
	// listing/creating projects (duplicates against the free
	// project limit) and re-seeding the header doc.
	for {
		s.mu.Lock()
		if s.projectCache == nil {
			s.projectCache = map[string]projectCacheEntry{}
		}
		cached, ok := s.projectCache[key]
		if ok && cached.uuid == "" && time.Since(cached.at) < 60*time.Second {
			s.mu.Unlock()
			return "", false, errProjectNegativeCached
		}
		if ok && cached.uuid != "" && time.Since(cached.at) < projectCacheTTL {
			s.mu.Unlock()
			return cached.uuid, false, nil
		}
		if s.projectFlight == nil {
			s.projectFlight = map[string]*projectFlightCall{}
		}
		if flight, flying := s.projectFlight[key]; flying {
			s.mu.Unlock()
			select {
			case <-flight.done:
				if flight.err == nil && flight.uuid != "" {
					return flight.uuid, false, nil
				}
				return "", false, flight.err // N4: share leader failure
			case <-ctx.Done():
				return "", false, ctx.Err()
			}
		}
		flight := &projectFlightCall{done: make(chan struct{})}
		s.projectFlight[key] = flight
		s.mu.Unlock()
		uuid, seeded, err := s.ensureProjectOnce(ctx, account, header, hash, key)
		s.mu.Lock()
		delete(s.projectFlight, key)
		flight.uuid, flight.seeded, flight.err = uuid, seeded, err
		close(flight.done)
		s.mu.Unlock()
		return uuid, seeded, err
	}
}

// ensureProjectOnce runs the actual EnsureProject + cache store.
// Only the single-flight leader for the key calls it.
func (s *Server) ensureProjectOnce(ctx context.Context, account, header, hash, key string) (string, bool, error) {
	pr, isRunner := s.Runner.(ProjectRunner)
	if !isRunner {
		recordProjectHealth(account, hash[:8], runeLen(header), false, errNoProjectRunner)
		return "", false, errNoProjectRunner
	}
	uuid, seeded, err := pr.EnsureProject(ctx, account, header, hash)
	if err != nil || uuid == "" {
		s.mu.Lock()
		if s.projectCache == nil {
			s.projectCache = map[string]projectCacheEntry{}
		}
		s.projectCache[key] = projectCacheEntry{uuid: "", at: time.Now()}
		s.mu.Unlock()
		if err == nil {
			err = errNoProjectRunner
		}
		recordProjectHealth(account, hash[:8], runeLen(header), false, err)
		return "", false, err
	}
	s.mu.Lock()
	if s.projectCache == nil {
		s.projectCache = map[string]projectCacheEntry{}
	}
	now := time.Now()
	for k, e := range s.projectCache {
		if now.Sub(e.at) >= projectCacheTTL {
			delete(s.projectCache, k)
		}
	}
	for len(s.projectCache) >= maxProjectCacheSize {
		oldest, oldestAt := "", now
		for k, e := range s.projectCache {
			if e.at.Before(oldestAt) {
				oldest, oldestAt = k, e.at
			}
		}
		if oldest == "" {
			break
		}
		delete(s.projectCache, oldest)
	}
	if seeded {
		for k, e := range s.projectCache {
			if k != key && e.uuid == uuid {
				delete(s.projectCache, k)
			}
		}
	}
	s.projectCache[key] = projectCacheEntry{uuid: uuid, at: now}
	s.mu.Unlock()
	recordProjectHealth(account, hash[:8], runeLen(header), seeded, nil)
	return uuid, seeded, nil
}

var errNoProjectRunner = &projectError{"runner has no project support"}

type projectError struct{ msg string }

func (e *projectError) Error() string { return e.msg }
