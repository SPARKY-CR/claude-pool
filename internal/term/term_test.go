package term

import (
	"strings"
	"testing"
)

// C-15: a bracketed multi-line paste is read as one block, so it
// becomes one message instead of one request per line.
func TestReadBracketedPasteMultiline(t *testing.T) {
	in := "line one\r\nline two\nسلام\rline four\x1b[201~trailing"
	got, err := readBracketedPaste(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := "line one\nline two\nسلام\nline four"
	if got != want {
		t.Fatalf("paste = %q, want %q", got, want)
	}
}

// Escape sequences and control bytes inside a paste are dropped,
// so pasted content cannot inject terminal controls; the
// terminator is still recognized after them.
func TestReadBracketedPasteStripsEscapes(t *testing.T) {
	in := "a\x1b[31mred\x1b[0m\x07b\tc\x1b[201~"
	got, err := readBracketedPaste(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if got != "aredb\tc" {
		t.Fatalf("paste = %q", got)
	}
}

// An unterminated paste (terminal died mid-paste) returns what
// arrived plus the error instead of hanging or discarding.
func TestReadBracketedPasteUnterminated(t *testing.T) {
	got, err := readBracketedPaste(strings.NewReader("partial\npaste"))
	if err == nil {
		t.Fatal("want error for unterminated paste")
	}
	if got != "partial\npaste" {
		t.Fatalf("paste = %q", got)
	}
}

func TestReadEscape(t *testing.T) {
	for in, want := range map[string]struct {
		params string
		final  byte
	}{
		"[200~": {"200", '~'},
		"[201~": {"201", '~'},
		"[A":    {"", 'A'},
		"[1;5D": {"1;5", 'D'},
		"[3~":   {"3", '~'},
		"OA":    {"", 'A'},
	} {
		params, final, err := readEscape(strings.NewReader(in))
		if err != nil || params != want.params || final != want.final {
			t.Fatalf("readEscape(%q) = %q,%c,%v want %q,%c", in, params, final, err, want.params, want.final)
		}
	}
}

func TestInsertPasteAndDisplay(t *testing.T) {
	buf, pos := insertPaste([]rune("say:  end"), 5, "one\ntwo")
	if string(buf) != "say: one\ntwo end" || pos != 12 {
		t.Fatalf("buf=%q pos=%d", string(buf), pos)
	}
	if d := displayLine(buf); strings.Contains(d, "\n") || !strings.Contains(d, "↵") {
		t.Fatalf("display must stay one line: %q", d)
	}
	// Control: single-line text displays unchanged.
	if displayLine([]rune("hello")) != "hello" {
		t.Fatal("plain line changed")
	}
}
