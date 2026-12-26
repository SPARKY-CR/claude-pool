package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"claude/internal/health"
	"claude/internal/limits"
	"claude/internal/render"
	"claude/internal/transport"
)

// AccountsHealth validates every pooled account read-only
// (organizations + bootstrap, no chat quota) and prints a table:
//
//	claude accounts [--json] [--account name]
//	claude health   [--json] [--account name]
//
// Status is ok | invalid | limited | cloudflare | network. An
// invalid account is skipped by the pool until a later check
// finds it valid again. Email is shown locally; no cookie is printed.
func AccountsHealth(args []string, account, proxy string) error {
	jsonOut := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			jsonOut = true
		case args[i] == "--account" && i+1 < len(args):
			i++
			account = args[i]
		case strings.HasPrefix(args[i], "--account="):
			account = strings.TrimPrefix(args[i], "--account=")
		default:
			return fmt.Errorf("usage: claude accounts [--json] [--account name]")
		}
	}
	names := transport.ListAccounts()
	if account != "" {
		found := false
		for _, n := range names {
			if n == account {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("account '%s' not found; run setup first", account)
		}
		names = []string{account}
	}
	if len(names) == 0 {
		return fmt.Errorf("no accounts saved; run setup first")
	}
	var records []limits.Record
	if store := limits.NewStore(); store != nil {
		records = store.Load()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	fmt.Fprintf(os.Stderr, "Checking %d account(s), read-only (no chat quota)...\n", len(names))
	results := health.CheckAll(ctx, health.RealProbe(proxy), names, 15*time.Second, records)
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"accounts": results,
			"summary":  health.Summary(results),
			"note":     "read-only check (organizations + bootstrap); no chat quota spent",
		})
	}
	printBanner("Claude accounts", "Read-only check (organizations + bootstrap); no chat quota spent.")
	fmt.Println("Global proxy:", disp(transport.ProxyStatus()))
	if render.Width() < 100 {
		for _, r := range results {
			fmt.Printf("%s  %s\n", disp(r.Account), disp(r.Status))
			fmt.Printf("  email   %s\n", disp(orDash(r.Email)))
			fmt.Printf("  model   %s\n", disp(orDash(r.DefaultModel)))
			fmt.Printf("  limits  %s\n", disp(windowsText(r.Windows)))
			fmt.Printf("  success %s   failure %s\n", timeText(r.LastSuccess), timeText(r.LastFailure))
			if r.Reason != "" && r.Status != "ok" {
				fmt.Printf("  reason  %s\n", disp(r.Reason))
			}
		}
	} else {
		fmt.Printf("%-14s %-11s %-24s %-28s %-17s %s\n",
			"ACCOUNT", "STATUS", "DEFAULT MODEL", "LIMIT WINDOWS", "LAST SUCCESS", "LAST FAILURE")
		for _, r := range results {
			fmt.Printf("%-14s %-11s %-24s %-28s %-17s %s\n",
				disp(trunc(r.Account, 14)), disp(r.Status), disp(orDash(trunc(r.DefaultModel, 24))),
				disp(trunc(windowsText(r.Windows), 28)), timeText(r.LastSuccess), timeText(r.LastFailure))
			if r.Email != "" {
				fmt.Printf("%-14s email %s\n", "", disp(r.Email))
			}
			if r.Reason != "" && r.Status != "ok" {
				fmt.Printf("%-14s %s\n", "", disp(r.Reason))
			}
		}
	}
	summary := health.Summary(results)
	fmt.Printf("\nSummary: ok %d, invalid %d, limited %d, cloudflare %d, network %d\n",
		summary["ok"], summary["invalid"], summary["limited"],
		summary["cloudflare"], summary["network"])
	if summary["network"] > 0 {
		fmt.Println("Network timeout reaching claude.ai: check connection/VPN, set the global proxy: claude proxy socks5h://host:port, or enable the sidecar: " + sidecarHintText())
	}
	if summary["cloudflare"] > 0 {
		fmt.Println("Cloudflare-blocked: retry with --warp auto (local WARP proxy), --proxy socks5h://host:port or --impersonate http://127.0.0.1:8790")
		fmt.Println("WARP: " + disp(transport.WarpStatus()))
	}
	if summary["invalid"] > 0 {
		fmt.Println("Invalid accounts are skipped by the pool until a check finds them valid again.")
		fmt.Println("Fix one with: " + SelfCmd() + " setup")
	}
	return nil
}

func windowsText(ws []health.Window) string {
	if len(ws) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(ws))
	for _, w := range ws {
		part := fmt.Sprintf("%s %.0f%%", w.Name, w.Utilization*100)
		if w.ResetsAt > 0 {
			part += " reset " + time.Unix(w.ResetsAt, 0).Format("01-02 15:04")
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func timeText(unix int64) string {
	if unix <= 0 {
		return "-"
	}
	return time.Unix(unix, 0).Format("2006-01-02 15:04")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func trunc(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
