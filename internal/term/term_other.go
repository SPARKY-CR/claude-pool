//go:build !linux && !android

package term

import "os"

// Non-Linux fallback (Windows/macOS): plain line reading. The
// gateway and one-shot modes are unaffected; interactive editing
// falls back to the terminal's own line discipline.
type termios struct{}

func IsTTY(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}
func makeRaw(f *os.File) (*termios, bool) { return nil, false }
func restore(f *os.File, old *termios)    {}
func echoOff(f *os.File) (func(), bool)   { return nil, false }
