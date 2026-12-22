package transport

import "testing"

const bootstrapFixture = `{
  "claude_ai_available_models": {"models": [
    {"model_id": "claude-opus-9-9", "minimum_tier": "pro"},
    {"model_id": "claude-sonnet-9-9", "minimum_tier": "free"},
    {"model_id": "claude-sonnet-9-9", "minimum_tier": "free"},
    {"model_id": "claude-old-1", "minimum_tier": "free"}
  ]},
  "model_selector_config": [
    {"id": "code", "models": [{"id": "claude-code-only", "name": "Code Only"}]},
    {"id": "chat", "models": [
      {"id": "claude-opus-9-9", "name": "Opus 9.9", "section": "main",
       "disabled": true, "disabled_reason": {"type": "upgrade_required"},
       "hard_limit": 950000},
      {"id": "claude-sonnet-9-9", "name": "Sonnet 9.9", "section": "main",
       "hard_limit": 950000},
      {"id": "claude-picker-only", "name": "Picker Only", "section": "overflow"}
    ]}
  ],
  "model_selector_state": [
    {"id": "code", "model": "claude-code-only"},
    {"id": "chat", "model": "claude-sonnet-9-9"}
  ]
}`

func TestParseBootstrapModels(t *testing.T) {
	models, err := ParseBootstrapModels([]byte(bootstrapFixture))
	if err != nil {
		t.Fatal(err)
	}
	// Catalog order, deduped, picker-only appended, code-only excluded.
	want := []string{"claude-opus-9-9", "claude-sonnet-9-9", "claude-old-1", "claude-picker-only"}
	if len(models) != len(want) {
		t.Fatalf("got %+v", models)
	}
	for i, id := range want {
		if models[i].ID != id {
			t.Fatalf("model %d = %s, want %s", i, models[i].ID, id)
		}
	}
	opus, sonnet, old := models[0], models[1], models[2]
	if opus.DisplayName != "Opus 9.9" || opus.MinimumTier != "pro" ||
		!opus.Disabled || opus.DisabledReason != "upgrade_required" ||
		opus.Available() || opus.HardLimit != 950000 {
		t.Fatalf("opus: %+v", opus)
	}
	if !sonnet.Available() || !sonnet.Default || sonnet.MinimumTier != "free" {
		t.Fatalf("sonnet: %+v", sonnet)
	}
	if old.InChatSelector || old.Available() {
		t.Fatalf("old should not be chat-selectable: %+v", old)
	}
}
