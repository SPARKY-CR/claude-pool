package gateway

import (
	"context"
	"crypto/subtle"
	"io"
	"net"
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

const defaultSidecarReadyTimeout = 15 * time.Second

// waitForSidecarReady polls a configured sidecar's /health until
// it answers or the bounded timeout expires. Startup account
// validation must not race a still-booting sidecar: validating
// through a dead sidecar marks healthy accounts network/
// cloudflare and benches nothing useful. Returns true when no
// sidecar is configured or it answered; false on timeout (the
// gateway then starts degraded and /health reports 503 until
// the sidecar recovers -- it never hangs startup forever).
func (s *Server) waitForSidecarReady(ctx context.Context) bool {
	imp := s.impersonateURL()
	if imp == "" {
		return true
	}
	timeout := s.SidecarReadyTimeout
	if timeout == 0 {
		timeout = defaultSidecarReadyTimeout
	}
	if timeout < 0 {
		return s.probeSidecar(ctx, imp)
	}
	deadline := time.Now().Add(timeout)
	for {
		if s.probeSidecar(ctx, imp) {
			return true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || ctx.Err() != nil {
			return false
		}
		wait := 250 * time.Millisecond
		if remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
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
	if got == "" {
		got = r.Header.Get("x-api-key")
	}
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

// --- Host check (DNS rebinding) + bind validation ---

// IsLoopbackHost reports whether host (name or IP, no port) is a
// loopback destination: localhost, *.localhost, or a loopback IP.
func IsLoopbackHost(host string) bool {
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// AllowRemoteFromEnv reports the explicit non-loopback opt-in.
func AllowRemoteFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_ALLOW_REMOTE"))) {
	case "1", "on", "true", "yes":
		return true
	}
	return false
}

// ValidateBindHost refuses a non-loopback bind unless the user
// explicitly opted in (--allow-remote / CLAUDE_ALLOW_REMOTE=1):
// the gateway speaks plain HTTP and holds pooled accounts, so
// exposing it must never be a typo (L2).
func ValidateBindHost(host string, allowRemote bool) error {
	if host == "" || IsLoopbackHost(host) {
		return nil
	}
	if allowRemote {
		return nil
	}
	return &bindError{host: host}
}

type bindError struct{ host string }

func (e *bindError) Error() string {
	return "refusing to bind non-loopback host " + e.host +
		" over plain HTTP; pass --allow-remote (or CLAUDE_ALLOW_REMOTE=1) " +
		"only behind a TLS reverse proxy or SSH tunnel"
}

func allowedHostsFromEnv() []string {
	var out []string
	for _, h := range strings.Split(os.Getenv("CLAUDE_ALLOWED_HOSTS"), ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// hostAllowed decides the Host-header check. Loopback hosts always
// pass; an explicit allowlist (field or CLAUDE_ALLOWED_HOSTS) adds
// names (reverse-proxy hostnames); a specific non-loopback bind
// host passes itself; a wildcard remote bind passes any Host only
// when no allowlist is configured (the API key is then the gate,
// and the startup warning says so).
func hostAllowed(hostHeader, bindHost string, allowRemote bool, allowed []string) bool {
	host := hostHeader
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if host == "" || IsLoopbackHost(host) {
		return true
	}
	for _, a := range allowed {
		if host == strings.ToLower(strings.Trim(a, "[]")) {
			return true
		}
	}
	if bindHost != "" && host == strings.ToLower(strings.Trim(bindHost, "[]")) {
		return true
	}
	if allowRemote && len(allowed) == 0 &&
		(bindHost == "0.0.0.0" || bindHost == "::" || bindHost == "") {
		return true
	}
	return false
}

func (s *Server) withHostCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed := append(append([]string{}, s.AllowedHosts...),
			allowedHostsFromEnv()...)
		// No bind known and no allowlist: Handler embedded by a
		// test/other server; that server owns Host validation.
		if s.BindHost != "" || len(allowed) > 0 {
			if !hostAllowed(r.Host, s.BindHost, s.AllowRemote, allowed) {
				writeAPIError(w, r, 403, "forbidden",
					"Host not allowed. Use 127.0.0.1/localhost, or set CLAUDE_ALLOWED_HOSTS.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
