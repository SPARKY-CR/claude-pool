package render

import (
	"strings"
	"testing"
)

func TestUINarrowWidth(t *testing.T) {
	p := Styles["warm"]
	var lines []string
	lines = append(lines, Banner("Claude setup", "Connect your Claude account. The cookie stays on this device.", p, false, 44)...)
	lines = append(lines, Hint("Format: socks5h://host:port or http://user:pass@host:port", p, false, 44)...)
	lines = append(lines, Panel([][2]string{
		{"Account", "test"},
		{"Proxy", "socks5h://127.0.0.1:1080"},
		{"Chat", "claude --account test"},
	}, p, false, 44)...)
	for _, l := range lines {
		if len([]rune(l)) > 44 {
			t.Fatalf("line wider than 44: %q (%d)", l, len([]rune(l)))
		}
		if strings.Contains(l, "\x1b[") {
			t.Fatalf("plain mode leaked color: %q", l)
		}
	}
}

func TestMaskSecret(t *testing.T) {
	got := MaskSecret("sk-ant-fake-key-value")
	if strings.Contains(got, "fake") || !strings.HasPrefix(got, "sk-a") {
		t.Fatalf("bad mask: %s", got)
	}
}

func TestPaletteForShared(t *testing.T) {
	if PaletteFor("full", true) != Styles["full"] {
		t.Fatal("configured style must win on every screen")
	}
	if PaletteFor("bogus", true) != Styles["warm"] {
		t.Fatal("unknown style must fall back to warm")
	}
	if PaletteFor("full", false) != (Palette{}) {
		t.Fatal("no color means empty palette")
	}
}
