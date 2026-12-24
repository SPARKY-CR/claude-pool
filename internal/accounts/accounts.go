// Package accounts: seamless pool rotation, no primary account.
// Least-recently-used healthy account first; known-limited accounts are
// skipped until reset, then rejoin the pool automatically.
package accounts

import (
	"os"
	"strconv"
	"strings"
	"time"

	"claude/internal/config"
	"claude/internal/transport"
)

type Pool struct {
	OrderCfg string
	Now      func() time.Time
}

func (p *Pool) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}
func (p *Pool) Order() []string {
	saved := transport.ListAccounts()
	var order []string
	for _, n := range strings.Fields(p.OrderCfg) {
		if contains(saved, n) && !contains(order, n) {
			order = append(order, n)
		}
	}
	for _, n := range saved {
		if !contains(order, n) {
			order = append(order, n)
		}
	}
	return order
}
func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
func Enabled() bool {
	if v := config.Get("pool"); v == "on" {
		return true
	} else if v == "off" {
		return false
	}
	if v := config.Get("autoswitch"); v == "on" {
		return true
	} else if v == "off" {
		return false
	}
	return len(transport.ListAccounts()) > 1
}
func AutoswitchEnabled() bool {
	if Enabled() {
		return true
	}
	if v := config.Get("autoswitch"); v == "on" {
		return true
	} else if v == "off" {
		return false
	}
	return len(transport.ListAccounts()) > 1
}
func seq(name string) int {
	n, _ := strconv.Atoi(config.Get("pool_seq_" + name))
	return n
}
func LimitedUntil(name string) int64 {
	n, _ := strconv.ParseInt(config.Get("limited_until_"+name), 10, 64)
	return n
}

// LimitedMark is the recorded rate-limit state for one account.
// Source says where the reset time came from: "usage" (real usage
// endpoint), "retry_after" (upstream header), "guessed" (no data;
// short default) or "unknown" (mark written by an older version).
// Guessed/unknown marks are revalidated against the usage endpoint
// before they cause a skip that matters (see gateway).
type LimitedMark struct {
	Until    int64
	MarkedAt int64
	Source   string
}

func MarkOf(name string) LimitedMark {
	mark := LimitedMark{
		Until:  LimitedUntil(name),
		Source: config.Get("limited_source_" + name),
	}
	mark.MarkedAt, _ = strconv.ParseInt(config.Get("limited_marked_at_"+name), 10, 64)
	if mark.Until > 0 && mark.Source == "" {
		mark.Source = "unknown"
	}
	return mark
}

// GuessSeconds is how long a guessed limited mark lasts when no
// real reset time is known. Short on purpose: a guess must not
// bench an account for half an hour. Env/config:
// CLAUDE_LIMITED_GUESS_SECONDS / limited_guess_seconds.
func GuessSeconds() int64 {
	for _, raw := range []string{
		os.Getenv("CLAUDE_LIMITED_GUESS_SECONDS"),
		config.Get("limited_guess_seconds"),
	} {
		if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 300
}

// MarkLimited records a limited mark. until==0 means the reset is
// unknown and a short guessed mark is used.
func MarkLimited(name string, until int64) {
	source := "usage"
	if until == 0 {
		source = "guessed"
	}
	MarkLimitedWithSource(name, until, source)
}

func MarkLimitedWithSource(name string, until int64, source string) {
	if until == 0 {
		until = time.Now().Add(time.Duration(GuessSeconds()) * time.Second).Unix()
		if source == "" || source == "usage" {
			source = "guessed"
		}
	}
	if source == "" {
		source = "unknown"
	}
	config.LogSaveError("limited mark for "+name, config.SetMany(map[string]string{
		"limited_until_" + name:     strconv.FormatInt(until, 10),
		"limited_source_" + name:    source,
		"limited_marked_at_" + name: strconv.FormatInt(time.Now().Unix(), 10),
	}))
}

// ClearLimited removes a limited mark and its metadata.
func ClearLimited(name string) {
	config.LogSaveError("clearing limited mark for "+name, config.SetMany(map[string]string{
		"limited_until_" + name:     "",
		"limited_source_" + name:    "",
		"limited_marked_at_" + name: "",
	}))
}

// clearLimitedIf clears the mark only if it is still the exact
// mark observed (same until, already passed). The compare and
// the clear happen inside one locked config update, so a fresh
// mark written by another process between Pick's read and this
// clear is never erased (C-21).
func clearLimitedIf(name string, until, now int64) {
	config.LogSaveError("clearing limited mark for "+name, config.Update(func(cur map[string]string) map[string]string {
		curUntil, _ := strconv.ParseInt(cur["limited_until_"+name], 10, 64)
		if curUntil != until || curUntil > now {
			return nil // a newer mark replaced the observed one
		}
		return map[string]string{
			"limited_until_" + name:     "",
			"limited_source_" + name:    "",
			"limited_marked_at_" + name: "",
		}
	}))
}

// MarkUsed records name as most recently used. The counter bump and
// the per-account stamp are one locked config update, so concurrent
// CLI and gateway processes cannot hand out the same sequence number
// or lose each other's pool state.
func MarkUsed(name string) {
	config.LogSaveError("pool position for "+name, config.Update(func(cur map[string]string) map[string]string {
		c, _ := strconv.Atoi(cur["pool_seq_counter"])
		c++
		return map[string]string{
			"pool_seq_counter": strconv.Itoa(c),
			"pool_seq_" + name: strconv.Itoa(c),
		}
	}))
}
func MarkPosition(name string) {
	others := transport.ListAccounts()
	config.LogSaveError("pool position for "+name, config.Update(func(cur map[string]string) map[string]string {
		changes := map[string]string{"pool_seq_" + name: "0"}
		for _, other := range others {
			if other != name {
				if n, _ := strconv.Atoi(cur["pool_seq_"+other]); n < 1 {
					changes["pool_seq_"+other] = "1"
				}
			}
		}
		return changes
	}))
}

// Pick returns the least-recently-used healthy account not in tried.
// Accounts whose last health check proved the cookie invalid are
// skipped until a later check marks them valid again.
func (p *Pool) Pick(tried map[string]bool) string {
	now := p.now().Unix()
	best := ""
	bestSeq := 0
	for _, cand := range p.Order() {
		if tried[cand] || IsInvalid(cand) {
			continue
		}
		until := LimitedUntil(cand)
		if until > now {
			continue
		}
		if until > 0 {
			clearLimitedIf(cand, until, now) // reset passed; account rejoins
		}
		s := seq(cand)
		if best == "" || s < bestSeq {
			best, bestSeq = cand, s
		}
	}
	return best
}

// EarliestReset returns name and unix time of the soonest reset.
func (p *Pool) EarliestReset() (string, int64) {
	now := p.now().Unix()
	name := ""
	var earliest int64
	for _, cand := range p.Order() {
		until := LimitedUntil(cand)
		if until > now && (earliest == 0 || until < earliest) {
			earliest, name = until, cand
		}
	}
	return name, earliest
}
