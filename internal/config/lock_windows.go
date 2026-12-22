package config

import (
	"errors"
	"os"
	"time"
)

// Windows fallback: exclusive-create spin lock. The lock file is
// removed on release; a crashed holder leaves it behind, so a lock
// older than the timeout is treated as stale and taken over.
func withFileLock(lockFile string, fn func() error) error {
	deadline := time.Now().Add(lockTimeout)
	for {
		f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			defer func() { f.Close(); os.Remove(lockFile) }()
			return fn()
		}
		if st, serr := os.Stat(lockFile); serr == nil && time.Since(st.ModTime()) > lockTimeout {
			os.Remove(lockFile)
			continue
		}
		if time.Now().After(deadline) {
			return errors.New("config is locked by another process")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
