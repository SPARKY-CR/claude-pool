//go:build linux || android

package term

import (
	"os"
	"syscall"
	"unsafe"
)

type termios struct {
	Iflag, Oflag, Cflag, Lflag uint32
	Line                       byte
	Cc                         [32]byte
	Ispeed, Ospeed             uint32
}

const (
	tcgets = 0x5401
	tcsets = 0x5402
	icanon = 0x0002
	echo   = 0x0008
)

func ioctl(fd uintptr, req uintptr, t *termios) bool {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(unsafe.Pointer(t)))
	return errno == 0
}
func IsTTY(f *os.File) bool {
	var t termios
	return ioctl(f.Fd(), tcgets, &t)
}
func makeRaw(f *os.File) (*termios, bool) {
	var old termios
	if !ioctl(f.Fd(), tcgets, &old) {
		return nil, false
	}
	raw := old
	raw.Lflag &^= icanon | echo
	raw.Cc[6] = 1 // VMIN
	raw.Cc[5] = 0 // VTIME
	if !ioctl(f.Fd(), tcsets, &raw) {
		return nil, false
	}
	return &old, true
}
func restore(f *os.File, old *termios) {
	if old != nil {
		ioctl(f.Fd(), tcsets, old)
	}
}

func echoOff(f *os.File) (func(), bool) {
	var old termios
	if !ioctl(f.Fd(), tcgets, &old) {
		return nil, false
	}
	noecho := old
	noecho.Lflag &^= echo
	ioctl(f.Fd(), tcsets, &noecho)
	return func() { ioctl(f.Fd(), tcsets, &old) }, true
}
