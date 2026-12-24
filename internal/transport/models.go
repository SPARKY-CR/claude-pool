package transport

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
)

// ModelInfo is one model exactly as claude.ai itself lists it in the
// bootstrap payload the web app loads at startup
// (GET /edge-api/bootstrap/{org}/app_start):
//
//   - claude_ai_available_models.models[] gives the catalog order,
//     model_id and minimum_tier (free/pro/...).
//   - model_selector_config (the "chat" section) gives display name,
//     section, disabled/disabled_reason and hard_limit per model.
//   - model_selector_state (the "chat" entry) gives the account's
//     current default model.
//
// Nothing here is hardcoded: a model Claude releases appears in the
// bootstrap and therefore here, with no code change.
type ModelInfo struct {
	ID             string `json:"id"`
	DisplayName    string `json:"display_name,omitempty"`
	MinimumTier    string `json:"minimum_tier,omitempty"`
	Section        string `json:"section,omitempty"`
	Disabled       bool   `json:"disabled"`
	DisabledReason string `json:"disabled_reason,omitempty"`
	HardLimit      int64  `json:"hard_limit,omitempty"`
	Default        bool   `json:"default,omitempty"`
	// InChatSelector reports whether the chat model picker lists it.
	// A catalog model can exist without being selectable in chat
	// (for example a retired predecessor kept for old sessions).
	InChatSelector bool `json:"in_chat_selector"`
}

// Available reports whether this account can select the model in
// chat right now, per Claude's own picker state.
func (m ModelInfo) Available() bool { return m.InChatSelector && !m.Disabled }

type bootstrapModels struct {
	Account struct {
		EmailAddress string `json:"email_address"`
	} `json:"account"`
	Available struct {
		Models []struct {
			ModelID     string `json:"model_id"`
			MinimumTier string `json:"minimum_tier"`
		} `json:"models"`
	} `json:"claude_ai_available_models"`
	SelectorConfig []struct {
		ID     string `json:"id"`
		Models []struct {
			ID             string `json:"id"`
			Name           string `json:"name"`
			Section        string `json:"section"`
			Disabled       bool   `json:"disabled"`
			DisabledReason *struct {
				Type string `json:"type"`
			} `json:"disabled_reason"`
			HardLimit int64 `json:"hard_limit"`
		} `json:"models"`
	} `json:"model_selector_config"`
	SelectorState []struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	} `json:"model_selector_state"`
}

// ParseBootstrapModels extracts the model catalog from a bootstrap
// payload. Catalog order is preserved; picker data enriches it, and
// picker-only models are appended in picker order.
func ParseBootstrapModels(data []byte) ([]ModelInfo, error) {
	var boot bootstrapModels
	if err := json.Unmarshal(data, &boot); err != nil {
		return nil, err
	}
	defaultModel := ""
	for _, st := range boot.SelectorState {
		if st.ID == "chat" {
			defaultModel = st.Model
		}
	}
	picker := map[string]ModelInfo{}
	var pickerOrder []string
	for _, section := range boot.SelectorConfig {
		if section.ID != "chat" {
			continue
		}
		for _, m := range section.Models {
			if m.ID == "" {
				continue
			}
			info := ModelInfo{
				ID: m.ID, DisplayName: m.Name, Section: m.Section,
				Disabled: m.Disabled, HardLimit: m.HardLimit,
				InChatSelector: true,
			}
			if m.DisabledReason != nil {
				info.DisabledReason = m.DisabledReason.Type
				if info.DisabledReason != "" {
					info.Disabled = true
				}
			}
			if _, seen := picker[m.ID]; !seen {
				pickerOrder = append(pickerOrder, m.ID)
			}
			picker[m.ID] = info
		}
	}
	var out []ModelInfo
	seen := map[string]bool{}
	for _, m := range boot.Available.Models {
		if m.ModelID == "" || seen[m.ModelID] {
			continue
		}
		seen[m.ModelID] = true
		info := ModelInfo{ID: m.ModelID, MinimumTier: m.MinimumTier}
		if p, ok := picker[m.ModelID]; ok {
			info.DisplayName = p.DisplayName
			info.Section = p.Section
			info.Disabled = p.Disabled
			info.DisabledReason = p.DisabledReason
			info.HardLimit = p.HardLimit
			info.InChatSelector = true
		}
		info.Default = m.ModelID == defaultModel
		out = append(out, info)
	}
	for _, id := range pickerOrder {
		if seen[id] {
			continue
		}
		seen[id] = true
		info := picker[id]
		info.Default = id == defaultModel
		out = append(out, info)
	}
	return out, nil
}

// Bootstrap fetches account email plus the live model catalog from
// the same payload the claude.ai web app loads. Read-only.
func (c *Client) Bootstrap(ctx context.Context, org string) (string, []ModelInfo, error) {
	path := "/edge-api/bootstrap/" + url.PathEscape(org) +
		"/app_start?statsig_hashing_algorithm=djb2&growthbook_format=sdk" +
		"&cache_bust=1&include_system_prompts=false"
	ctx, cancel := nonStreamCtx(ctx)
	defer cancel()
	resp, err := c.do(ctx, "GET", path, "application/json", nil)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		return "", nil, err
	}
	models, err := ParseBootstrapModels(raw)
	if err != nil {
		return "", nil, err
	}
	if len(models) == 0 {
		return "", nil, &Error{Msg: "Claude returned no models in its bootstrap payload."}
	}
	return ParseBootstrapEmail(raw), models, nil
}

// ParseBootstrapEmail extracts account.email_address, normalized.
func ParseBootstrapEmail(data []byte) string {
	var boot bootstrapModels
	if err := json.Unmarshal(data, &boot); err != nil {
		return ""
	}
	return NormalizeEmail(boot.Account.EmailAddress)
}

// Models fetches only the live model catalog. Read-only.
func (c *Client) Models(ctx context.Context, org string) ([]ModelInfo, error) {
	_, models, err := c.Bootstrap(ctx, org)
	return models, err
}

// DisplayNameOrID is a small helper for UIs.
func (m ModelInfo) DisplayNameOrID() string {
	if strings.TrimSpace(m.DisplayName) != "" {
		return m.DisplayName
	}
	return m.ID
}
