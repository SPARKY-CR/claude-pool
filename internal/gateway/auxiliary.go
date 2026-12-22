package gateway

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"claude/internal/accounts"
	"claude/internal/config"
	"claude/internal/transport"
)

// Auxiliary calls and stale limited-mark revalidation.
//
// Agents such as Hermes make side calls that are not the user's
// conversation: title generation, conversation summarization /
// context compression. They arrive with a different history (and
// sometimes the same session header), so treating them as normal
// sessions creates a brand-new Claude web chat every time and can
// overwrite the real session mapping. Detected auxiliary calls
// instead reuse one dedicated auxiliary conversation per account
// and never touch session state. Detection is deliberately narrow
// and only applies when the request does not continue a stored
// session, so a real conversation is never diverted.

// isAuxiliary reports whether req looks like an agent side call
// (title generation, summarization, compression) rather than a
// user conversation turn.
func isAuxiliary(req gwRequest) bool {
	if len(req.Tools) > 0 || len(req.Turns) == 0 || len(req.Turns) > 3 {
		return false
	}
	var text strings.Builder
	text.WriteString(req.System)
	for _, t := range req.Turns {
		if t.Role == "tool" {
			return false
		}
		text.WriteString("\n")
		text.WriteString(t.Text)
	}
	lower := strings.ToLower(text.String())
	// Title generation: short, mentions a title and creating one.
	if strings.Contains(lower, "title") && text.Len() <= 4000 {
		for _, verb := range []string{
			"generate", "create", "write", "produce", "give",
			"suggest", "come up with", "short title",
		} {
			if strings.Contains(lower, verb) {
				return true
			}
		}
	}
	// Summarization / context compression of a conversation.
	summary := strings.Contains(lower, "summar") ||
		strings.Contains(lower, "compress")
	subject := strings.Contains(lower, "conversation") ||
		strings.Contains(lower, "chat history") ||
		strings.Contains(lower, "context")
	if summary && subject {
		return true
	}
	return false
}

// revalidateAfter is how old a limited mark may be before it is
// rechecked against the usage endpoint before causing a skip.
// Env/config: CLAUDE_LIMITED_REVALIDATE_SECONDS /
// limited_revalidate_after_seconds. Default 5 minutes.
func revalidateAfter() time.Duration {
	for _, raw := range []string{
		os.Getenv("CLAUDE_LIMITED_REVALIDATE_SECONDS"),
		config.Get("limited_revalidate_after_seconds"),
	} {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 5 * time.Minute
}

// markRevalidatable: a guessed/unknown reset, or an old mark, is
// not trusted blindly; a fresh usage-sourced mark is.
func markRevalidatable(mark accounts.LimitedMark, now int64) bool {
	if mark.Until <= now {
		return false
	}
	if mark.Source == "guessed" || mark.Source == "unknown" || mark.Source == "" {
		return true
	}
	if mark.MarkedAt == 0 {
		return true
	}
	return now-mark.MarkedAt > int64(revalidateAfter().Seconds())
}

// parseResetTime parses a usage-window reset timestamp.
func parseResetTime(raw string) int64 {
	if raw == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999-07:00", raw); err == nil {
		return t.Unix()
	}
	return 0
}

// revalidateLimited checks a stale/guessed limited mark against
// the read-only usage endpoint. If the account is actually free
// the mark is cleared and true is returned. If it is still
// limited, the mark is refreshed from real usage data. Every
// outcome is logged so a 429 decision can be diagnosed later.
func (s *Server) revalidateLimited(ctx context.Context, info *reqLogInfo, account string) bool {
	mark := accounts.MarkOf(account)
	uctx, cancel := s.withShortTimeout(ctx)
	windows, err := s.Runner.Usage(uctx, account)
	cancel()
	if err != nil {
		s.logEvent(info, "rate_limit",
			"kind", "revalidate_failed",
			"account", account,
			"reset_at", mark.Until,
			"reset_source", mark.Source,
			"error_code", errorCode(err),
		)
		return false
	}
	if len(windows) == 0 {
		s.logEvent(info, "rate_limit",
			"kind", "revalidate_unknown",
			"account", account,
			"reset_at", mark.Until,
			"reset_source", mark.Source,
		)
		return false
	}
	maxPct := 0.0
	var reset int64
	for _, win := range windows {
		if win.Percent > maxPct {
			maxPct = win.Percent
		}
		if win.Percent >= 99 {
			if rt := parseResetTime(win.ResetsAt); rt > 0 &&
				(reset == 0 || rt < reset) {
				reset = rt
			}
		}
	}
	if maxPct < 99 {
		accounts.ClearLimited(account)
		s.logEvent(info, "rate_limit",
			"kind", "mark_cleared_revalidated",
			"account", account,
			"was_reset_at", mark.Until,
			"was_reset_source", mark.Source,
			"max_percent_used", int(maxPct),
		)
		return true
	}
	if reset > time.Now().Unix() {
		accounts.MarkLimitedWithSource(account, reset, "usage")
	}
	s.logEvent(info, "rate_limit",
		"kind", "still_limited_revalidated",
		"account", account,
		"reset_at", accounts.LimitedUntil(account),
		"reset_source", "usage",
		"max_percent_used", int(maxPct),
	)
	return false
}

// markLimitedFromError records a real upstream 429, preferring the
// usage endpoint's reset time, then Retry-After, then a short
// guess, and logs which source was used.
func (s *Server) markLimitedFromError(ctx context.Context, info *reqLogInfo, account string, te *transport.Error) {
	reset, source := int64(0), "guessed"
	rctx, cancel := s.withShortTimeout(ctx)
	if rt := s.Runner.ResetTime(rctx, account); rt > time.Now().Unix() {
		reset, source = rt, "usage"
	}
	cancel()
	retryAfter := "-"
	if te != nil && te.RetryAfter != "" {
		retryAfter = te.RetryAfter
		if reset == 0 {
			if secs, err := strconv.ParseInt(strings.TrimSpace(te.RetryAfter), 10, 64); err == nil && secs > 0 {
				reset = time.Now().Unix() + secs
				source = "retry_after"
			}
		}
	}
	accounts.MarkLimitedWithSource(account, reset, source)
	s.logEvent(info, "rate_limit",
		"kind", "upstream_429",
		"account", account,
		"reset_at", accounts.LimitedUntil(account),
		"reset_source", source,
		"retry_after", retryAfter,
	)
}
