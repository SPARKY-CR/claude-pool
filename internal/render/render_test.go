package render

import (
	"strings"
	"testing"
)

func TestTableNarrow(t *testing.T) {
	rows := []string{"| Name | Description |", "|---|---|", "| alpha | a very long description here |"}
	out := Table(rows, 44)
	for _, l := range out {
		if len([]rune(l)) > 44 {
			t.Fatalf("table too wide: %q", l)
		}
	}
	if !strings.Contains(strings.Join(out, "\n"), "alpha") {
		t.Fatal("table content lost")
	}
}

func TestMarkdown(t *testing.T) {
	out := Markdown("# Title\n\n- **bold** item\n\n```go\nfunc main() {}\n```", Palette{}, false, 44)
	for _, want := range []string{"Title", "• bold item", "func main()"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %q", want, out)
		}
	}
	for _, l := range Wrap(strings.Repeat("word ", 30), 44) {
		if len([]rune(l)) > 44 {
			t.Fatalf("wrap too wide: %q", l)
		}
	}
}
