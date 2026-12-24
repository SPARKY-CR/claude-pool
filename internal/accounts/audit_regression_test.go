package accounts

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Stored health reasons never carry terminal escapes and are
// truncated on a rune boundary (Persian text stays valid UTF-8).
func TestMarkHealthSanitizesAndTruncatesOnRune(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	reason := "boom\x1b[31m " + strings.Repeat("سلام", 80)
	MarkHealth("main", HealthNetwork, reason, "model\x1b[2J", time.Now())
	st := HealthOf("main")
	if strings.Contains(st.Reason, "\x1b") || strings.Contains(st.DefaultModel, "\x1b") {
		t.Fatalf("escape stored: %q %q", st.Reason, st.DefaultModel)
	}
	if !utf8.ValidString(st.Reason) || len(st.Reason) > 160 {
		t.Fatalf("reason truncated mid-rune or too long: %d bytes", len(st.Reason))
	}
}
