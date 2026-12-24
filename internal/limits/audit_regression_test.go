package limits

// Regression tests converted from the 2026-12-24 audit bug tests
// (C-11, C-19): assertions inverted, PASS means fixed behaviour.

import (
	"context"
	"testing"
	"time"
)

// C-11: after a success, concurrent Waits still queue in
// reservation order instead of sharing one slot; Estimate agrees
// with the slot Wait would reserve.
func TestRegressionPacerConcurrentQueuesAfterSuccess(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	p := &Pacer{Enabled: true, Initial: 10 * time.Second, Max: 60 * time.Second,
		Now:   func() time.Time { return now },
		Sleep: func(context.Context, time.Duration) error { return nil }}

	// Control: before any success the second Wait queues.
	w1, _ := p.Wait(context.Background(), "a")
	w2, _ := p.Wait(context.Background(), "a")
	if w1 != 0 || w2 != 10*time.Second {
		t.Fatalf("control: w1=%v w2=%v, want 0 and 10s", w1, w2)
	}

	p.Observe("a", "success") // spacing relaxes 10s -> 5s
	est := p.Estimate("a")
	w3, _ := p.Wait(context.Background(), "a")
	w4, _ := p.Wait(context.Background(), "a")
	if w4 != w3+p.Spacing("a") {
		t.Fatalf("requests after success must queue one spacing apart: w3=%v w4=%v spacing=%v", w3, w4, p.Spacing("a"))
	}
	if est != w3 {
		t.Fatalf("Estimate %v must match the slot Wait reserved %v", est, w3)
	}
	// The pre-success reservation (w2 at +10s) must not be
	// overtaken: the next slot is behind it.
	if w3 <= w2 {
		t.Fatalf("post-success slot %v overtook reserved slot %v", w3, w2)
	}
}

// C-19: Max is never left below Initial by initLocked.
func TestRegressionPacerMaxAtLeastInitial(t *testing.T) {
	p := &Pacer{Enabled: true, Initial: 90 * time.Second}
	p.Spacing("a") // triggers initLocked
	if p.Max < p.Initial {
		t.Fatalf("Max %v < Initial %v", p.Max, p.Initial)
	}
	// An explicit larger Max is kept; a smaller one is raised.
	p2 := &Pacer{Enabled: true, Initial: 10 * time.Second, Max: 30 * time.Second}
	p2.Spacing("a")
	if p2.Max != 30*time.Second {
		t.Fatalf("explicit Max changed: %v", p2.Max)
	}
}
