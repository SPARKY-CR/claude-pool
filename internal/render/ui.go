package render

import "strings"

// UI helpers shared by setup, chat and serve screens. All output is
// plain ASCII/box-drawing text; color only wraps whole lines, and the
// plain (NO_COLOR / non-tty) form is identical minus escape codes.

func uiWidth(width int) int {
	if width <= 0 {
		width = Width()
	}
	if width > 64 {
		width = 64
	}
	if width < 32 {
		width = 32
	}
	return width
}

func paint(s, code string, color bool) string {
	if !color || code == "" {
		return s
	}
	return code + s + Reset
}

// Banner is the title block: a warm rule, the title, a dim subtitle.
func Banner(title, subtitle string, p Palette, color bool, width int) []string {
	w := uiWidth(width)
	out := []string{
		paint(strings.Repeat("─", w), p.Claude, color),
		paint("  "+title, p.Head, color),
	}
	if subtitle != "" {
		for _, l := range Wrap(subtitle, w-2) {
			out = append(out, paint("  "+l, p.Dim, color))
		}
	}
	out = append(out, paint(strings.Repeat("─", w), p.Claude, color))
	return out
}

// Step is a numbered setup step heading.
func Step(n int, text string, p Palette, color bool) string {
	return paint("  ["+itoa(n)+"/3] "+text, p.Head, color)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}

// Hint is a dim indented helper line, wrapped to width.
func Hint(text string, p Palette, color bool, width int) []string {
	w := uiWidth(width)
	var out []string
	for _, l := range Wrap(text, w-5) {
		out = append(out, paint("     "+l, p.Dim, color))
	}
	return out
}

// OK / Bad are one-line result markers (text glyphs, no emoji).
func OK(text string, p Palette, color bool) string {
	return paint("  ✓ "+text, p.Code, color)
}
func Bad(text string, p Palette, color bool, width int) []string {
	w := uiWidth(width)
	parts := Wrap(text, w-4)
	out := []string{paint("  ✗ "+parts[0], p.You, color)}
	for _, l := range parts[1:] {
		out = append(out, paint("    "+l, p.You, color))
	}
	return out
}

// Panel renders label/value rows as a tidy box fitted to width.
func Panel(rows [][2]string, p Palette, color bool, width int) []string {
	w := uiWidth(width)
	labelW := 0
	for _, r := range rows {
		if len([]rune(r[0])) > labelW {
			labelW = len([]rune(r[0]))
		}
	}
	inner := w - 4 // border + spaces
	valW := inner - labelW - 2
	if valW < 8 {
		valW = 8
		labelW = inner - valW - 2
	}
	fit := func(s string, n int) string {
		r := []rune(s)
		if len(r) > n {
			if n > 1 {
				return string(r[:n-1]) + "…"
			}
			return string(r[:n])
		}
		return s + strings.Repeat(" ", n-len(r))
	}
	border := func(l, r string) string {
		return paint(l+strings.Repeat("─", w-2)+r, p.Claude, color)
	}
	out := []string{border("┌", "┐")}
	for _, r := range rows {
		line := "│ " + fit(r[0], labelW) + "  " + fit(r[1], valW) + " │"
		out = append(out, paint(line, p.Dim, color))
	}
	out = append(out, border("└", "┘"))
	return out
}

// MaskSecret shows only a hint of a secret: first 4 chars + length.
func MaskSecret(s string) string {
	if len(s) <= 4 {
		return "••••"
	}
	return s[:4] + "•••• (" + itoa(len(s)) + " chars)"
}
