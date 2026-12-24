package render

import (
	"os"
	"regexp"
	"strconv"
	"strings"
)

type Palette struct{ You, Claude, Head, Code, Dim, Bubble, Bar string }

var Styles = map[string]Palette{
	"warm":    {"\x1b[38;5;173m", "\x1b[38;5;180m", "\x1b[1;38;5;173m", "\x1b[38;5;114m", "\x1b[2m", "\x1b[48;5;237m", "\x1b[48;5;236m"},
	"pro":     {"\x1b[1;36m", "\x1b[1;32m", "\x1b[1;35m", "\x1b[32m", "\x1b[2m", "\x1b[48;5;24m", "\x1b[48;5;236m"},
	"full":    {"\x1b[1;34m", "\x1b[1;32m", "\x1b[1;36m", "\x1b[33m", "\x1b[2m", "\x1b[48;5;24m", "\x1b[48;5;236m"},
	"bubbles": {"\x1b[1;37m", "\x1b[1;36m", "\x1b[1;35m", "\x1b[32m", "\x1b[2m", "\x1b[48;5;25m", "\x1b[48;5;236m"},
}
var Themes = map[string]Palette{
	"dark":  {"\x1b[1;36m", "\x1b[1;33m", "\x1b[1;35m", "\x1b[32m", "\x1b[2m", "", ""},
	"light": {"\x1b[34m", "\x1b[35m", "\x1b[1;34m", "\x1b[36m", "\x1b[2m", "", ""},
	"ocean": {"\x1b[36m", "\x1b[32m", "\x1b[1;36m", "\x1b[33m", "\x1b[2m", "", ""},
	"off":   {},
}

// PaletteFor is the one palette every screen uses (chat, setup,
// serve, accounts, limits): the configured style, warm by default,
// so colors never differ between screens.
func PaletteFor(style string, color bool) Palette {
	if !color {
		return Palette{}
	}
	if p, ok := Styles[style]; ok {
		return p
	}
	return Styles["warm"]
}

const Reset = "\x1b[0m"
const Bold = "\x1b[1m"

// Width is the usable terminal width: an explicit $COLUMNS wins,
// then the real terminal size via ioctl, then 80. Before, only
// $COLUMNS was read, so the wide layout was almost never used
// (C-35).
func Width() int {
	if v := os.Getenv("COLUMNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 10 {
			return n
		}
	}
	if n := terminalWidth(); n > 10 {
		return n
	}
	return 80
}

func Wrap(text string, width int) []string {
	if width < 10 {
		width = 10
	}
	var out []string
	for _, para := range strings.Split(text, "\n") {
		if len([]rune(para)) <= width {
			out = append(out, para)
			continue
		}
		line := ""
		for _, w := range strings.Fields(para) {
			if line == "" {
				line = w
			} else if len([]rune(line))+1+len([]rune(w)) <= width {
				line += " " + w
			} else {
				out = append(out, line)
				line = w
			}
			for len([]rune(line)) > width {
				r := []rune(line)
				out = append(out, string(r[:width]))
				line = string(r[width:])
			}
		}
		out = append(out, line)
	}
	return out
}

var (
	linkRe = regexp.MustCompile(`\[([^\]]+)\]\(([^)]+)\)`)
	boldRe = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	itRe   = regexp.MustCompile(`\*([^*]+)\*`)
	codeRe = regexp.MustCompile("`([^`]+)`")
)

func Inline(text string, p Palette, color bool) string {
	text = linkRe.ReplaceAllString(text, "$1 ($2)")
	if color {
		text = boldRe.ReplaceAllString(text, Bold+"$1"+Reset)
		text = codeRe.ReplaceAllString(text, p.Code+"$1"+Reset)
	} else {
		text = boldRe.ReplaceAllString(text, "$1")
		text = codeRe.ReplaceAllString(text, "$1")
	}
	return itRe.ReplaceAllString(text, "$1")
}

var kwRe = regexp.MustCompile(`\b(func|def|class|return|if|else|for|while|import|from|package|var|let|const|int|string|void|public|static|new|struct|type|go|defer|range|in|of|print|printf|echo|then|fi|do|done)\b`)
var strRe = regexp.MustCompile(`"[^"]*"|'[^']*'`)
var numRe = regexp.MustCompile(`\b\d+(\.\d+)?\b`)

func Highlight(line string, p Palette, color bool) string {
	if !color {
		return line
	}
	// strings first via placeholder-free simple pass: color whole tokens
	line = strRe.ReplaceAllString(line, "\x1b[38;5;114m$0"+Reset)
	line = kwRe.ReplaceAllString(line, "\x1b[38;5;176m$0"+Reset)
	line = numRe.ReplaceAllString(line, "\x1b[38;5;215m$0"+Reset)
	return line
}

func IsTableRow(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "|") && strings.HasSuffix(t, "|") && strings.Count(t, "|") >= 2
}
func IsTableSep(line string) bool {
	if !IsTableRow(line) {
		return false
	}
	for _, c := range strings.TrimSpace(line) {
		if c != '|' && c != '-' && c != ':' && c != ' ' {
			return false
		}
	}
	return strings.Contains(line, "-")
}
func splitRow(line string) []string {
	t := strings.Trim(strings.TrimSpace(line), "|")
	parts := strings.Split(t, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// Table renders markdown rows as a box table fitted to width.
func Table(rows []string, width int) []string {
	var cells [][]string
	cols := 0
	for _, r := range rows {
		if IsTableSep(r) {
			continue
		}
		c := splitRow(r)
		cells = append(cells, c)
		if len(c) > cols {
			cols = len(c)
		}
	}
	if len(cells) == 0 || cols == 0 {
		return nil
	}
	widths := make([]int, cols)
	for _, c := range cells {
		for i := 0; i < cols && i < len(c); i++ {
			if len([]rune(c[i])) > widths[i] {
				widths[i] = len([]rune(c[i]))
			}
		}
	}
	// shrink to fit
	total := 1
	for _, w := range widths {
		total += w + 3
	}
	for total > width {
		big := 0
		for i, w := range widths {
			if w > widths[big] {
				big = i
			}
		}
		if widths[big] <= 3 {
			break
		}
		widths[big]--
		total--
	}
	border := func(l, m, r string) string {
		var sb strings.Builder
		sb.WriteString(l)
		for i, w := range widths {
			sb.WriteString(strings.Repeat("─", w+2))
			if i < cols-1 {
				sb.WriteString(m)
			}
		}
		sb.WriteString(r)
		return sb.String()
	}
	fit := func(s string, w int) string {
		r := []rune(s)
		if len(r) > w {
			if w > 1 {
				return string(r[:w-1]) + "…"
			}
			return string(r[:w])
		}
		return s + strings.Repeat(" ", w-len(r))
	}
	out := []string{border("┌", "┬", "┐")}
	for ri, c := range cells {
		var sb strings.Builder
		sb.WriteString("│")
		for i := 0; i < cols; i++ {
			v := ""
			if i < len(c) {
				v = c[i]
			}
			sb.WriteString(" " + fit(v, widths[i]) + " │")
		}
		out = append(out, sb.String())
		if ri == 0 && len(cells) > 1 {
			out = append(out, border("├", "┼", "┤"))
		}
	}
	out = append(out, border("└", "┴", "┘"))
	return out
}

// Markdown renders a full reply (non-streaming / expand).
func Markdown(text string, p Palette, color bool, width int) string {
	var out []string
	lines := strings.Split(text, "\n")
	i := 0
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			i++
			var code []string
			for i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```") {
				code = append(code, lines[i])
				i++
			}
			i++
			for _, c := range code {
				out = append(out, "  "+Highlight(c, p, color))
			}
			continue
		}
		if IsTableRow(line) {
			var rows []string
			for i < len(lines) && IsTableRow(lines[i]) {
				rows = append(rows, lines[i])
				i++
			}
			out = append(out, Table(rows, width)...)
			continue
		}
		out = append(out, Line(line, p, color, width)...)
		i++
	}
	return strings.Join(out, "\n")
}

func Line(line string, p Palette, color bool, width int) []string {
	t := strings.TrimSpace(line)
	if strings.HasPrefix(t, "#") {
		h := strings.TrimSpace(strings.TrimLeft(t, "#"))
		if color {
			return []string{p.Head + h + Reset}
		}
		return []string{h}
	}
	if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
		return Wrap("• "+Inline(t[2:], p, color), width)
	}
	if strings.HasPrefix(t, "> ") {
		return Wrap("│ "+Inline(t[2:], p, color), width)
	}
	return Wrap(Inline(line, p, color), width)
}
