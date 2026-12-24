// Package term: minimal line editing (arrows, Home/End, history, Tab
// completion) with stdlib only, via Linux termios ioctls.
package term

import (
	"bufio"
	"io"
	"os"
	"strings"
)

var sharedReader *bufio.Reader

// SharedReader is the one buffered stdin reader, so hidden and visible
// prompts never swallow each other's piped input.
func SharedReader() *bufio.Reader {
	if sharedReader == nil {
		sharedReader = bufio.NewReader(os.Stdin)
	}
	return sharedReader
}

// ReadHidden reads a line with echo off (setup cookie paste).
func ReadHidden(prompt string) string {
	os.Stdout.WriteString(prompt)
	if restoreEcho, ok := echoOff(os.Stdin); ok {
		defer restoreEcho()
	}
	line, _ := SharedReader().ReadString('\n')
	os.Stdout.WriteString("\n")
	return strings.TrimRight(line, "\r\n")
}

// ReadHiddenFrom reads a hidden line from a specific terminal (e.g.
// /dev/tty when stdin carries piped/pasted data).
func ReadHiddenFrom(f *os.File, prompt string) string {
	f.WriteString(prompt)
	if restoreEcho, ok := echoOff(f); ok {
		defer restoreEcho()
	}
	line, _ := bufio.NewReader(f).ReadString('\n')
	f.WriteString("\n")
	return strings.TrimRight(line, "\r\n")
}

// ReadLineFrom reads one visible line from a specific terminal.
func ReadLineFrom(f *os.File, prompt string) string {
	f.WriteString(prompt)
	line, _ := bufio.NewReader(f).ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

type Editor struct {
	History  []string
	Complete func(prefix string) []string
	reader   *bufio.Reader
}

func (e *Editor) ReadLine(prompt string) (string, error) {
	if !IsTTY(os.Stdin) {
		if e.reader == nil {
			e.reader = SharedReader()
		}
		os.Stdout.WriteString(prompt)
		line, err := e.reader.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err
	}
	old, ok := makeRaw(os.Stdin)
	if !ok {
		if e.reader == nil {
			e.reader = SharedReader()
		}
		os.Stdout.WriteString(prompt)
		line, err := e.reader.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err
	}
	defer restore(os.Stdin, old)
	// Bracketed paste: the terminal wraps pasted text in
	// ESC[200~ ... ESC[201~, so a multi-line paste lands in the
	// buffer as ONE message instead of firing one request per
	// line (C-15). Disabled again on the way out.
	os.Stdout.WriteString("\x1b[?2004h")
	defer os.Stdout.WriteString("\x1b[?2004l")
	os.Stdout.WriteString(prompt)
	var buf []rune
	pos := 0
	histIdx := len(e.History)
	redraw := func() {
		os.Stdout.WriteString("\r\x1b[K" + prompt + displayLine(buf))
		if back := len(buf) - pos; back > 0 {
			os.Stdout.WriteString("\x1b[" + itoa(back) + "D")
		}
	}
	one := make([]byte, 1)
	for {
		n, err := os.Stdin.Read(one)
		if err != nil || n == 0 {
			os.Stdout.WriteString("\n")
			return string(buf), err
		}
		b := one[0]
		switch {
		case b == '\r' || b == '\n':
			os.Stdout.WriteString("\n")
			line := string(buf)
			if strings.TrimSpace(line) != "" {
				e.History = append(e.History, line)
			}
			return line, nil
		case b == 3: // Ctrl+C
			os.Stdout.WriteString("^C\n")
			return "", ErrInterrupt
		case b == 4: // Ctrl+D
			if len(buf) == 0 {
				os.Stdout.WriteString("\n")
				return "", ErrEOF
			}
		case b == 1: // Ctrl+A
			pos = 0
			redraw()
		case b == 5: // Ctrl+E
			pos = len(buf)
			redraw()
		case b == 21: // Ctrl+U
			buf, pos = nil, 0
			redraw()
		case b == 11: // Ctrl+K
			buf = buf[:pos]
			redraw()
		case b == '\t':
			if e.Complete != nil {
				line := string(buf)
				matches := e.Complete(line)
				if len(matches) == 1 {
					buf = []rune(matches[0] + " ")
					pos = len(buf)
					redraw()
				} else if len(matches) > 1 {
					os.Stdout.WriteString("\n" + strings.Join(matches, "  ") + "\n")
					redraw()
				}
			}
		case b == 127 || b == 8:
			if pos > 0 {
				buf = append(buf[:pos-1], buf[pos:]...)
				pos--
				redraw()
			}
		case b == 27:
			params, final, err := readEscape(os.Stdin)
			if err != nil {
				os.Stdout.WriteString("\n")
				return string(buf), err
			}
			switch {
			case final == '~' && params == "200": // bracketed paste start
				text, err := readBracketedPaste(os.Stdin)
				buf, pos = insertPaste(buf, pos, text)
				redraw()
				if err != nil {
					os.Stdout.WriteString("\n")
					return string(buf), err
				}
			case final == '~' && params == "3": // Delete
				if pos < len(buf) {
					buf = append(buf[:pos], buf[pos+1:]...)
					redraw()
				}
			case final == '~' && (params == "1" || params == "7"): // Home
				pos = 0
				redraw()
			case final == '~' && (params == "4" || params == "8"): // End
				pos = len(buf)
				redraw()
			case final == 'D':
				if pos > 0 {
					pos--
					redraw()
				}
			case final == 'C':
				if pos < len(buf) {
					pos++
					redraw()
				}
			case final == 'H':
				pos = 0
				redraw()
			case final == 'F':
				pos = len(buf)
				redraw()
			case final == 'A':
				if histIdx > 0 {
					histIdx--
					buf = []rune(e.History[histIdx])
					pos = len(buf)
					redraw()
				}
			case final == 'B':
				if histIdx < len(e.History) {
					histIdx++
					if histIdx == len(e.History) {
						buf = nil
					} else {
						buf = []rune(e.History[histIdx])
					}
					pos = len(buf)
					redraw()
				}
			}
		case b >= 32:
			// collect UTF-8 continuation
			bs := []byte{b}
			for b >= 0xC0 && len(bs) < 4 {
				nb := make([]byte, 1)
				if _, err := os.Stdin.Read(nb); err != nil {
					break
				}
				bs = append(bs, nb[0])
				if nb[0]&0xC0 != 0x80 {
					break
				}
				// stop when sequence complete
				if (bs[0]&0xE0) == 0xC0 && len(bs) == 2 {
					break
				}
				if (bs[0]&0xF0) == 0xE0 && len(bs) == 3 {
					break
				}
				if (bs[0]&0xF8) == 0xF0 && len(bs) == 4 {
					break
				}
			}
			for _, r := range string(bs) {
				buf = append(buf[:pos], append([]rune{r}, buf[pos:]...)...)
				pos++
			}
			redraw()
		}
	}
}

// displayLine renders the edit buffer on one terminal line:
// newlines from a multi-line paste show as a return mark, while
// the buffer itself keeps the real newline for the message.
func displayLine(buf []rune) string {
	return strings.ReplaceAll(string(buf), "\n", "↵")
}

// insertPaste inserts pasted text at pos and returns the new
// buffer and cursor position (after the pasted text).
func insertPaste(buf []rune, pos int, text string) ([]rune, int) {
	r := []rune(text)
	out := make([]rune, 0, len(buf)+len(r))
	out = append(out, buf[:pos]...)
	out = append(out, r...)
	out = append(out, buf[pos:]...)
	return out, pos + len(r)
}

// readEscape reads one escape sequence after the ESC byte:
// CSI (ESC [ params final), SS3 (ESC O final), or a lone
// Alt+key byte. It returns the parameter bytes and final byte.
func readEscape(r io.Reader) (string, byte, error) {
	one := make([]byte, 1)
	if _, err := io.ReadFull(r, one); err != nil {
		return "", 0, err
	}
	switch one[0] {
	case '[':
		var params []byte
		for {
			if _, err := io.ReadFull(r, one); err != nil {
				return "", 0, err
			}
			if one[0] >= 0x40 && one[0] <= 0x7e {
				return string(params), one[0], nil
			}
			params = append(params, one[0])
			if len(params) > 16 {
				return string(params), 0, nil // malformed; ignore
			}
		}
	case 'O':
		if _, err := io.ReadFull(r, one); err != nil {
			return "", 0, err
		}
		return "", one[0], nil
	default:
		return "", one[0], nil
	}
}

// maxPasteBytes caps one bracketed paste; anything beyond is
// consumed and discarded so the terminator is still found.
const maxPasteBytes = 1 << 20

// readBracketedPaste reads until the ESC[201~ terminator and
// returns the pasted text with CRLF/CR normalized to \n.
// Escape sequences and other control bytes inside the paste are
// dropped, so pasted content cannot inject terminal controls;
// tab and newline are kept.
func readBracketedPaste(r io.Reader) (string, error) {
	var out []byte
	one := make([]byte, 1)
	pending := -1 // one replayed byte, or -1
	next := func() (byte, error) {
		if pending >= 0 {
			b := byte(pending)
			pending = -1
			return b, nil
		}
		if _, err := io.ReadFull(r, one); err != nil {
			return 0, err
		}
		return one[0], nil
	}
	for {
		b, err := next()
		if err != nil {
			return string(out), err
		}
		switch {
		case b == 27:
			params, final, err := readEscape(r)
			if err != nil {
				return string(out), err
			}
			if final == '~' && params == "201" {
				return string(out), nil
			}
			// Any other sequence inside a paste is dropped.
		case b == '\r':
			// CRLF and lone CR both become one newline.
			if len(out) < maxPasteBytes {
				out = append(out, '\n')
			}
			nb, err := next()
			if err != nil {
				return string(out), err
			}
			if nb != '\n' {
				pending = int(nb)
			}
		case b == '\n' || b == '\t' || b >= 32 && b != 127:
			if len(out) < maxPasteBytes {
				out = append(out, b)
			}
		default:
			// Other control bytes are dropped.
		}
	}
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

type termError string

func (e termError) Error() string { return string(e) }

const ErrInterrupt = termError("interrupt")
const ErrEOF = termError("eof")
