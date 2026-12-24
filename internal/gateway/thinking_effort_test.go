package gateway

import "testing"

// Adaptive thinking without a budget must not be downgraded to low;
// explicit budgets keep their mapping.
func TestThinkingEffort(t *testing.T) {
	cases := []struct {
		budget int
		want   string
	}{
		{0, "medium"},     // adaptive, no budget
		{-1, "medium"},    // malformed negative budget
		{1, "low"},        // explicit tiny budget
		{3999, "low"},     // explicit small budget
		{4000, "medium"},  // boundary
		{15999, "medium"}, // below high
		{16000, "high"},   // boundary
		{100000, "high"},  // large budget
	}
	for _, c := range cases {
		if got := thinkingEffort(c.budget); got != c.want {
			t.Errorf("thinkingEffort(%d) = %q, want %q", c.budget, got, c.want)
		}
	}
}
