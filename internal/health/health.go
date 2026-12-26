// Package health validates pooled Claude accounts read-only:
// organizations + bootstrap model catalog (+ usage when present).
// No completion is sent, so a check spends no chat quota. Results
// classify each account ok | invalid | limited | cloudflare |
// network, persist through accounts.MarkHealth (so the pool skips
// invalid cookies and readmits them when valid again), and carry
// the account default model, known limit windows and the last
// success/failure times from telemetry. No cookie, organization id
// or other secret ever appears in a result.
package health

import (
	"context"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"claude/internal/accounts"
	"claude/internal/config"
	"claude/internal/limits"
	"claude/internal/transport"
)

// Window is one known limit window for an account.
type Window struct {
	Name        string  `json:"name"`
	Utilization float64 `json:"utilization"` // 0..1
	ResetsAt    int64   `json:"resets_at,omitempty"`
	Source      string  `json:"source,omitempty"` // usage | message_limit
}

// Result is one account's health picture.
type Result struct {
	Account      string   `json:"account"`
	Email        string   `json:"email,omitempty"`
	Status       string   `json:"status"` // ok|invalid|limited|cloudflare|network
	Reason       string   `json:"reason,omitempty"`
	DefaultModel string   `json:"default_model,omitempty"`
	Windows      []Window `json:"limit_windows,omitempty"`
	CheckedAt    int64    `json:"checked_at"` // unix seconds
	LastSuccess  int64    `json:"last_success,omitempty"`
	LastFailure  int64    `json:"last_failure,omitempty"`
	// Previous is the status before this check ("" when the
	// result came from cache/persisted state, not a fresh check).
	Previous string `json:"-"`
}

// Probe validates one account. RealProbe talks to claude.ai;
// tests inject fakes for every status.
type Probe func(ctx context.Context, account string) Result

// Classify maps an upstream error to a health status. A nil error
// is ok. Cloudflare challenges and network/path failures are kept
// apart from a dead cookie: only invalid benches the account.
func Classify(err error) (status, reason string) {
	if err == nil {
		return accounts.HealthOK, ""
	}
	var te *transport.Error
	if errors.As(err, &te) {
		switch {
		case te.CF || (te.Status == 403 && strings.Contains(strings.ToLower(te.Msg), "cloudflare")):
			return accounts.HealthCloudflare, "cloudflare challenge; fresh cf_clearance or sidecar/proxy needed"
		case transport.IsAuthInvalid(err):
			// Only a 401 or a 403 with explicit session-dead
			// evidence benches the account. A bare 403 is a
			// WAF/network block until proven otherwise.
			return accounts.HealthInvalid, "cookie invalid or expired; run setup with a fresh sessionKey"
		case te.Status == 403:
			return accounts.HealthNetwork, "forbidden (HTTP 403) without auth-invalid evidence; likely cloudflare/WAF or network block, cookie not proven dead"
		case te.Status == 429:
			return accounts.HealthLimited, "rate limited by Claude"
		case te.Status == 404:
			return accounts.HealthInvalid, "account not found for this cookie; run setup again"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return accounts.HealthNetwork, "check timed out"
	}
	if errors.Is(err, context.Canceled) {
		return accounts.HealthNetwork, "check canceled"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "not found") && strings.Contains(msg, "setup"):
		return accounts.HealthInvalid, "saved cookie missing or empty; run setup again"
	case strings.Contains(msg, "No account found"), strings.Contains(msg, "No session cookie"):
		return accounts.HealthInvalid, "no account for this cookie; run setup again"
	case strings.Contains(strings.ToLower(msg), "cloudflare"):
		return accounts.HealthCloudflare, "cloudflare challenge; fresh cf_clearance or sidecar/proxy needed"
	}
	return accounts.HealthNetwork, "network or upstream error"
}

// RealProbe validates one pooled account against claude.ai,
// read-only: organizations, then the bootstrap catalog for the
// default model, then usage windows when the endpoint has them.
// A working cookie on a limited account reports limited, not ok:
// either a live limited mark or a usage window at 100%.
func RealProbe(proxy string) Probe {
	return func(ctx context.Context, account string) Result {
		res := Result{Account: account, CheckedAt: time.Now().Unix()}
		cookie, err := transport.ResolveCookie("", account)
		if err != nil {
			res.Status, res.Reason = Classify(err)
			return res
		}
		client, err := transport.New(cookie, transport.ResolveAccountProxy(account, proxy))
		if err != nil {
			res.Status, res.Reason = Classify(err)
			return res
		}
		orgs, err := client.Organizations(ctx)
		if err != nil {
			res.Status, res.Reason = Classify(err)
			return res
		}
		org := ""
		for _, o := range orgs {
			for _, cap := range o.Capabilities {
				if cap == "chat" {
					org = o.UUID
				}
			}
		}
		if org == "" && len(orgs) > 0 {
			org = orgs[0].UUID
		}
		if org == "" {
			res.Status = accounts.HealthInvalid
			res.Reason = "no account for this cookie; run setup again"
			return res
		}
		// Bootstrap proves the session fully and gives the exact
		// default model Claude itself selected for this account.
		email, models, err := client.Bootstrap(ctx, org)
		res.Email = email
		if err != nil {
			res.Status, res.Reason = Classify(err)
			return res
		}
		if len(models) == 0 {
			res.Status = accounts.HealthInvalid
			res.Reason = "no models for this cookie; run setup with a fresh sessionKey"
			return res
		}
		for _, m := range models {
			if m.Default {
				res.DefaultModel = m.ID
				break
			}
		}
		if res.DefaultModel == "" {
			for _, m := range models {
				if m.Available() {
					res.DefaultModel = m.ID
					break
				}
			}
		}
		if res.DefaultModel == "" {
			res.Status = accounts.HealthInvalid
			res.Reason = "no usable model for this cookie; run setup with a fresh sessionKey"
			return res
		}
		res.Status = accounts.HealthOK
		// Usage windows when present (free accounts often expose
		// none; telemetry message_limit windows fill the gap in
		// Enrich). A full window means limited even though the
		// cookie works.
		if usage, uerr := client.Usage(ctx, org); uerr == nil {
			for _, w := range usage {
				win := Window{Name: w.Name, Utilization: w.Percent / 100, Source: "usage"}
				if t, perr := time.Parse(time.RFC3339, w.ResetsAt); perr == nil {
					win.ResetsAt = t.Unix()
				}
				res.Windows = append(res.Windows, win)
				if w.Percent >= 99.5 {
					res.Status = accounts.HealthLimited
					res.Reason = "usage window full"
				}
			}
		}
		if res.Status == accounts.HealthOK {
			if mark := accounts.MarkOf(account); mark.Until > time.Now().Unix() {
				res.Status = accounts.HealthLimited
				res.Reason = "rate limited until reset"
			}
		}
		return res
	}
}

// Enrich fills last success/failure and known limit windows from
// telemetry records plus the persisted health state. Telemetry
// success includes real completions; health checks stamp their
// own success/failure in config. The newest of each wins.
func Enrich(res Result, records []limits.Record) Result {
	st := accounts.HealthOf(res.Account)
	if res.Email == "" {
		res.Email = accounts.EmailOf(res.Account)
	}
	res.LastSuccess = st.LastSuccess
	res.LastFailure = st.LastFailure
	if res.DefaultModel == "" {
		res.DefaultModel = st.DefaultModel
	}
	var lastWindows []Window
	var lastWindowsTS int64
	for _, r := range records {
		if r.Account != res.Account {
			continue
		}
		ts := r.TS / 1000
		switch r.Outcome {
		case "success":
			if ts > res.LastSuccess {
				res.LastSuccess = ts
			}
		case "rate_limited", "error":
			if ts > res.LastFailure {
				res.LastFailure = ts
			}
		}
		if len(r.LimitWindows) > 0 && r.TS >= lastWindowsTS {
			lastWindowsTS = r.TS
			lastWindows = nil
			for _, w := range r.LimitWindows {
				lastWindows = append(lastWindows, Window{
					Name: w.Name, Utilization: w.Utilization,
					ResetsAt: w.ResetsAt, Source: "message_limit",
				})
			}
		}
	}
	if len(res.Windows) == 0 {
		res.Windows = lastWindows
	}
	return res
}

// Check validates one account, persists the result (pool skip /
// readmission follows from it) and enriches from telemetry.
func Check(ctx context.Context, probe Probe, account string, records []limits.Record) Result {
	res := probe(ctx, account)
	if res.Account == "" {
		res.Account = account
	}
	if res.CheckedAt == 0 {
		res.CheckedAt = time.Now().Unix()
	}
	if !validStatus(res.Status) {
		res.Status = accounts.HealthNetwork
		if res.Reason == "" {
			res.Reason = "network or upstream error"
		}
	}
	if res.Email != "" {
		accounts.SetEmail(account, res.Email)
	}
	res.Previous = accounts.MarkHealth(account, res.Status, res.Reason,
		res.DefaultModel, time.Unix(res.CheckedAt, 0))
	return Enrich(res, records)
}

// CheckAll validates every named account concurrently (bounded),
// preserving input order. Each check gets its own timeout.
func CheckAll(ctx context.Context, probe Probe, names []string, timeout time.Duration, records []limits.Record) []Result {
	out := make([]Result, len(names))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cctx := ctx
			cancel := func() {}
			if timeout > 0 {
				cctx, cancel = context.WithTimeout(ctx, timeout)
			}
			defer cancel()
			out[i] = Check(cctx, probe, name, records)
		}(i, name)
	}
	wg.Wait()
	return out
}

// Cached returns the persisted picture without any network call:
// last known status per account, enriched from telemetry. Used by
// the deep /health summary so watchdog polls stay cheap.
func Cached(names []string, records []limits.Record) []Result {
	out := make([]Result, 0, len(names))
	for _, name := range names {
		st := accounts.HealthOf(name)
		res := Result{
			Account: name, Email: accounts.EmailOf(name), Status: st.Status, Reason: st.Reason,
			DefaultModel: st.DefaultModel, CheckedAt: st.CheckedAt,
		}
		out = append(out, Enrich(res, records))
	}
	return out
}

// Summary counts results by status, for compact health payloads.
func Summary(results []Result) map[string]int {
	out := map[string]int{
		accounts.HealthOK: 0, accounts.HealthInvalid: 0,
		accounts.HealthLimited: 0, accounts.HealthCloudflare: 0,
		accounts.HealthNetwork: 0, accounts.HealthUnknown: 0,
	}
	for _, r := range results {
		if _, ok := out[r.Status]; ok {
			out[r.Status]++
		} else {
			out[accounts.HealthUnknown]++
		}
	}
	return out
}

func validStatus(s string) bool {
	switch s {
	case accounts.HealthOK, accounts.HealthInvalid, accounts.HealthLimited,
		accounts.HealthCloudflare, accounts.HealthNetwork:
		return true
	}
	return false
}

// Interval is the optional periodic background check period.
// Env CLAUDE_ACCOUNT_HEALTH_INTERVAL_MINUTES / config
// account_health_interval_minutes; 0 or "off" disables. Default
// 15 minutes: read-only and quota-free, so it is safe to leave on
// and an invalid cookie is noticed (and skipped) without waiting
// for a failed completion. Accounts found invalid are rechecked
// sooner (see NextCheckDelay) so a fixed/transiently-benched
// account readmits in ~2 minutes, not a full interval.
func Interval() time.Duration {
	for _, raw := range []string{
		os.Getenv("CLAUDE_ACCOUNT_HEALTH_INTERVAL_MINUTES"),
		config.Get("account_health_interval_minutes"),
	} {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		if v == "off" || v == "none" || v == "0" {
			return 0
		}
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Minute
		}
	}
	return 15 * time.Minute
}

// SortedNames is a small helper for stable CLI/endpoint output.
func SortedNames(names []string) []string {
	out := append([]string(nil), names...)
	sort.Strings(out)
	return out
}

// InvalidRecheckDelay is how soon an invalid account is
// revalidated, regardless of the (longer) periodic interval.
const InvalidRecheckDelay = 2 * time.Minute

// NextCheckDelay is the wait before the next periodic check:
// the configured interval normally, but InvalidRecheckDelay
// when any account is currently invalid (never longer than the
// interval, so a short configured interval still wins). A
// disabled interval (<=0) stays disabled.
func NextCheckDelay(results []Result, interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	for _, r := range results {
		if r.Status == accounts.HealthInvalid && interval > InvalidRecheckDelay {
			return InvalidRecheckDelay
		}
	}
	return interval
}
