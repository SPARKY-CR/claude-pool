package accounts

import (
	"io"
	"os"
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

// C-21: clearing an expired limit must not erase a fresh mark
// written after the expired one was observed.
func TestClearLimitedIfKeepsFreshMark(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := int64(2_000_000_000)
	MarkLimitedWithSource("main", now-100, "usage")  // expired, observed by Pick
	MarkLimitedWithSource("main", now+3600, "usage") // fresh mark from another process
	clearLimitedIf("main", now-100, now)
	if got := LimitedUntil("main"); got != now+3600 {
		t.Fatalf("fresh limited mark erased: until=%d", got)
	}
	// Control: the exact observed expired mark is cleared.
	MarkLimitedWithSource("main", now-100, "usage")
	clearLimitedIf("main", now-100, now)
	if got := LimitedUntil("main"); got != 0 {
		t.Fatalf("expired mark not cleared: until=%d", got)
	}
	// A not-yet-expired mark is never cleared by this path.
	MarkLimitedWithSource("main", now+60, "usage")
	clearLimitedIf("main", now+60, now)
	if got := LimitedUntil("main"); got != now+60 {
		t.Fatalf("active mark cleared: until=%d", got)
	}
}

// C-24: a failed config write is reported on stderr instead of
// being silently lost.
func TestMarkLimitedReportsSaveFailure(t *testing.T) {
	home := t.TempDir()
	// HOME under a regular file: every config write fails.
	blocker := home + "/blocker"
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", blocker+"/sub")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	MarkLimitedWithSource("main", 2_000_000_000, "usage")
	w.Close()
	os.Stderr = old
	out, _ := io.ReadAll(r)
	if !strings.Contains(string(out), "could not save limited mark") {
		t.Fatalf("save failure not reported: %q", string(out))
	}
}
