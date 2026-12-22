package accounts

import (
	"testing"
	"time"

	"claude/internal/config"
)

// Guessed marks are short and labeled; sources and timestamps are
// recorded; clearing removes all metadata.
func TestLimitedMarkMetadata(t *testing.T) {
	setupHome(t, "a", "b")
	before := time.Now().Unix()
	MarkLimited("a", 0) // unknown reset: guessed
	mark := MarkOf("a")
	if mark.Source != "guessed" {
		t.Fatalf("source = %q, want guessed", mark.Source)
	}
	if mark.Until < before+240 || mark.Until > before+360 {
		t.Fatalf("guessed mark lasts %ds, want about 300", mark.Until-before)
	}
	if mark.MarkedAt < before || mark.MarkedAt > before+5 {
		t.Fatalf("marked_at = %d", mark.MarkedAt)
	}

	reset := time.Now().Add(2 * time.Hour).Unix()
	MarkLimitedWithSource("b", reset, "usage")
	mark = MarkOf("b")
	if mark.Source != "usage" || mark.Until != reset {
		t.Fatalf("usage mark: %+v", mark)
	}

	ClearLimited("a")
	if LimitedUntil("a") != 0 || config.Get("limited_source_a") != "" ||
		config.Get("limited_marked_at_a") != "" {
		t.Fatal("clear left metadata behind")
	}
	if MarkOf("a").Source != "" {
		t.Fatal("cleared mark still has a source")
	}

	// A legacy mark without metadata reads as unknown source.
	config.Set("limited_until_a", "9999999999")
	if MarkOf("a").Source != "unknown" {
		t.Fatalf("legacy source = %q", MarkOf("a").Source)
	}
}
