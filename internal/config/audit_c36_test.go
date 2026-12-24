package config

import "testing"

// C-36: Snapshot reads every key in one pass (used by /list
// instead of two file reads per conversation).
func TestSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := Set("title_abc", "Hello"); err != nil {
		t.Fatal(err)
	}
	if err := Set("hidden_def", "1"); err != nil {
		t.Fatal(err)
	}
	snap := Snapshot()
	if snap["title_abc"] != "Hello" || snap["hidden_def"] != "1" {
		t.Fatalf("snapshot = %v", snap)
	}
	if snap["missing"] != "" {
		t.Fatal("missing key must read as empty")
	}
}
