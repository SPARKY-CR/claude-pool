package accounts

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"claude/internal/config"
)

// Account health states recorded by read-only account checks.
// Only "invalid" benches an account in the pool: cloudflare and
// network failures are usually path problems, not a dead cookie,
// and limited accounts already have their own reset tracking.
const (
	HealthOK         = "ok"
	HealthInvalid    = "invalid"
	HealthLimited    = "limited"
	HealthCloudflare = "cloudflare"
	HealthNetwork    = "network"
	HealthUnknown    = "unknown"
)

// HealthState is the persisted result of the last account check.
// It contains no cookie, organization id or other secret.
type HealthState struct {
	Account      string `json:"account"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	DefaultModel string `json:"default_model,omitempty"`
	CheckedAt    int64  `json:"checked_at,omitempty"` // unix seconds
	LastSuccess  int64  `json:"last_success,omitempty"`
	LastFailure  int64  `json:"last_failure,omitempty"`
}

func validHealthStatus(s string) bool {
	switch s {
	case HealthOK, HealthInvalid, HealthLimited, HealthCloudflare, HealthNetwork:
		return true
	}
	return false
}

// HealthOf returns the persisted health state for name. Accounts
// never checked report unknown, so existing pools keep working
// until the first check runs.
func HealthOf(name string) HealthState {
	st := HealthState{Account: name, Status: config.Get("health_status_" + name)}
	if !validHealthStatus(st.Status) {
		st.Status = HealthUnknown
	}
	st.Reason = config.Get("health_reason_" + name)
	st.DefaultModel = config.Get("health_default_model_" + name)
	st.CheckedAt, _ = strconv.ParseInt(config.Get("health_checked_at_"+name), 10, 64)
	st.LastSuccess, _ = strconv.ParseInt(config.Get("health_last_success_"+name), 10, 64)
	st.LastFailure, _ = strconv.ParseInt(config.Get("health_last_failure_"+name), 10, 64)
	return st
}

// MarkHealth records one check result and returns the previous
// status, so callers can log transitions only. A successful check
// (ok or limited: the cookie works, quota is the only problem)
// stamps LastSuccess; invalid/cloudflare/network stamp
// LastFailure. Reason is flattened to one config-safe line.
func MarkHealth(name, status, reason, defaultModel string, at time.Time) string {
	if !validHealthStatus(status) {
		status = HealthNetwork
	}
	prev := HealthOf(name)
	if at.IsZero() {
		at = time.Now()
	}
	reason = strings.Join(strings.Fields(stripControls(reason)), " ")
	if len(reason) > 160 {
		reason = reason[:160]
		for len(reason) > 0 && !utf8.ValidString(reason) {
			reason = reason[:len(reason)-1]
		}
	}
	defaultModel = strings.Join(strings.Fields(stripControls(defaultModel)), " ")
	changes := map[string]string{
		"health_status_" + name:     status,
		"health_reason_" + name:     reason,
		"health_checked_at_" + name: strconv.FormatInt(at.Unix(), 10),
	}
	if defaultModel != "" {
		changes["health_default_model_"+name] = defaultModel
	}
	if status == HealthOK || status == HealthLimited {
		changes["health_last_success_"+name] = strconv.FormatInt(at.Unix(), 10)
	} else {
		changes["health_last_failure_"+name] = strconv.FormatInt(at.Unix(), 10)
	}
	config.LogSaveError("health state for "+name, config.SetMany(changes))
	return prev.Status
}

// ClearHealth forgets the recorded state (account removed or
// re-set-up with a fresh cookie).
func ClearHealth(name string) {
	config.LogSaveError("clearing health state for "+name, config.SetMany(map[string]string{
		"health_status_" + name:        "",
		"health_reason_" + name:        "",
		"health_default_model_" + name: "",
		"health_checked_at_" + name:    "",
		"health_last_success_" + name:  "",
		"health_last_failure_" + name:  "",
	}))
}

// IsInvalid reports whether the last check proved the cookie dead.
func IsInvalid(name string) bool {
	return HealthOf(name).Status == HealthInvalid
}

// stripControls removes C0/C1/DEL control characters (including
// ESC, so stored reasons can never inject terminal escapes when
// printed later) while keeping ordinary text intact.
func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return -1
		}
		return r
	}, s)
}
