package health

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/limits"
	"claude/internal/transport"
)

func setupHome(t *testing.T, names ...string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(home, ".claude_session_key_"+n), []byte("fake"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestClassifyAllStatuses(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{nil, accounts.HealthOK},
		{&transport.Error{Status: 401, Msg: "invalid"}, accounts.HealthInvalid},
		{&transport.Error{Status: 403, Msg: "invalid", AuthInvalid: true}, accounts.HealthInvalid},
		// Bare 403 (WAF/network) and generic "invalid" wording
		// are not proof the cookie died.
		{&transport.Error{Status: 403, Msg: "forbidden"}, accounts.HealthNetwork},
		{&transport.Error{Status: 403, Msg: "invalid model"}, accounts.HealthNetwork},
		{&transport.Error{Status: 403, Msg: "Cloudflare blocked"}, accounts.HealthCloudflare},
		{&transport.Error{Status: 403, CF: true, Msg: "blocked"}, accounts.HealthCloudflare},
		{&transport.Error{Status: 429, Msg: "limited"}, accounts.HealthLimited},
		{&transport.Error{Status: 0, Msg: "Network error"}, accounts.HealthNetwork},
		{&transport.Error{Status: 503, Msg: "server"}, accounts.HealthNetwork},
		{context.DeadlineExceeded, accounts.HealthNetwork},
		{errors.New("boom"), accounts.HealthNetwork},
	}
	for _, c := range cases {
		if got, _ := Classify(c.err); got != c.want {
			t.Errorf("Classify(%v) = %s, want %s", c.err, got, c.want)
		}
	}
}

func TestCheckAllFakeAccountsAllStatuses(t *testing.T) {
	setupHome(t, "ok1", "bad1", "lim1", "cf1", "net1")
	statuses := map[string]string{
		"ok1": accounts.HealthOK, "bad1": accounts.HealthInvalid,
		"lim1": accounts.HealthLimited, "cf1": accounts.HealthCloudflare,
		"net1": accounts.HealthNetwork,
	}
	probe := func(ctx context.Context, account string) Result {
		return Result{Account: account, Status: statuses[account],
			DefaultModel: "claude-sonnet-5-6", CheckedAt: time.Now().Unix()}
	}
	records := []limits.Record{
		{TS: 1700000000000, Account: "ok1", Outcome: "success",
			LimitWindows: []limits.Window{{Name: "5h", Utilization: 0.2, ResetsAt: 1700003600}}},
		{TS: 1700001000000, Account: "bad1", Outcome: "error", Status: 401},
	}
	results := CheckAll(context.Background(), probe,
		[]string{"ok1", "bad1", "lim1", "cf1", "net1"}, time.Second, records)
	if len(results) != 5 {
		t.Fatalf("results = %d", len(results))
	}
	for _, r := range results {
		if r.Status != statuses[r.Account] {
			t.Errorf("%s status = %s", r.Account, r.Status)
		}
		if accounts.HealthOf(r.Account).Status != r.Status {
			t.Errorf("%s not persisted", r.Account)
		}
	}
	summary := Summary(results)
	for _, s := range []string{"ok", "invalid", "limited", "cloudflare", "network"} {
		if summary[s] != 1 {
			t.Errorf("summary[%s] = %d", s, summary[s])
		}
	}
	// Telemetry enrichment: windows + last success/failure.
	if len(results[0].Windows) != 1 || results[0].Windows[0].Source != "message_limit" {
		t.Errorf("ok1 windows = %+v", results[0].Windows)
	}
	if results[0].LastSuccess == 0 || results[1].LastFailure == 0 {
		t.Errorf("last success/failure not enriched: %+v %+v", results[0], results[1])
	}
	// Invalid is benched in the pool; others are not.
	pool := &accounts.Pool{}
	for i := 0; i < 10; i++ {
		got := pool.Pick(map[string]bool{})
		if got == "bad1" || got == "" {
			t.Fatalf("pool picked %q", got)
		}
		accounts.MarkUsed(got)
	}
	// A later valid check readmits it automatically.
	probeOK := func(ctx context.Context, account string) Result {
		return Result{Account: account, Status: accounts.HealthOK, CheckedAt: time.Now().Unix()}
	}
	res := Check(context.Background(), probeOK, "bad1", nil)
	if res.Previous != accounts.HealthInvalid || accounts.IsInvalid("bad1") {
		t.Fatalf("readmission failed: %+v", res)
	}
	if got := pool.Pick(map[string]bool{"ok1": true, "lim1": true, "cf1": true, "net1": true}); got != "bad1" {
		t.Fatalf("readmitted account not pickable: %q", got)
	}
}

func TestCachedAndInterval(t *testing.T) {
	setupHome(t, "a1")
	accounts.MarkHealth("a1", accounts.HealthInvalid, "cookie invalid", "claude-sonnet-5-6", time.Now())
	cached := Cached([]string{"a1"}, nil)
	if len(cached) != 1 || cached[0].Status != accounts.HealthInvalid ||
		cached[0].DefaultModel != "claude-sonnet-5-6" || cached[0].LastFailure == 0 {
		t.Fatalf("cached = %+v", cached)
	}
	t.Setenv("CLAUDE_ACCOUNT_HEALTH_INTERVAL_MINUTES", "off")
	if Interval() != 0 {
		t.Fatal("off should disable periodic checks")
	}
	t.Setenv("CLAUDE_ACCOUNT_HEALTH_INTERVAL_MINUTES", "5")
	if Interval() != 5*time.Minute {
		t.Fatalf("interval = %v", Interval())
	}
}

func TestNextCheckDelayInvalidRechecksSooner(t *testing.T) {
	ok := []Result{{Status: accounts.HealthOK}}
	bad := []Result{{Status: accounts.HealthOK}, {Status: accounts.HealthInvalid}}
	if got := NextCheckDelay(ok, 15*time.Minute); got != 15*time.Minute {
		t.Fatalf("ok delay = %v, want interval", got)
	}
	if got := NextCheckDelay(bad, 15*time.Minute); got != 2*time.Minute {
		t.Fatalf("invalid delay = %v, want 2m", got)
	}
	// A shorter configured interval still wins; disabled stays off;
	// empty results use the interval (no busy loop).
	if got := NextCheckDelay(bad, time.Minute); got != time.Minute {
		t.Fatalf("short interval delay = %v", got)
	}
	if got := NextCheckDelay(bad, 0); got != 0 {
		t.Fatalf("disabled delay = %v", got)
	}
	if got := NextCheckDelay(nil, 15*time.Minute); got != 15*time.Minute {
		t.Fatalf("empty delay = %v", got)
	}
	// Cloudflare/network alone do not trigger the fast recheck.
	cf := []Result{{Status: accounts.HealthCloudflare}, {Status: accounts.HealthNetwork}}
	if got := NextCheckDelay(cf, 15*time.Minute); got != 15*time.Minute {
		t.Fatalf("cf/network delay = %v", got)
	}
}
