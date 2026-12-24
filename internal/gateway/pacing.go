package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"claude/internal/config"
	"claude/internal/limits"
	"claude/internal/transport"
)

// Self-measured rate-limit timing + adaptive pacing.
//
// Claude's free web account exposes no usage windows or reset
// times, so the gateway measures its own attempts (telemetry,
// private file, no content/secrets), infers the burst window from
// that history (GET /v1/limits, `claude limits`), spaces sends per
// account adaptively, and retries a short 429 inside the gateway
// with backoff instead of handing Hermes a 429 it would sleep
// 10 minutes on. A Retry-After of 0/short never marks the account
// limited: that is a burst limit, not an exhausted quota.

// retryBackoffs are the in-gateway waits before re-trying a short
// 429 on the same account (only when no other healthy account can
// take over). Env/config: CLAUDE_429_RETRY_SECONDS /
// rate_limit_retry_seconds as comma list, "off" disables.
func retryBackoffs() []time.Duration {
	for _, raw := range []string{
		os.Getenv("CLAUDE_429_RETRY_SECONDS"),
		config.Get("rate_limit_retry_seconds"),
	} {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		if v == "off" || v == "none" || v == "0" {
			return nil
		}
		var out []time.Duration
		for _, part := range strings.Split(v, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(part)); err == nil && n >= 0 {
				out = append(out, time.Duration(n)*time.Second)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	// Ladder like comparable gateways: a short absorb retry,
	// then one quiet retry. Rotation to another account happens
	// before either (see gateway failover), so this only runs
	// when no other healthy account can take over.
	return []time.Duration{30 * time.Second, 60 * time.Second}
}

// retryAfterSeconds parses a Retry-After header value (seconds or
// HTTP date). -1 = not provided/unparseable.
func retryAfterSeconds(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return -1
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if n < 0 {
			return 0
		}
		return n
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := int64(time.Until(t).Seconds()); d > 0 {
			return d
		}
		return 0
	}
	return -1
}

// shortRateLimit reports whether a 429 is a burst limit worth a
// quick in-gateway retry (Retry-After absent or <= 60s) rather
// than an exhausted quota to mark limited.
func shortRateLimit(te *transport.Error) bool {
	if te == nil {
		return false
	}
	ra := retryAfterSeconds(te.RetryAfter)
	return ra < 0 || ra <= 60
}

// recordAttempt stores one telemetry record + feeds the pacer.
// Called for every upstream completion attempt.
// modelFamily buckets pacing per model family: Sonnet and Haiku
// have separate limit buckets on the same account, so one must
// not queue behind the other.
func modelFamily(model string) string {
	m := strings.ToLower(model)
	for _, f := range []string{"sonnet", "haiku", "opus", "fable"} {
		if strings.Contains(m, f) {
			return f
		}
	}
	return "default"
}

func paceKey(account, model string) string {
	return account + "|" + modelFamily(model)
}

func formatLimitWindows(ws []transport.LimitWindow) string {
	parts := make([]string, 0, len(ws))
	for _, w := range ws {
		parts = append(parts, w.Name+":"+strconv.FormatFloat(w.Utilization, 'f', 3, 64)+
			"@"+strconv.FormatInt(w.ResetsAt, 10))
	}
	return strings.Join(parts, ",")
}

func (s *Server) recordAttempt(account, model, mode, session string,
	prompt string, turns, convTurns int, start time.Time,
	firstTokenMs int64, runErr error, windows []transport.LimitWindow,
	effectiveChars int) {
	outcome, status := "success", 200
	retryAfter := int64(-1)
	if runErr != nil {
		status = upstreamStatus(runErr)
		outcome = "error"
		var te *transport.Error
		if errors.As(runErr, &te) && te.Status == 429 {
			outcome = "rate_limited"
			retryAfter = retryAfterSeconds(te.RetryAfter)
		}
	}
	if s.Pacer != nil {
		size := effectiveChars
		if size < len([]rune(prompt)) {
			size = len([]rune(prompt))
		}
		s.Pacer.ObserveSized(paceKey(account, model), outcome, size)
	}
	if s.Telemetry == nil {
		return
	}
	var lw []limits.Window
	for _, w := range windows {
		lw = append(lw, limits.Window{Name: w.Name, Utilization: w.Utilization, ResetsAt: w.ResetsAt})
	}
	s.Telemetry.Append(limits.Record{
		TS:            start.UnixMilli(),
		Account:       account,
		Model:         model,
		Mode:          mode,
		InputChars:    len([]rune(prompt)),
		InputTokens:   estimateTokens(prompt),
		Turns:         turns,
		ConvTurns:     convTurns,
		Outcome:       outcome,
		Status:        status,
		RetryAfterSec: retryAfter,
		DurationMs:    time.Since(start).Milliseconds(),
		FirstTokenMs:  firstTokenMs,
		Session:       session,
		LimitWindows:  lw,
	})
}

// paceWait queues this send behind the account's learned spacing.
func (s *Server) paceWait(ctx context.Context, info *reqLogInfo, account, model string) error {
	if s.Pacer == nil {
		return nil
	}
	key := paceKey(account, model)
	waited, err := s.Pacer.Wait(ctx, key)
	if waited > 0 {
		s.logEvent(info, "pacing",
			"account", account,
			"waited_ms", waited.Milliseconds(),
			"spacing_sec", int(s.Pacer.Spacing(key).Seconds()),
			"bucket", key,
		)
	}
	return err
}

// handleLimits reports the self-measured rate-limit picture:
// samples, success/429 by interval and input size, recommended
// spacing, confidence, and the pacer's current spacing. Auth
// required; contains no content or secrets.
func (s *Server) handleLimits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, r, 405, "invalid_request_error", "Method not allowed.")
		return
	}
	var records []limits.Record
	if s.Telemetry != nil {
		records = s.Telemetry.Load()
	}
	var spacing map[string]float64
	if s.Pacer != nil {
		spacing = s.Pacer.Spacings()
	}
	writeJSON(w, 200, limits.BuildReport(records, spacing))
}

type usageEntry struct {
	windows []transport.UsageWindow
	at      time.Time
	pending bool
}

// cachedUsage never blocks the response path (N9): returns the
// last known windows and refreshes in the background when stale.
func (s *Server) cachedUsage(account string) []transport.UsageWindow {
	s.usageMu.Lock()
	if s.usageCache == nil {
		s.usageCache = map[string]usageEntry{}
	}
	e := s.usageCache[account]
	if time.Since(e.at) > 60*time.Second && !e.pending {
		e.pending = true
		s.usageCache[account] = e
		go func() {
			ctx, cancel := s.withShortTimeout(context.Background())
			defer cancel()
			w, err := s.Runner.Usage(ctx, account)
			s.usageMu.Lock()
			defer s.usageMu.Unlock()
			cur := s.usageCache[account]
			cur.pending = false
			if err == nil {
				cur.windows, cur.at = w, time.Now()
			} else {
				cur.at = time.Now() // negative cache
			}
			s.usageCache[account] = cur
		}()
	}
	s.usageMu.Unlock()
	return e.windows
}
