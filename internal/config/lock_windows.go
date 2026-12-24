package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"time"
)

// Windows fallback: exclusive-create spin lock. The lock file
// carries an owner token (pid + random nonce). Release removes
// the file only if it still carries our token, so a holder whose
// lock was taken over can never delete the new holder's lock
// (C-22). While fn runs, a heartbeat refreshes the lock's mtime
// so a slow-but-alive holder is never mistaken for a crashed one;
// only a lock whose heartbeat stopped for lockTimeout is stale.
// Takeover re-reads the file and removes it only if token and
// mtime are unchanged since the staleness check, narrowing the
// two-waiters race to the final remove/create window.
func withFileLock(lockFile string, fn func() error) error {
	token := lockToken()
	deadline := time.Now().Add(lockTimeout)
	for {
		f, err := os.OpenFile(lockFile, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			if _, werr := f.WriteString(token); werr != nil {
				f.Close()
				removeOwnLock(lockFile, token)
				return werr
			}
			f.Close()
			stop := heartbeatLock(lockFile, token)
			defer func() {
				stop()
				removeOwnLock(lockFile, token)
			}()
			return fn()
		}
		if staleLock(lockFile) {
			continue
		}
		if time.Now().After(deadline) {
			return errors.New("config is locked by another process")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func lockToken() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// pid + nanotime still distinguishes processes and
		// successive acquisitions well enough for ownership.
		return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	return strconv.Itoa(os.Getpid()) + "-" + hex.EncodeToString(b[:])
}

// removeOwnLock deletes the lock file only if it still holds our
// token. If another holder took over, their lock stays.
func removeOwnLock(lockFile, token string) {
	if b, err := os.ReadFile(lockFile); err == nil && string(b) == token {
		os.Remove(lockFile)
	}
}

// heartbeatLock refreshes the lock mtime while fn runs, so the
// staleness check only fires for a holder that actually died.
// It stops touching the file if ownership was lost.
func heartbeatLock(lockFile, token string) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(lockTimeout / 3)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-t.C:
				if b, err := os.ReadFile(lockFile); err != nil || string(b) != token {
					return
				}
				os.Chtimes(lockFile, now, now)
			}
		}
	}()
	return func() { close(done) }
}

// staleLock reports whether the lock looks abandoned (no
// heartbeat for lockTimeout) and, if so, removes it — but only
// if token and mtime are still exactly what was observed, so a
// fresh lock created by a racing waiter is not deleted.
func staleLock(lockFile string) bool {
	st, err := os.Stat(lockFile)
	if err != nil || time.Since(st.ModTime()) <= lockTimeout {
		return false
	}
	b, err := os.ReadFile(lockFile)
	if err != nil {
		return false
	}
	st2, err := os.Stat(lockFile)
	if err != nil || !st2.ModTime().Equal(st.ModTime()) {
		return false
	}
	b2, err := os.ReadFile(lockFile)
	if err != nil || string(b2) != string(b) {
		return false
	}
	return os.Remove(lockFile) == nil
}
