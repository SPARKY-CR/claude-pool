package config

import (
	"errors"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// Windows: real LockFileEx exclusive lock (C-22), held on an open
// handle for the whole critical section; the OS releases it if
// the holder dies, so no stale-takeover race exists.
var (
	kernel32       = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx = kernel32.NewProc("LockFileEx")
	procUnlockFile = kernel32.NewProc("UnlockFileEx")
)

type overlapped struct {
	Internal, InternalHigh uintptr
	Offset, OffsetHigh     uint32
	HEvent                 uintptr
}

func withFileLock(lockFile string, fn func() error) error {
	f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	deadline := time.Now().Add(lockTimeout)
	for {
		var ov overlapped
		// LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY = 0x2|0x1
		r, _, _ := procLockFileEx.Call(f.Fd(), 0x3, 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
		if r != 0 {
			defer func() {
				var ov2 overlapped
				procUnlockFile.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ov2)))
			}()
			return fn()
		}
		if time.Now().After(deadline) {
			return errors.New("config is locked by another process")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
