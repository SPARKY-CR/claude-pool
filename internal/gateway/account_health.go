package gateway

import (
	"context"
	"errors"
	"net/http"
	"time"

	"claude/internal/accounts"
	"claude/internal/health"
	"claude/internal/limits"
	"claude/internal/transport"
)

// Account health: read-only validation of every pooled account
// (organizations + bootstrap, no chat quota), classified
// ok | invalid | limited | cloudflare | network. Invalid accounts
// are skipped by the pool until a later check finds them valid
// again; transitions are logged, steady state is not.
//
//   GET /v1/accounts          fresh check, auth required
//   GET /v1/accounts?cached=1 last known picture, no network
//   GET /health               deep summary incl. per-account status
//
// Periodic background checks run every health.Interval()
// (default 15m, account_health_interval_minutes /
// CLAUDE_ACCOUNT_HEALTH_INTERVAL_MINUTES, 0/off disables);
// while any account is invalid the next check comes sooner
// (health.InvalidRecheckDelay, 2m) so readmission is quick.

// healthProbe resolves the account validator: Server override
// (tests), else the real read-only probe through this gateway's
// proxy/sidecar path.
func (s *Server) healthProbe() health.Probe {
	if s.HealthProbe != nil {
		return s.HealthProbe
	}
	return health.RealProbe(s.Proxy)
}

func (s *Server) telemetryRecords() []limits.Record {
	if s.Telemetry == nil {
		return nil
	}
	return s.Telemetry.Load()
}

// checkAccounts runs a fresh check, caches it for /health, logs
// status transitions only, and returns the results.
func (s *Server) checkAccounts(ctx context.Context) []health.Result {
	names := transport.ListAccounts()
	timeout := s.shortTimeout()
	if timeout <= 0 {
		timeout = defaultShortTimeout
	}
	results := health.CheckAll(ctx, s.healthProbe(), names, timeout, s.telemetryRecords())
	s.healthMu.Lock()
	s.healthCache = results
	s.healthMu.Unlock()
	for _, r := range results {
		if r.Previous != "" && r.Previous != r.Status {
			s.logEvent(nil, "account_health",
				"account", r.Account,
				"from", r.Previous,
				"to", r.Status,
				"reason", sanitizeLogMsg(r.Reason),
			)
		}
	}
	return results
}

// cachedAccountHealth is the last known picture without network:
// this process's cache when present, else persisted state. Used
// by the deep /health summary so watchdog polls stay cheap and
// never spend upstream calls.
func (s *Server) cachedAccountHealth() []health.Result {
	s.healthMu.Lock()
	cached := s.healthCache
	s.healthMu.Unlock()
	names := transport.ListAccounts()
	if len(cached) == len(names) && len(names) > 0 {
		known := map[string]bool{}
		for _, r := range cached {
			known[r.Account] = true
		}
		match := true
		for _, n := range names {
			if !known[n] {
				match = false
			}
		}
		// An external `claude accounts` run may have recorded a
		// newer picture than this process's cache; prefer it.
		if match {
			for _, r := range cached {
				if accounts.HealthOf(r.Account).CheckedAt > r.CheckedAt {
					match = false
					break
				}
			}
		}
		if match {
			return cached
		}
	}
	return health.Cached(names, s.telemetryRecords())
}

// handleAccounts reports per-account health. Auth required; the
// payload carries account names, statuses, default models, limit
// windows and timestamps only -- never cookies or identities.
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, r, 405, "invalid_request_error", "Method not allowed.")
		return
	}
	var results []health.Result
	if r.URL.Query().Get("cached") == "1" {
		results = s.cachedAccountHealth()
	} else {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		results = s.checkAccounts(ctx)
	}
	if results == nil {
		results = []health.Result{}
	}
	writeJSON(w, 200, map[string]any{
		"accounts": results,
		"summary":  health.Summary(results),
		"note": "read-only check (organizations + bootstrap); no chat quota spent. " +
			"Invalid accounts are skipped by the pool until valid again.",
	})
}

// startAccountHealthLoop runs periodic background checks. The
// first check runs immediately so /health has a real picture and
// a dead cookie is benched before the first completion fails.
func (s *Server) startAccountHealthLoop() {
	interval := health.Interval()
	if interval <= 0 {
		return
	}
	go func() {
		run := func() []health.Result {
			names := transport.ListAccounts()
			timeout := s.shortTimeout()
			if timeout <= 0 {
				timeout = defaultShortTimeout
			}
			ctx, cancel := context.WithTimeout(context.Background(),
				timeout*time.Duration(len(names)+1))
			defer cancel()
			return s.checkAccounts(ctx)
		}
		for {
			results := run()
			delay := health.NextCheckDelay(results, interval)
			if delay <= 0 {
				return
			}
			timer := time.NewTimer(delay)
			<-timer.C
		}
	}()
}

// accountHealthSummary is the compact per-account picture embedded
// in deep /health: statuses and counts, no secrets, no network.
func (s *Server) accountHealthSummary() map[string]any {
	results := s.cachedAccountHealth()
	statuses := map[string]string{}
	for _, r := range results {
		statuses[r.Account] = r.Status
	}
	return map[string]any{
		"summary":  health.Summary(results),
		"statuses": statuses,
	}
}

// noteAccountOutcome folds a real completion outcome into the
// persisted health state, logging transitions only. Auth failures
// bench the account immediately (no waiting for the periodic
// check); a success readmits an account previously marked
// invalid/cloudflare/network. Rate limits keep their own marks.
func (s *Server) noteAccountOutcome(info *reqLogInfo, account string, err error) {
	if account == "" || account == "official" {
		return
	}
	prev := accounts.HealthOf(account).Status
	if err == nil {
		if prev == accounts.HealthInvalid || prev == accounts.HealthCloudflare ||
			prev == accounts.HealthNetwork || prev == accounts.HealthLimited {
			accounts.MarkHealth(account, accounts.HealthOK, "", "", time.Now())
			s.logEvent(info, "account_health",
				"account", account, "from", prev, "to", accounts.HealthOK,
				"reason", "completion_succeeded")
		}
		return
	}
	// A completion 404 means the conversation is gone, not that the
	// account cookie is invalid. Health probes classify their own
	// read-only 404s separately.
	var te *transport.Error
	if errors.As(err, &te) && te.Status == 404 {
		return
	}
	status, reason := health.Classify(err)
	if status != accounts.HealthInvalid && status != accounts.HealthCloudflare {
		return
	}
	if prev != status {
		accounts.MarkHealth(account, status, reason, "", time.Now())
		s.logEvent(info, "account_health",
			"account", account, "from", prev, "to", status,
			"reason", sanitizeLogMsg(reason))
	}
}

// skippedInvalid lists pooled accounts currently benched as
// invalid, for pool_decision logging.
func skippedInvalid(order []string, tried map[string]bool, chosen string) []string {
	var out []string
	for _, cand := range order {
		if cand == chosen || tried[cand] {
			continue
		}
		if accounts.IsInvalid(cand) {
			out = append(out, cand)
		}
	}
	return out
}
