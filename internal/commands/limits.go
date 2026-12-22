package commands

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"claude/internal/config"
	"claude/internal/limits"
)

// printProjectHealth shows Claude Projects mode state recorded
// by the gateway: header size/hash, seeding and fallback count.
func printProjectHealth() {
	b, err := os.ReadFile(filepath.Join(config.Home(), ".claude_gateway_project_health"))
	if err != nil {
		return
	}
	var list []struct {
		Account     string `json:"account"`
		HeaderHash  string `json:"header_hash"`
		HeaderChars int    `json:"header_chars"`
		Seeded      bool   `json:"seeded"`
		Fallbacks   int    `json:"fallbacks"`
		LastError   string `json:"last_error"`
		UpdatedAt   int64  `json:"updated_at"`
	}
	if json.Unmarshal(b, &list) != nil || len(list) == 0 {
		return
	}
	fmt.Println("\nClaude Projects mode:")
	for _, h := range list {
		state := "ok"
		if h.LastError != "" {
			state = "fallback: " + h.LastError
		}
		fmt.Printf("  %-12s header %s %d chars, seeded %v, fallbacks %d, %s\n",
			h.Account, h.HeaderHash, h.HeaderChars, h.Seeded, h.Fallbacks, state)
	}
}

// Limits prints the self-measured rate-limit picture from gateway
// telemetry: Claude's free web account exposes no reset times, so
// these numbers come from our own recorded attempts.
//
//	claude limits
func Limits() error {
	store := limits.NewStore()
	if store == nil {
		return fmt.Errorf("telemetry is disabled (CLAUDE_TELEMETRY_PATH=off)")
	}
	records := store.Load()
	report := limits.BuildReport(records, nil)
	fmt.Println("Rate limits")
	fmt.Println("-----------")
	fmt.Println("Exact windows come from Claude itself (message_limit); spacing is self-measured.")
	printProjectHealth()
	if report.Overall.Samples == 0 {
		fmt.Println("\nNo attempts recorded yet. Next: " + SelfCmd() + " serve, send one message, then " + SelfCmd() + " limits")
		return nil
	}
	names := make([]string, 0, len(report.Accounts))
	for name := range report.Accounts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		st := report.Accounts[name]
		fmt.Printf("\nAccount %s\n", name)
		fmt.Printf("  Samples        %d (success %d, rate limited %d, errors %d)\n",
			st.Samples, st.Successes, st.RateLimited, st.Errors)
		fmt.Printf("  Confidence     %s\n", st.Confidence)
		if st.MinSuccessInterval >= 0 {
			fmt.Printf("  Fastest ok gap %.0fs between sends\n", st.MinSuccessInterval)
		}
		if st.MaxLimitedInterval >= 0 {
			fmt.Printf("  Slowest 429    %.0fs gap still rate limited\n", st.MaxLimitedInterval)
		}
		if st.RecommendedSpacing > 0 {
			fmt.Printf("  Safe spacing   about %.0fs between sends\n", st.RecommendedSpacing)
		}
		if len(st.RetryAfterSeen) > 0 {
			fmt.Printf("  Retry-After    %v seconds (as sent by Claude)\n", st.RetryAfterSeen)
		}
		if len(st.LastLimitWindows) > 0 {
			loc := time.FixedZone("IRST", 3*3600+1800) // Asia/Tehran, no tzdata needed
			fmt.Printf("  Claude windows (message_limit, %s):\n", st.LastLimitAt)
			for _, w := range st.LastLimitWindows {
				reset := "unknown"
				if w.ResetsAt > 0 {
					reset = time.Unix(w.ResetsAt, 0).In(loc).Format("2006-01-02 15:04:05 MST")
				}
				fmt.Printf("    %-8s used %.1f%%  resets %s\n", w.Name, w.Utilization*100, reset)
			}
		}
		fmt.Println("  By gap between sends:")
		for _, b := range st.ByInterval {
			if b.Success+b.RateLimited == 0 {
				continue
			}
			fmt.Printf("    %-8s success %d, limited %d (%.0f%% ok)\n",
				b.Label, b.Success, b.RateLimited, b.SuccessRate*100)
		}
		fmt.Println("  By input size:")
		for _, b := range st.ByInputSize {
			if b.Success+b.RateLimited == 0 {
				continue
			}
			fmt.Printf("    %-10s success %d, limited %d (%.0f%% ok)\n",
				b.Label, b.Success, b.RateLimited, b.SuccessRate*100)
		}
	}
	return nil
}
