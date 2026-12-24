package session

// Regression test converted from the 2026-12-24 audit bug test
// (C-17): assertion inverted, PASS means fixed behaviour.

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// C-17: Recap truncation must not cut mid-rune; non-ASCII (e.g.
// Persian) recaps stay valid UTF-8.
func TestRegressionRecapTruncationKeepsUTF8(t *testing.T) {
	tr := &Transcript{Pairs: []Pair{{User: "x", Reply: strings.Repeat("س", 4000)}}}
	r := tr.Recap()
	if !utf8.ValidString(r) {
		t.Fatal("recap contains invalid UTF-8 after truncation")
	}
	if !strings.Contains(r, "earlier messages truncated") {
		t.Fatal("control: recap should have been truncated")
	}
}
