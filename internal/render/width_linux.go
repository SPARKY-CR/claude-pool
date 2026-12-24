//go:build linux || android

package render

import (
	"os"
	"syscall"
	"unsafe"
)

// terminalWidth asks the kernel for the terminal size
// (TIOCGWINSZ) instead of relying on $COLUMNS, which most shells
// do not export (C-35). 0 means "not a terminal / unknown".
func terminalWidth() int {
	type winsize struct {
		rows, cols, xpix, ypix uint16
	}
	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		var ws winsize
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(),
			uintptr(0x5413), uintptr(unsafe.Pointer(&ws)))
		if errno == 0 && ws.cols > 10 {
			return int(ws.cols)
		}
	}
	return 0
}
