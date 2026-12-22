package accounts

import (
	"strconv"
	"sync"
	"testing"

	"claude/internal/config"
)

// Concurrent MarkUsed calls (parallel gateway sessions, or CLI +
// gateway) hand out unique sequence numbers and lose no state.
func TestMarkUsedConcurrent(t *testing.T) {
	setupHome(t, "a", "b")
	const writers = 20
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "a"
			if i%2 == 1 {
				name = "b"
			}
			MarkUsed(name)
		}(i)
	}
	wg.Wait()
	if got := config.Get("pool_seq_counter"); got != strconv.Itoa(writers) {
		t.Fatalf("pool_seq_counter = %q, want %d", got, writers)
	}
	seqA, _ := strconv.Atoi(config.Get("pool_seq_a"))
	seqB, _ := strconv.Atoi(config.Get("pool_seq_b"))
	if seqA == 0 || seqB == 0 || seqA == seqB {
		t.Fatalf("seq a=%d b=%d, want distinct non-zero", seqA, seqB)
	}
	if seqA > writers || seqB > writers {
		t.Fatalf("seq out of range: a=%d b=%d", seqA, seqB)
	}
	// Pool still picks the least recently used of the two.
	p := &Pool{}
	want := "a"
	if seqB < seqA {
		want = "b"
	}
	if got := p.Pick(map[string]bool{}); got != want {
		t.Fatalf("pick = %s, want LRU %s (seq a=%d b=%d)", got, want, seqA, seqB)
	}
}
