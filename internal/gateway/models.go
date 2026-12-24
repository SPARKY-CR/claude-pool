package gateway

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"claude/internal/config"
	"claude/internal/transport"
)

// The model list is dynamic and exact from Claude itself: the
// gateway reads each pooled account's claude.ai bootstrap catalog
// (claude_ai_available_models + chat model_selector_config/state),
// merges across accounts, caches with a TTL and refreshes when
// stale or on ?refresh=1. A model Claude releases appears in
// /v1/models automatically, with its display name, minimum tier and
// disabled state exactly as the site reports them. Only when every
// fetch fails does it fall back to the last-known cache, then to a
// small built-in list.

// ModelLister is implemented by runners that can fetch the live
// Claude model catalog for one pooled account.
type ModelLister interface {
	Models(ctx context.Context, account string) ([]transport.ModelInfo, error)
}

// fallbackModels is only a last resort when Claude cannot be
// reached and no cache exists yet.
var fallbackModels = []transport.ModelInfo{
	{ID: "claude-sonnet-5-6", DisplayName: "Sonnet 5.6", MinimumTier: "free", Default: true, InChatSelector: true},
	{ID: "claude-haiku-5-5", DisplayName: "Haiku 5.5", MinimumTier: "free", InChatSelector: true},
	{ID: "claude-sonnet-5-5", DisplayName: "Sonnet 5.5", MinimumTier: "free", InChatSelector: true},
	{ID: "claude-sonnet-5", DisplayName: "Sonnet 5", MinimumTier: "free", InChatSelector: true},
}

// Models keeps the old exported name as the fallback id list.
var Models = func() []string {
	var ids []string
	for _, m := range fallbackModels {
		ids = append(ids, m.ID)
	}
	return ids
}()

type modelCatalog struct {
	models    []transport.ModelInfo
	perAcct   map[string][]transport.ModelInfo
	fetchedAt time.Time
	source    string // "claude" | "cache" | "fallback"
}

func modelsTTL() time.Duration {
	if v := os.Getenv("CLAUDE_MODELS_TTL_MINUTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Minute
		}
	}
	if v := config.Get("models_ttl_minutes"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Minute
		}
	}
	return 15 * time.Minute
}

// mergeModels merges per-account catalogs preserving Claude's order.
// A model available on any account is available; display data comes
// from the first account that provides it.
func mergeModels(perAcct map[string][]transport.ModelInfo, order []string) []transport.ModelInfo {
	var out []transport.ModelInfo
	index := map[string]int{}
	for _, account := range order {
		for _, m := range perAcct[account] {
			if i, ok := index[m.ID]; ok {
				cur := &out[i]
				if m.Available() && !cur.Available() {
					cur.Disabled = false
					cur.DisabledReason = ""
					cur.InChatSelector = true
				}
				if cur.DisplayName == "" {
					cur.DisplayName = m.DisplayName
				}
				if cur.MinimumTier == "" || m.MinimumTier == "free" {
					if m.MinimumTier != "" {
						cur.MinimumTier = m.MinimumTier
					}
				}
				if cur.Section == "" {
					cur.Section = m.Section
				}
				if cur.HardLimit == 0 {
					cur.HardLimit = m.HardLimit
				}
				cur.Default = cur.Default || m.Default
				continue
			}
			index[m.ID] = len(out)
			out = append(out, m)
		}
	}
	return out
}

// catalog returns the merged live catalog, refreshing when stale or
// forced. Fetch failures fall back to last-known cache, then the
// built-in list, so /v1/models never hard-fails. The network fetch
// runs without holding modelsMu (single-flight: concurrent callers
// wait for the one fetch, or give up on ctx and use the cache), so
// a slow refresh does not block unrelated bookkeeping.
func (s *Server) catalog(ctx context.Context, force bool) modelCatalog {
	for {
		s.modelsMu.Lock()
		if s.modelsCache != nil && !force &&
			time.Since(s.modelsCache.fetchedAt) < modelsTTL() {
			c := *s.modelsCache
			c.source = "cache"
			s.modelsMu.Unlock()
			return c
		}
		if !force && !s.modelsFailAt.IsZero() && time.Since(s.modelsFailAt) < 45*time.Second {
			s.modelsMu.Unlock()
			return s.catalogFallback()
		}
		if s.modelsFetching != nil {
			done := s.modelsFetching
			s.modelsMu.Unlock()
			select {
			case <-done:
				continue // re-check the refreshed cache
			case <-ctx.Done():
				return s.catalogFallback()
			}
		}
		done := make(chan struct{})
		s.modelsFetching = done
		s.modelsMu.Unlock()

		cat, ok := s.fetchCatalog(ctx)

		s.modelsMu.Lock()
		if ok {
			s.modelsCache = &cat
			s.modelsFailAt = time.Time{}
		} else {
			s.modelsFailAt = time.Now()
		}
		s.modelsFetching = nil
		close(done)
		s.modelsMu.Unlock()
		if ok {
			return cat
		}
		return s.catalogFallback()
	}
}

// catalogFallback returns the last-known cache, else the built-in list.
func (s *Server) catalogFallback() modelCatalog {
	s.modelsMu.Lock()
	defer s.modelsMu.Unlock()
	if s.modelsCache != nil {
		c := *s.modelsCache
		c.source = "cache"
		return c
	}
	return modelCatalog{models: fallbackModels, fetchedAt: time.Now(), source: "fallback"}
}

// fetchCatalog reads every pooled account's catalog (short timeout
// per account) and merges. ok=false when nothing could be fetched.
func (s *Server) fetchCatalog(ctx context.Context) (modelCatalog, bool) {
	lister, ok := s.Runner.(ModelLister)
	accounts := transport.ListAccounts()
	if !ok || len(accounts) == 0 {
		return modelCatalog{}, false
	}
	perAcct := map[string][]transport.ModelInfo{}
	for _, account := range accounts {
		fctx, cancel := s.withShortTimeout(ctx)
		models, err := lister.Models(fctx, account)
		cancel()
		if err == nil && len(models) > 0 {
			perAcct[account] = models
		}
	}
	if len(perAcct) == 0 {
		return modelCatalog{}, false
	}
	return modelCatalog{
		models:    mergeModels(perAcct, accounts),
		perAcct:   perAcct,
		fetchedAt: time.Now(),
		source:    "claude",
	}, true
}

// defaultModel is Claude's own current default for the pool
// (model_selector_state), else the first available model.
func (s *Server) defaultModel(ctx context.Context) string {
	cat := s.catalog(ctx, false)
	for _, m := range cat.models {
		if m.Default {
			return m.ID
		}
	}
	for _, m := range cat.models {
		if m.Available() {
			return m.ID
		}
	}
	if len(cat.models) > 0 {
		return cat.models[0].ID
	}
	return Models[0]
}

// resolveWebModel maps a requested model to the exact value the
// Claude web endpoint expects. Ids from Claude's own live catalog
// are sent verbatim; unknown/API-style ids send no model (account
// default), because the web endpoint rejects those with HTTP 400.
// An explicit web_model config still wins when the request names
// no catalog model. enabledAccounts lists pooled accounts where
// Claude says the model is selectable (empty = unknown/none).
func (s *Server) resolveWebModel(ctx context.Context, requested string) (string, map[string]bool) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return config.Get("web_model"), nil
	}
	cat := s.catalog(ctx, false)
	for _, m := range cat.models {
		if m.ID == requested {
			enabled := map[string]bool{}
			for account, models := range cat.perAcct {
				for _, am := range models {
					if am.ID == requested && am.Available() {
						enabled[account] = true
					}
				}
			}
			return requested, enabled
		}
	}
	// API-style ids (claude-sonnet-4-5-20250929) map to the newest
	// live catalog model of the same family instead of silently
	// using the account default.
	for _, fam := range []string{"opus", "sonnet", "haiku"} {
		if strings.Contains(strings.ToLower(requested), fam) {
			for _, m := range cat.models {
				if strings.Contains(strings.ToLower(m.ID), fam) && m.Available() {
					enabled := map[string]bool{}
					for account, models := range cat.perAcct {
						for _, am := range models {
							if am.ID == m.ID && am.Available() {
								enabled[account] = true
							}
						}
					}
					return m.ID, enabled
				}
			}
		}
	}
	return config.Get("web_model"), nil
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, r, 405, "invalid_request_error", "Method not allowed.")
		return
	}
	force := r.URL.Query().Get("refresh") == "1"
	cat := s.catalog(r.Context(), force)
	w.Header().Set("X-Claude-Models-Source", cat.source)
	// Anthropic shape when the caller speaks Anthropic.
	if r.Header.Get("anthropic-version") != "" {
		data := []any{}
		for _, m := range cat.models {
			data = append(data, map[string]any{
				"type": "model", "id": m.ID,
				"display_name":    m.DisplayNameOrID(),
				"created_at":      "1970-01-01T00:00:00Z",
				"minimum_tier":    m.MinimumTier,
				"disabled":        m.Disabled,
				"disabled_reason": m.DisabledReason,
				"available":       m.Available(),
				"default":         m.Default,
			})
		}
		first, last := "", ""
		if len(cat.models) > 0 {
			first = cat.models[0].ID
			last = cat.models[len(cat.models)-1].ID
		}
		writeJSON(w, 200, map[string]any{
			"data": data, "has_more": false,
			"first_id": first, "last_id": last,
		})
		return
	}
	data := []any{}
	for _, m := range cat.models {
		data = append(data, map[string]any{
			"id": m.ID, "object": "model", "created": 0,
			"owned_by":        "claude-pool",
			"display_name":    m.DisplayNameOrID(),
			"name":            m.DisplayNameOrID(),
			"minimum_tier":    m.MinimumTier,
			"section":         m.Section,
			"disabled":        m.Disabled,
			"disabled_reason": m.DisabledReason,
			"available":       m.Available(),
			"default":         m.Default,
			"hard_limit":      m.HardLimit,
		})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}
