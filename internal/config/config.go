// Package config stores settings in ~/.claude_cli.conf (key=value
// lines, chmod 600). Writes are atomic (tmp file + rename) and the
// read-modify-write cycle is serialized across processes with an
// flock on ~/.claude_cli.conf.lock, so a CLI command and the gateway
// running at the same time cannot lose each other's settings. The
// lock is released by the kernel when a process dies, so a crashed
// holder never leaves a stale lock behind.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func Home() string {
	h, _ := os.UserHomeDir()
	return h
}
func Path() string      { return filepath.Join(Home(), ".claude_cli.conf") }
func ProxyPath() string { return filepath.Join(Home(), ".claude_proxy") }

// lockPath is the flock file guarding config read-modify-write.
func lockPath() string { return Path() + ".lock" }

// lockTimeout bounds how long a writer waits for another process to
// finish its (tiny) config update before giving up with an error
// instead of hanging forever behind a stuck holder.
const lockTimeout = 10 * time.Second

// WithFileLock runs fn under an exclusive flock on path+".lock".
// It guards state files shared between processes (config, gateway
// session/memory stores) against lost updates.
func WithFileLock(path string, fn func() error) error {
	return withFileLock(path+".lock", fn)
}

type kv struct{ k, v string }

func readRows() []kv {
	var rows []kv
	if b, err := os.ReadFile(Path()); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if ok && k != "" {
				rows = append(rows, kv{k, v})
			}
		}
	}
	return rows
}

func Get(key string) string {
	// No lock needed for reads: writes replace the file atomically,
	// so a reader always sees one complete version.
	for _, r := range readRows() {
		if r.k == key {
			return r.v
		}
	}
	return ""
}

// Snapshot reads the whole config once. Callers that need many
// keys (e.g. /list checking title_/hidden_ per conversation)
// must use this instead of a Get per key, each of which re-reads
// and re-parses the file (C-36).
func Snapshot() map[string]string {
	out := map[string]string{}
	for _, r := range readRows() {
		if _, seen := out[r.k]; !seen {
			out[r.k] = r.v
		}
	}
	return out
}

// Update applies fn to the current settings under the file lock and
// writes the result atomically. fn receives a copy of all key=value
// pairs and returns the pairs to change; an empty value deletes the
// key. Returning nil (or no changes) writes nothing. This is the
// safe way to do multi-key updates such as pool bookkeeping: the
// read and the write cannot be split by another process.
func Update(fn func(cur map[string]string) map[string]string) error {
	return withFileLock(lockPath(), func() error {
		rows := readRows()
		cur := map[string]string{}
		for _, r := range rows {
			if _, seen := cur[r.k]; !seen {
				cur[r.k] = r.v
			}
		}
		// Copy: fn may return the caller's own map (SetMany
		// does), and Update must never mutate it. Invalid
		// keys/values are an error, not a silent drop: a
		// dropped write looks saved and is not (C-23).
		raw := fn(cur)
		changes := make(map[string]string, len(raw))
		for k, v := range raw {
			if k == "" || strings.ContainsAny(k, "=\n\r") {
				return fmt.Errorf("invalid config key %q", k)
			}
			if strings.ContainsAny(v, "\n\r") {
				return fmt.Errorf("invalid config value for %q: newline not allowed", k)
			}
			changes[k] = v
		}
		if len(changes) == 0 {
			return nil
		}
		// Apply in place to keep the file order stable; drop later
		// duplicates of a changed key; append new keys sorted.
		applied := map[string]bool{}
		var out []kv
		for _, r := range rows {
			if v, changed := changes[r.k]; changed {
				if applied[r.k] {
					continue
				}
				applied[r.k] = true
				if v != "" {
					out = append(out, kv{r.k, v})
				}
				continue
			}
			out = append(out, r)
		}
		var added []string
		for k, v := range changes {
			if !applied[k] && v != "" {
				added = append(added, k)
			}
		}
		sort.Strings(added)
		for _, k := range added {
			out = append(out, kv{k, changes[k]})
		}
		var sb strings.Builder
		for _, r := range out {
			sb.WriteString(r.k + "=" + r.v + "\n")
		}
		return WritePrivate(Path(), []byte(sb.String()))
	})
}

// Set writes one key (empty value deletes it) under the file lock.
func Set(key, value string) error {
	return Update(func(map[string]string) map[string]string {
		return map[string]string{key: value}
	})
}

// SetMany writes several keys in one locked, atomic update.
func SetMany(changes map[string]string) error {
	return Update(func(map[string]string) map[string]string { return changes })
}

// LogSaveError reports a failed config write on stderr. State
// writers that cannot return an error (pool/health marks, UI
// settings) must route through here instead of discarding the
// error: after a lock timeout the state is NOT saved, and the
// user has to hear that instead of discovering it next run
// (C-24). what names the state, e.g. "limited mark".
func LogSaveError(what string, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not save %s: %v\n", what, err)
	}
}

// WritePrivate writes data to path atomically (tmp file in the same
// directory, fsync, rename) with chmod 600, so a crash or a
// concurrent reader never sees a partial file.
func WritePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".claude-tmp-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	// Best-effort directory fsync so the rename itself is durable.
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// GatewayLogPath is where the gateway writes its structured log
// (chmod 600, size-capped rotation). Env CLAUDE_GATEWAY_LOG or
// config gateway_log_path override; "off" disables the file
// (stdout logging only). Read by `claude logs` too.
func GatewayLogPath() string {
	for _, raw := range []string{os.Getenv("CLAUDE_GATEWAY_LOG"), Get("gateway_log_path")} {
		if v := strings.TrimSpace(raw); v != "" {
			if v == "off" || v == "none" {
				return ""
			}
			if strings.HasPrefix(v, "~/") {
				return filepath.Join(Home(), v[2:])
			}
			return v
		}
	}
	return filepath.Join(Home(), ".claude_gateway.log")
}

// GatewayLogMaxBytes caps the gateway log file before rotation
// (one .1 copy kept). Env CLAUDE_GATEWAY_LOG_MAX_BYTES or config
// gateway_log_max_bytes; default 5 MiB.
func GatewayLogMaxBytes() int64 {
	for _, raw := range []string{os.Getenv("CLAUDE_GATEWAY_LOG_MAX_BYTES"), Get("gateway_log_max_bytes")} {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 5 << 20
}

// TightenPrivate chmods an existing private file to 0600 when it
// is group/world-accessible (L3). Secrets live in plaintext 0600
// files, not an OS keychain, so a file loosened by an editor,
// backup restore or umask must not stay readable by other local
// users. Best-effort: returns true when it tightened. Symlinks are
// followed to the real secret file; non-regular files are left.
func TightenPrivate(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if fi.Mode().Perm()&0o077 == 0 {
		return false
	}
	return os.Chmod(path, 0o600) == nil
}
