package gateway

import (
	"context"
	"crypto/subtle"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"claude/internal/config"
	"claude/internal/netutil"
	"claude/internal/transport"
)

// Hardening: per-session locking, upstream timeouts, deep health and
// structured request logging.
//
// Concurrency model: completions for different sessions run in
// parallel; completions for the same session (X-Session-Id header,
// or the same system + first-turn history prefix) are serialized so
// delta sending into one web conversation cannot interleave. Shared
// bookkeeping (session/memory maps, pool pick + mark-used) happens
// in short s.mu critical sections; network calls never hold s.mu.

// --- per-session locks ---

type sessionLockEntry struct {
	mu   sync.Mutex
	refs int // holders + waiters, guarded by Server.sessionLocksMu
}

// lockSession acquires the lock for one session identity. Waiting
// respects ctx: a client that disconnects while queued gives up
// instead of running later. The returned func releases the lock.
func (s *Server) lockSession(ctx context.Context, key string) (func(), error) {
	s.sessionLocksMu.Lock()
	if s.sessionLocks == nil {
		s.sessionLocks = map[string]*sessionLockEntry{}
	}
	entry := s.sessionLocks[key]
	if entry == nil {
		entry = &sessionLockEntry{}
		s.sessionLocks[key] = entry
	}
	entry.refs++
	s.sessionLocksMu.Unlock()

	release := func() {
		entry.mu.Unlock()
		s.sessionLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(s.sessionLocks, key)
		}
		s.sessionLocksMu.Unlock()
	}
	acquired := make(chan struct{})
	go func() {
		entry.mu.Lock()
		close(acquired)
	}()
	select {
	case <-acquired:
		return release, nil
	case <-ctx.Done():
		// The waiter goroutine will still acquire eventually;
		// release on its behalf so the session is not wedged.
		go func() {
			<-acquired
			release()
		}()
		return nil, ctx.Err()
	}
}

// --- timeouts ---

const (
	defaultUpstreamTimeout = 10 * time.Minute // one streaming completion
	defaultShortTimeout    = 30 * time.Second // usage / models / reset checks
	defaultHealthTimeout   = 2 * time.Second  // sidecar health probe
)

// timeoutSetting resolves a timeout: Server field wins (negative
// disables), then env seconds, then config seconds (0 disables),
// then the default.
func timeoutSetting(field time.Duration, envKey, cfgKey string, def time.Duration) time.Duration {
	if field != 0 {
		if field < 0 {
			return 0
		}
		return field
	}
	for _, raw := range []string{os.Getenv(envKey), config.Get(cfgKey)} {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		if n, err := strconv.Atoi(raw); err == nil {
			if n <= 0 {
				return 0
			}
			return time.Duration(n) * time.Second
		}
	}
	return def
}

func (s *Server) upstreamTimeout() time.Duration {
	return timeoutSetting(s.UpstreamTimeout,
		"CLAUDE_UPSTREAM_TIMEOUT_SECONDS", "upstream_timeout_seconds",
		defaultUpstreamTimeout)
}

func (s *Server) shortTimeout() time.Duration {
	return timeoutSetting(s.ShortTimeout,
		"CLAUDE_SHORT_TIMEOUT_SECONDS", "short_timeout_seconds",
		defaultShortTimeout)
}

func (s *Server) healthTimeout() time.Duration {
	if s.HealthTimeout > 0 {
		return s.HealthTimeout
	}
	return defaultHealthTimeout
}

// withShortTimeout bounds a quick upstream call (usage, reset time)
// so it cannot hang a completion that already succeeded.
func (s *Server) withShortTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if d := s.shortTimeout(); d > 0 {
		return context.WithTimeout(ctx, d)
	}
	return ctx, func() {}
}

// friendlyErr maps context errors to a clear client message.
func friendlyErr(err error) string {
	switch {
	case err == nil:
		return ""
	case err == context.DeadlineExceeded:
		return "Upstream request timed out."
	case err == context.Canceled:
		return "Client disconnected."
	}
	return err.Error()
}

// --- deep health ---

// impersonateURL is the configured sidecar base URL ("" = off). The
// Server field (set from flag/env/config at startup) wins; when it
// is empty the current env/config is consulted so a config change
// is reflected without a restart, matching the runner. An explicit
// "off"/"none" field disables the sidecar check entirely.
func (s *Server) impersonateURL() string {
	if s.Impersonate == "off" || s.Impersonate == "none" {
		return ""
	}
	if s.Impersonate != "" {
		return strings.TrimSuffix(strings.TrimSpace(s.Impersonate), "/")
	}
	return transport.ResolveImpersonate("")
}

// probeSidecar checks sidecar reachability with a short timeout and
// no cookie or token: /health on the sidecar needs neither.
func (s *Server) probeSidecar(ctx context.Context, base string) bool {
	if !transport.ValidImpersonateURL(base) {
		return false // configured but unusable counts as down
	}
	ctx, cancel := context.WithTimeout(ctx, s.healthTimeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/health", nil)
	if err != nil {
		return false
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: netutil.DialContext}}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode == http.StatusOK
}

// handleHealth is the deep liveness check used by the watchdog:
// 200 {"status":"ok",...} when the gateway (and the sidecar, when
// configured) can serve; 503 {"status":"degraded",...} when the
// sidecar is configured but unreachable. No auth, no secrets: the
// sidecar state, pooled account count and the last known
// per-account health summary (cached/persisted, no network here).
// Account health alone never degrades the gateway: restarting
// cannot fix a dead cookie, and the watchdog must not loop on it.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	sidecar := "off"
	status := "ok"
	code := http.StatusOK
	if imp := s.impersonateURL(); imp != "" {
		if s.probeSidecar(r.Context(), imp) {
			sidecar = "ok"
		} else {
			sidecar = "down"
			status = "degraded"
			code = http.StatusServiceUnavailable
		}
	}
	// Unauthenticated callers get status only (audit L1); account
	// names/health require the API key.
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if s.APIKey == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.APIKey)) != 1 {
		writeJSON(w, code, map[string]any{"status": status})
		return
	}
	writeJSON(w, code, map[string]any{
		"status":         status,
		"sidecar":        sidecar,
		"accounts":       len(transport.ListAccounts()),
		"account_health": s.accountHealthSummary(),
	})
}
