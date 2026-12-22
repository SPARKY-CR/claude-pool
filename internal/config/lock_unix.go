//go:build !windows

package config

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// withFileLock runs fn while holding an exclusive flock on lockFile
// (created chmod 600). Separate opens in the same process also block
// each other, which serializes goroutines as well as processes.
// fn must not call Set/Update for the same file (it would deadlock
// until the timeout); use the map handed to Update instead.
func withFileLock(lockFile string, fn func() error) error {
	f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	deadline := time.Now().Add(lockTimeout)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("config is locked by another process")
		}
		time.Sleep(5 * time.Millisecond)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}
