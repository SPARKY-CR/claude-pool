// Package term: minimal line editing (arrows, Home/End, history, Tab
// completion) with stdlib only, via Linux termios ioctls.
package term

import (
	"bufio"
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
	os.Stdout.WriteString(prompt)
	var buf []rune
	pos := 0
	histIdx := len(e.History)
	redraw := func() {
		os.Stdout.WriteString("\r\x1b[K" + prompt + string(buf))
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
			seq := make([]byte, 2)
			os.Stdin.Read(seq)
			if seq[0] == '[' {
				switch seq[1] {
				case 'D':
					if pos > 0 {
						pos--
						redraw()
					}
				case 'C':
					if pos < len(buf) {
						pos++
						redraw()
					}
				case 'H':
					pos = 0
					redraw()
				case 'F':
					pos = len(buf)
					redraw()
				case 'A':
					if histIdx > 0 {
						histIdx--
						buf = []rune(e.History[histIdx])
						pos = len(buf)
						redraw()
					}
				case 'B':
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
				case '3':
					tail := make([]byte, 1)
					os.Stdin.Read(tail) // '~'
					if pos < len(buf) {
						buf = append(buf[:pos], buf[pos+1:]...)
						redraw()
					}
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
