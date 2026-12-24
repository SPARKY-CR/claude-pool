package limits

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func rec(account, outcome string, interval float64, tokens int) Record {
	return Record{
		Version: TelemetryVersion,
		TS:      1700000000000, Account: account, Mode: "delta",
		Outcome: outcome, IntervalSec: interval, InputTokens: tokens,
		RetryAfterSec: -1, FirstTokenMs: -1,
	}
}

func TestInferBurstWindow(t *testing.T) {
	records := []Record{
		rec("a1", "success", -1, 500),
		rec("a1", "rate_limited", 18, 600), // success then 429 at 18s
		rec("a1", "success", 25, 600),
		rec("a1", "success", 30, 20000),
		rec("a1", "rate_limited", 8, 300),
		rec("a2", "success", 3, 100),
	}
	st := Infer(records, "a1")
	if st.Samples != 5 || st.Successes != 3 || st.RateLimited != 2 {
		t.Fatalf("counts: %+v", st)
	}
	if st.MinSuccessInterval != 25 || st.MaxLimitedInterval != 18 {
		t.Fatalf("intervals: min-ok=%v max-429=%v", st.MinSuccessInterval, st.MaxLimitedInterval)
	}
	// Above the slowest 429 gap (18s) with margin.
	if st.RecommendedSpacing != 25 {
		t.Fatalf("recommended=%v want 25", st.RecommendedSpacing)
	}
	if st.Confidence != "low" {
		t.Fatalf("confidence=%s", st.Confidence)
	}
	// 10-20s bucket: one 429, no success.
	for _, b := range st.ByInterval {
		if b.Label == "10-20s" && (b.RateLimited != 1 || b.SuccessRate != 0) {
			t.Fatalf("bucket 10-20s: %+v", b)
		}
		if b.Label == "20-40s" && b.Success != 2 {
			t.Fatalf("bucket 20-40s: %+v", b)
		}
	}
	for _, b := range st.ByInputSize {
		if b.Label == "10-50k tok" && b.Success != 1 {
			t.Fatalf("size bucket: %+v", b)
		}
	}
	rep := BuildReport(records, map[string]float64{"a1": 20})
	if rep.Overall.Samples != 6 || rep.Accounts["a2"].Samples != 1 {
		t.Fatalf("report: %+v", rep.Overall)
	}
}

func TestStoreAppendCapsAndIntervals(t *testing.T) {
	dir := t.TempDir()
	store := &Store{Path: filepath.Join(dir, "telemetry.json")}
	base := int64(1700000000000)
	for i := 0; i < 3; i++ {
		r := rec("a1", "success", 0, 100)
		r.TS = base + int64(i)*20000
		store.Append(r)
	}
	records := store.Load()
	if len(records) != 3 {
		t.Fatalf("records=%d", len(records))
	}
	if records[0].IntervalSec != -1 || records[1].IntervalSec != 20 || records[2].IntervalSec != 20 {
		t.Fatalf("intervals: %v %v %v",
			records[0].IntervalSec, records[1].IntervalSec, records[2].IntervalSec)
	}
	info, err := os.Stat(store.Path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("perms: %v %v", info, err)
	}
}

func TestPacerAdaptiveSpacing(t *testing.T) {
	p := &Pacer{Initial: 20 * time.Second, Min: 8 * time.Second,
		Max: 60 * time.Second, Enabled: true}
	if got := p.Spacing("a1"); got != 20*time.Second {
		t.Fatalf("initial spacing %v", got)
	}
	p.Observe("a1", "rate_limited")
	if got := p.Spacing("a1"); got != 40*time.Second {
		t.Fatalf("after 429 spacing %v want 40s", got)
	}
	// Sustained success relaxes slowly, never below floor.
	for i := 0; i < 200; i++ {
		p.Observe("a1", "success")
	}
	if got := p.Spacing("a1"); got != 8*time.Second {
		t.Fatalf("relaxed spacing %v want floor 8s", got)
	}
	// Repeated 429 caps at Max (advance clock past dedupe window).
	now := time.Unix(1700000000, 0)
	p.Now = func() time.Time { now = now.Add(30 * time.Second); return now }
	for i := 0; i < 40; i++ {
		p.Observe("a1", "rate_limited")
	}
	if got := p.Spacing("a1"); got != 60*time.Second {
		t.Fatalf("capped spacing %v", got)
	}
}

func TestPacerQueueFakeClock(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var slept []time.Duration
	p := &Pacer{Initial: 20 * time.Second, Min: 8 * time.Second,
		Max: 300 * time.Second, Enabled: true,
		Now: func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error {
			slept = append(slept, d)
			now = now.Add(d)
			return nil
		}}
	ctx := context.Background()
	// First send never waits; second queues a full spacing;
	// a different account is independent.
	if w, _ := p.Wait(ctx, "a1"); w != 0 {
		t.Fatalf("first wait %v", w)
	}
	if w, _ := p.Wait(ctx, "a1"); w != 20*time.Second {
		t.Fatalf("second wait %v want 20s", w)
	}
	if w, _ := p.Wait(ctx, "a2"); w != 0 {
		t.Fatalf("other account wait %v", w)
	}
	// After time passes beyond spacing, no wait.
	now = now.Add(time.Minute)
	if w, _ := p.Wait(ctx, "a1"); w != 0 {
		t.Fatalf("later wait %v", w)
	}
	if len(slept) != 1 {
		t.Fatalf("sleeps %v", slept)
	}
}

func TestPacerPerModelBucketKeys(t *testing.T) {
	p := &Pacer{Initial: 20 * time.Second, Min: 8 * time.Second, Max: 300 * time.Second, Enabled: true}
	now := time.Unix(1000, 0)
	p.Now = func() time.Time { return now }
	p.Sleep = func(ctx context.Context, d time.Duration) error { return nil }
	// Sonnet send, then Haiku must not wait behind Sonnet.
	if w, _ := p.Wait(context.Background(), "test|sonnet"); w != 0 {
		t.Fatalf("first sonnet waited %v", w)
	}
	if w, _ := p.Wait(context.Background(), "test|haiku"); w != 0 {
		t.Fatalf("haiku queued behind sonnet: %v", w)
	}
	if w, _ := p.Wait(context.Background(), "test|sonnet"); w != 20*time.Second {
		t.Fatalf("second sonnet should wait spacing, got %v", w)
	}
	p.Observe("test|sonnet", "rate_limited")
	if p.Spacing("test|haiku") != 20*time.Second {
		t.Fatal("sonnet 429 widened haiku spacing")
	}
}

func TestInferIgnoresPreBrowserShapeRecords(t *testing.T) {
	old := rec("a1", "rate_limited", 139, 100)
	old.Version = 0
	st := Infer([]Record{old, rec("a1", "success", 3, 100)}, "a1")
	if st.Samples != 1 || st.RateLimited != 0 || st.RecommendedSpacing != 3 {
		t.Fatalf("stale telemetry leaked: %+v", st)
	}
}

func TestPacerDefaultsLowAndRelaxesFast(t *testing.T) {
	p := NewPacer()
	if p.Initial != 2*time.Second || p.Min != 0 {
		t.Fatalf("defaults initial=%v min=%v", p.Initial, p.Min)
	}
	p.Observe("a|sonnet", "rate_limited")
	if got := p.Spacing("a|sonnet"); got != 10*time.Second {
		t.Fatalf("fresh 429 spacing %v want 10s", got)
	}
	for i := 0; i < 3; i++ {
		p.Observe("a|sonnet", "success")
	}
	if got := p.Spacing("a|sonnet"); got != 1250*time.Millisecond {
		t.Fatalf("relaxed spacing %v want 1.25s", got)
	}
}

func TestPacerRetry429DoesNotExplodeSpacing(t *testing.T) {
	now := time.Unix(1700000000, 0)
	p := &Pacer{Initial: 3 * time.Second, Min: time.Second, Max: 120 * time.Second, Enabled: true,
		Now:   func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	p.Observe("a|sonnet", "success")
	now = now.Add(2 * time.Second)
	for i := 0; i < 4; i++ { // in-gateway retries of one request
		p.Observe("a|sonnet", "rate_limited")
		now = now.Add(3 * time.Second)
	}
	if got := p.Spacing("a|sonnet"); got > 62*time.Second {
		t.Fatalf("retry 429s exploded spacing to %v", got)
	}
	// Long after last success, no pacing wait stacks on top.
	now = now.Add(2 * time.Minute)
	if w, _ := p.Wait(context.Background(), "a|sonnet"); w != 0 {
		t.Fatalf("stale spacing wait %v", w)
	}
}

func TestPacerLargeContextModestFloor(t *testing.T) {
	p := &Pacer{Initial: 2 * time.Second, Min: 0,
		Max: 60 * time.Second, Enabled: true}
	p.ObserveSized("a|sonnet", "success", 30000)
	if got := p.Spacing("a|sonnet"); got != 15*time.Second {
		t.Fatalf("spacing after large success = %v, want 15s", got)
	}
	for i := 0; i < 3; i++ {
		p.ObserveSized("a|sonnet", "success", 30000)
	}
	if got := p.Spacing("a|sonnet"); got != 15*time.Second {
		t.Fatalf("spacing decayed below modest floor: %v", got)
	}
	p.ObserveSized("a|sonnet", "success", 100)
	p.Observe("a|sonnet", "success")
	if got := p.Spacing("a|sonnet"); got >= 15*time.Second {
		t.Fatalf("floor not cleared by small context: %v", got)
	}
}

func TestPacerCooldownQueuesAfter429(t *testing.T) {
	now := time.Unix(1700000000, 0)
	p := &Pacer{Initial: 3 * time.Second, Min: time.Second, Max: 300 * time.Second, Enabled: true,
		Now:   func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	p.ObserveSized("a|sonnet", "success", 26000)
	now = now.Add(90 * time.Second)
	p.Observe("a|sonnet", "rate_limited") // 429 at +90s gap
	if got := p.Spacing("a|sonnet"); got != 30*time.Second {
		t.Fatalf("learned spacing %v want 30s", got)
	}
	// Next send queues until cooldown (429+30s), no hammering.
	if w, _ := p.Wait(context.Background(), "a|sonnet"); w != 30*time.Second {
		t.Fatalf("cooldown wait %v want 30s", w)
	}
}

func TestPacerEstimateWithoutReserving(t *testing.T) {
	now := time.Unix(1700000000, 0)
	p := &Pacer{Initial: 2 * time.Second, Min: 0, Max: 60 * time.Second, Enabled: true,
		Now:   func() time.Time { return now },
		Sleep: func(ctx context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	p.ObserveSized("a|sonnet", "success", 45000) // 20s floor
	if got := p.Estimate("a|sonnet"); got != 20*time.Second {
		t.Fatalf("estimate %v want 20s", got)
	}
	if got := p.Estimate("b|sonnet"); got != 0 {
		t.Fatalf("fresh account estimate %v want 0", got)
	}
	now = now.Add(25 * time.Second)
	if got := p.Estimate("a|sonnet"); got != 0 {
		t.Fatalf("estimate after spacing %v want 0", got)
	}
}
