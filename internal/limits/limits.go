// Package limits measures Claude's real rate-limit behaviour from
// our own upstream attempts, because the free web account exposes
// no usage windows or reset times to read. Every attempt is recorded
// (timing, size, outcome; never content or secrets), statistics are
// inferred from that history, and an adaptive pacer spaces sends
// per account: it backs off after a 429 and relaxes slowly after
// sustained success, so the spacing converges on what the account
// actually tolerates instead of a guessed constant.
package limits

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"claude/internal/config"
)

// Record is one upstream attempt. No content, no cookie/key, no
// conversation or organization id: Session is a short hash only.
// TelemetryVersion marks records measured with browser-shaped
// requests. Older records (version 0) were measured before that
// fix and produced misleading 429 spacing; Infer ignores them.
const TelemetryVersion = 2

type Record struct {
	Version       int     `json:"v,omitempty"`
	TS            int64   `json:"ts"` // unix milliseconds, attempt start
	Account       string  `json:"account"`
	Model         string  `json:"model,omitempty"`
	Mode          string  `json:"mode"` // delta/full/recap/rotation/auxiliary/repair/...
	InputChars    int     `json:"input_chars"`
	InputTokens   int     `json:"input_tokens_est"`
	Turns         int     `json:"turns"`
	ConvTurns     int     `json:"conv_turns,omitempty"` // turns already in web conversation
	Outcome       string  `json:"outcome"`              // success | rate_limited | error
	Status        int     `json:"status,omitempty"`
	RetryAfterSec int64   `json:"retry_after_sec"` // -1 = not provided
	DurationMs    int64   `json:"duration_ms"`
	FirstTokenMs  int64   `json:"first_token_ms"` // -1 = none
	IntervalSec   float64 `json:"interval_sec"`   // since previous attempt on account, -1 = first
	Session       string  `json:"session,omitempty"`
	// LimitWindows is the stream message_limit event of this
	// attempt (real windows + reset times from Claude itself).
	LimitWindows []Window `json:"limit_windows,omitempty"`
}

// Window is one message_limit window.
type Window struct {
	Name        string  `json:"name"`
	Utilization float64 `json:"utilization"`
	ResetsAt    int64   `json:"resets_at"`
}

// MaxRecords caps the telemetry file (oldest dropped).
const MaxRecords = 2000

// Store is the private telemetry file (chmod 600).
type Store struct {
	Path string
	mu   sync.Mutex
}

// DefaultPath resolves env CLAUDE_TELEMETRY_PATH / config
// telemetry_path; "off" disables telemetry.
func DefaultPath() string {
	for _, raw := range []string{os.Getenv("CLAUDE_TELEMETRY_PATH"), config.Get("telemetry_path")} {
		if v := strings.TrimSpace(raw); v != "" {
			if v == "off" || v == "none" {
				return ""
			}
			if strings.HasPrefix(v, "~/") {
				return filepath.Join(config.Home(), v[2:])
			}
			return v
		}
	}
	return filepath.Join(config.Home(), ".claude_gateway_telemetry.json")
}

func NewStore() *Store {
	p := DefaultPath()
	if p == "" {
		return nil
	}
	return &Store{Path: p}
}

type storeFile struct {
	Records []Record `json:"records"`
}

// Load reads all records (empty when the file does not exist yet).
func (s *Store) Load() []Record {
	if s == nil || s.Path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *Store) loadLocked() []Record {
	b, err := os.ReadFile(s.Path)
	if err != nil {
		return nil
	}
	var f storeFile
	if json.Unmarshal(b, &f) != nil {
		return nil
	}
	return f.Records
}

// Append records one attempt, filling IntervalSec from the previous
// attempt on the same account, and caps the file. The whole
// read-modify-write runs under a cross-process file lock so the CLI
// and gateway cannot lose each other's records.
func (s *Store) Append(rec Record) {
	if s == nil || s.Path == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = config.WithFileLock(s.Path, func() error {
		records := s.loadLocked()
		rec.Version = TelemetryVersion
		rec.IntervalSec = -1
		for i := len(records) - 1; i >= 0; i-- {
			if records[i].Version >= TelemetryVersion && records[i].Account == rec.Account && familyOf(records[i].Model) == familyOf(rec.Model) {
				rec.IntervalSec = float64(rec.TS-records[i].TS) / 1000
				break
			}
		}
		records = append(records, rec)
		if len(records) > MaxRecords {
			records = records[len(records)-MaxRecords:]
		}
		b, err := json.Marshal(storeFile{Records: records})
		if err != nil {
			return err
		}
		return config.WritePrivate(s.Path, b)
	})
}

func familyOf(model string) string {
	m := strings.ToLower(model)
	for _, f := range []string{"sonnet", "haiku", "opus", "fable"} {
		if strings.Contains(m, f) {
			return f
		}
	}
	return "default"
}

// Bucket is success/429 counts for one interval or size range.
type Bucket struct {
	Label       string  `json:"label"`
	Success     int     `json:"success"`
	RateLimited int     `json:"rate_limited"`
	SuccessRate float64 `json:"success_rate"` // -1 when no samples
}

// Stats is the inferred picture for one account (or all combined).
type Stats struct {
	Account            string   `json:"account"`
	Samples            int      `json:"samples"`
	Successes          int      `json:"successes"`
	RateLimited        int      `json:"rate_limited"`
	Errors             int      `json:"errors"`
	MinSuccessInterval float64  `json:"min_success_interval_sec"` // -1 unknown
	MaxLimitedInterval float64  `json:"max_limited_interval_sec"` // -1 unknown
	RecommendedSpacing float64  `json:"recommended_spacing_sec"`  // 0 unknown
	Confidence         string   `json:"confidence"`               // none|low|medium|high
	ByInterval         []Bucket `json:"by_interval"`
	ByInputSize        []Bucket `json:"by_input_size"`
	LastOutcome        string   `json:"last_outcome,omitempty"`
	LastAttemptAt      string   `json:"last_attempt_at,omitempty"`
	RetryAfterSeen     []int64  `json:"retry_after_seen_sec,omitempty"`
	// LastLimitWindows is the newest message_limit reading.
	LastLimitWindows []Window `json:"last_limit_windows,omitempty"`
	LastLimitAt      string   `json:"last_limit_at,omitempty"`
}

var intervalBounds = []struct {
	label string
	hi    float64
}{
	{"0-5s", 5}, {"5-10s", 10}, {"10-20s", 20},
	{"20-40s", 40}, {"40-80s", 80}, {"80s+", math.Inf(1)},
}

var sizeBounds = []struct {
	label string
	hi    int
}{
	{"<2k tok", 2000}, {"2-10k tok", 10000},
	{"10-50k tok", 50000}, {"50k+ tok", math.MaxInt32},
}

// Infer computes stats from records (one account, or all when
// account is ""). Pure function: fixtures test it directly.
func Infer(records []Record, account string) Stats {
	st := Stats{
		Account: account, MinSuccessInterval: -1,
		MaxLimitedInterval: -1, Confidence: "none",
	}
	if st.Account == "" {
		st.Account = "all"
	}
	for _, b := range intervalBounds {
		st.ByInterval = append(st.ByInterval, Bucket{Label: b.label, SuccessRate: -1})
	}
	for _, b := range sizeBounds {
		st.ByInputSize = append(st.ByInputSize, Bucket{Label: b.label, SuccessRate: -1})
	}
	seenRetry := map[int64]bool{}
	for _, r := range records {
		if r.Version < TelemetryVersion {
			continue // pre-browser-shape measurement; stale
		}
		if account != "" && r.Account != account {
			continue
		}
		st.Samples++
		if len(r.LimitWindows) > 0 {
			st.LastLimitWindows = r.LimitWindows
			st.LastLimitAt = time.UnixMilli(r.TS).UTC().Format(time.RFC3339)
		}
		st.LastOutcome = r.Outcome
		st.LastAttemptAt = time.UnixMilli(r.TS).UTC().Format(time.RFC3339)
		if r.RetryAfterSec >= 0 && !seenRetry[r.RetryAfterSec] {
			seenRetry[r.RetryAfterSec] = true
			st.RetryAfterSeen = append(st.RetryAfterSeen, r.RetryAfterSec)
		}
		switch r.Outcome {
		case "success":
			st.Successes++
			if r.IntervalSec >= 0 && (st.MinSuccessInterval < 0 || r.IntervalSec < st.MinSuccessInterval) {
				st.MinSuccessInterval = r.IntervalSec
			}
		case "rate_limited":
			st.RateLimited++
			if r.IntervalSec >= 0 && r.IntervalSec > st.MaxLimitedInterval {
				st.MaxLimitedInterval = r.IntervalSec
			}
		default:
			st.Errors++
		}
		if r.Outcome == "success" || r.Outcome == "rate_limited" {
			if r.IntervalSec >= 0 {
				for i, b := range intervalBounds {
					if r.IntervalSec < b.hi {
						addBucket(&st.ByInterval[i], r.Outcome)
						break
					}
				}
			}
			for i, b := range sizeBounds {
				if r.InputTokens < b.hi {
					addBucket(&st.ByInputSize[i], r.Outcome)
					break
				}
			}
		}
	}
	for i := range st.ByInterval {
		finishBucket(&st.ByInterval[i])
	}
	for i := range st.ByInputSize {
		finishBucket(&st.ByInputSize[i])
	}
	sort.Slice(st.RetryAfterSeen, func(i, j int) bool {
		return st.RetryAfterSeen[i] < st.RetryAfterSeen[j]
	})
	// Recommended spacing: stay above every interval that still
	// produced a 429 (with margin), but no higher than needed.
	// With no 429 evidence, the fastest proven success interval
	// is the floor we know works.
	switch {
	case st.MaxLimitedInterval >= 0:
		st.RecommendedSpacing = math.Ceil(st.MaxLimitedInterval*1.25 + 2)
	case st.MinSuccessInterval >= 0:
		st.RecommendedSpacing = math.Ceil(st.MinSuccessInterval)
	}
	switch {
	case st.Samples >= 50:
		st.Confidence = "high"
	case st.Samples >= 15:
		st.Confidence = "medium"
	case st.Samples >= 1:
		st.Confidence = "low"
	}
	return st
}

func addBucket(b *Bucket, outcome string) {
	if outcome == "success" {
		b.Success++
	} else {
		b.RateLimited++
	}
}

func finishBucket(b *Bucket) {
	if n := b.Success + b.RateLimited; n > 0 {
		b.SuccessRate = float64(b.Success) / float64(n)
	}
}

// Report is the full /v1/limits + `claude limits` payload.
type Report struct {
	Source   string             `json:"source"` // self-measured; Claude exposes no reset times
	Overall  Stats              `json:"overall"`
	Accounts map[string]Stats   `json:"accounts"`
	Pacing   map[string]float64 `json:"current_spacing_sec,omitempty"`
	Note     string             `json:"note"`
}

func BuildReport(records []Record, spacing map[string]float64) Report {
	accounts := map[string]Stats{}
	seen := map[string]bool{}
	for _, r := range records {
		if !seen[r.Account] {
			seen[r.Account] = true
			accounts[r.Account] = Infer(records, r.Account)
		}
	}
	return Report{
		Source:   "self-measured from gateway attempts (Claude exposes no reset times on this account)",
		Overall:  Infer(records, ""),
		Accounts: accounts,
		Pacing:   spacing,
		Note: "Confidence grows with samples. Recommended spacing stays above " +
			"every interval that still produced a 429.",
	}
}

// ---- adaptive pacing ----

// Pacer spaces upstream sends per account. Requests queue (they
// wait for their slot) instead of failing. Spacing adapts: a 429
// widens it, sustained success relaxes it slowly toward the floor.
type Pacer struct {
	Initial time.Duration // first spacing (default 2s; no pre-pacing beyond a token gap)
	Min     time.Duration // floor when relaxing (default 0: proven success earns no wait)
	Max     time.Duration // ceiling after repeated 429s (default 60s)
	Enabled bool

	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error

	mu      sync.Mutex
	last    map[string]time.Time // last reserved send slot per account
	success map[string]time.Time // last successful send per bucket
	limited map[string]time.Time // last 429 observation (dedupe retries)
	cool    map[string]time.Time // quiet cooldown deadline after a 429
	spacing map[string]time.Duration
	floor   map[string]time.Duration // modest large-context floor, relearned live
	streak  map[string]int
}

func configSeconds(env, key string, def int) time.Duration {
	for _, raw := range []string{os.Getenv(env), config.Get(key)} {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n >= 0 {
			return time.Duration(n) * time.Second
		}
	}
	return time.Duration(def) * time.Second
}

// NewPacer builds a pacer from env/config. CLAUDE_PACING=off or
// pacing=off disables; pacing_initial_seconds / _min_ / _max_
// tune the bounds.
func NewPacer() *Pacer {
	enabled := true
	for _, raw := range []string{os.Getenv("CLAUDE_PACING"), config.Get("pacing")} {
		if v := strings.ToLower(strings.TrimSpace(raw)); v == "off" || v == "none" || v == "0" {
			enabled = false
		}
	}
	return &Pacer{
		Initial: configSeconds("CLAUDE_PACING_INITIAL_SECONDS", "pacing_initial_seconds", 2),
		Min:     configSeconds("CLAUDE_PACING_MIN_SECONDS", "pacing_min_seconds", 0),
		Max:     configSeconds("CLAUDE_PACING_MAX_SECONDS", "pacing_max_seconds", 60),
		Enabled: enabled,
	}
}

func (p *Pacer) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Pacer) sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (p *Pacer) initLocked() {
	if p.last == nil {
		p.last = map[string]time.Time{}
		p.success = map[string]time.Time{}
		p.limited = map[string]time.Time{}
		p.cool = map[string]time.Time{}
		p.spacing = map[string]time.Duration{}
		p.floor = map[string]time.Duration{}
		p.streak = map[string]int{}
	}
	if p.Initial < 0 {
		p.Initial = 2 * time.Second
	}
	if p.Min < 0 {
		p.Min = 0
	}
	if p.Max < p.Initial {
		// Never leave Max below Initial (an Initial above
		// 60s used to end up with Max=60s < Initial).
		p.Max = p.Initial
		if p.Max < 60*time.Second {
			p.Max = 60 * time.Second
		}
	}
}

// Spacing returns the account's current learned spacing.
func (p *Pacer) Spacing(account string) time.Duration {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	if s, ok := p.spacing[account]; ok {
		return s
	}
	return p.Initial
}

// Spacings snapshots every known account's spacing in seconds.
func (p *Pacer) Spacings() map[string]float64 {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	out := map[string]float64{}
	for a, s := range p.spacing {
		out[a] = s.Seconds()
	}
	return out
}

// nextSlotLocked computes the earliest next send slot. Both
// bases count: the last success AND the last reserved slot.
// Using the success alone once one existed handed concurrent
// requests the same slot (the reservation Wait had just made
// was ignored), firing them together into the burst limiter.
// Caller holds p.mu and has called initLocked.
func (p *Pacer) nextSlotLocked(account string, now time.Time) time.Time {
	spacing := p.Initial
	if s, ok := p.spacing[account]; ok {
		spacing = s
	}
	slot := now
	for _, base := range []time.Time{p.success[account], p.last[account]} {
		if base.IsZero() {
			continue
		}
		if earliest := base.Add(spacing); earliest.After(slot) {
			slot = earliest
		}
	}
	// Quiet cooldown: after a 429 no attempt may leave before
	// the deadline; retries inside the window only extend it.
	if cd, ok := p.cool[account]; ok && cd.After(slot) {
		slot = cd
	}
	return slot
}

// Estimate reports how long Wait would block right now, without
// reserving a slot. The pool uses it to prefer a ready account
// over queueing behind a long learned spacing (live 2026-12-24:
// a near-limit account with 60s spacing was picked first and a
// tiny request waited 25s before failing over to a free account).
func (p *Pacer) Estimate(account string) time.Duration {
	if p == nil || !p.Enabled {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	now := p.now()
	return p.nextSlotLocked(account, now).Sub(now)
}

// Wait reserves the account's next send slot and waits until it.
// Concurrent requests queue in reservation order. Returns how long
// it waited. The first send on an account never waits.
func (p *Pacer) Wait(ctx context.Context, account string) (time.Duration, error) {
	if p == nil || !p.Enabled {
		return 0, nil
	}
	p.mu.Lock()
	p.initLocked()
	now := p.now()
	slot := p.nextSlotLocked(account, now)
	p.last[account] = slot
	p.mu.Unlock()
	wait := slot.Sub(now)
	if err := p.sleep(ctx, wait); err != nil {
		return wait, err
	}
	return wait, nil
}

// MarkSent records a send that already waited elsewhere (429
// retry backoff), so pacing does not add a second wait on top.
func (p *Pacer) MarkSent(account string) {
	if p == nil || !p.Enabled {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	// Deliberately do not move the pacing base: a 429 retry that
	// already waited its backoff must not stack a fresh spacing
	// wait on the next request. Observe(success) moves the base.
	_ = account
}

// ObserveSized is Observe plus context-size learning.
// Comparable gateways send immediately and cool down after a
// 429, but they ride OAuth/API buckets; the claude.ai web
// burst bucket rejects a second large-context send seconds
// later (live 2026-12-22: delta at +1s and +5s both 429 on
// both accounts, rotation recap also 429, no-floor run timed
// out at 5m vs 2m03s with pacing). So a modest floor stays:
// 12s / 15s / 20s by effective size, far below the old
// 20-40s, and only a real 429 widens beyond it.
func (p *Pacer) ObserveSized(account, outcome string, promptChars int) {
	p.Observe(account, outcome)
	if p == nil || !p.Enabled || outcome != "success" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	if promptChars < 10000 {
		delete(p.floor, account)
		return
	}
	floor := 12 * time.Second
	if promptChars >= 25000 {
		floor = 15 * time.Second
	}
	if promptChars >= 40000 {
		floor = 20 * time.Second
	}
	p.floor[account] = floor
	if p.spacing[account] < floor {
		p.spacing[account] = floor
	}
}

// Observe feeds one attempt outcome back into the spacing.
// A 429 doubles the spacing (minimum 10s, capped at Max; when
// the gap since the last success is known and larger, spacing
// learns gap+5s instead) and is deduplicated
// for 20s so in-gateway retries of one request cannot explode
// the spacing. Every success relaxes
// spacing by 50% toward the floor (browser-shaped successes are
// the ground truth) and moves the pacing base.
func (p *Pacer) Observe(account, outcome string) {
	if p == nil || !p.Enabled {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.initLocked()
	cur := p.Initial
	if s, ok := p.spacing[account]; ok {
		cur = s
	}
	now := p.now()
	switch outcome {
	case "rate_limited":
		if last, ok := p.limited[account]; ok && now.Sub(last) < 20*time.Second {
			return
		}
		_, seen := p.limited[account]
		p.limited[account] = now
		p.streak[account] = 0
		next := cur * 2
		_ = seen
		if next < 10*time.Second {
			next = 10 * time.Second
		}
		if succ, ok := p.success[account]; ok {
			if gap := now.Sub(succ); gap+5*time.Second > next && gap <= 50*time.Second {
				// 429 at gap G proves safe spacing > G; learn
				// G+5, capped by Max below.
				next = gap + 5*time.Second
			}
		}
		if cd := now.Add(30 * time.Second); cd.After(p.cool[account]) {
			p.cool[account] = cd
		}
		if next > p.Max {
			next = p.Max
		}
		p.spacing[account] = next
	case "success":
		// Never move either base backwards: a success landing
		// while a later slot is already reserved must not
		// erase that reservation from the queue.
		if now.After(p.success[account]) {
			p.success[account] = now
		}
		_ = cur
		if now.After(p.last[account]) {
			p.last[account] = now
		}
		delete(p.limited, account)
		p.streak[account]++
		next := time.Duration(float64(cur) * 0.5)
		if next < p.Min {
			next = p.Min
		}
		if next < p.floor[account] {
			next = p.floor[account]
		}
		p.spacing[account] = next
	}
}
