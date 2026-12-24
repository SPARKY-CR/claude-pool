package config

import "testing"

// C-23: Update/SetMany must not mutate the caller's map, and
// invalid keys/values are an error instead of a silent drop.
func TestUpdateDoesNotMutateCallerMap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	changes := map[string]string{"pool": "on", "bad=key": "x"}
	if err := SetMany(changes); err == nil {
		t.Fatal("invalid key accepted silently")
	}
	if len(changes) != 2 || changes["bad=key"] != "x" {
		t.Fatalf("caller map mutated: %v", changes)
	}
	if Get("pool") != "" {
		t.Fatal("partial write happened despite the error")
	}
	// Control: a valid map is applied and left untouched.
	good := map[string]string{"pool": "on"}
	if err := SetMany(good); err != nil {
		t.Fatal(err)
	}
	if Get("pool") != "on" || len(good) != 1 {
		t.Fatalf("valid SetMany: pool=%q map=%v", Get("pool"), good)
	}
}

func TestUpdateRejectsInvalidValues(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, changes := range []map[string]string{
		{"": "x"},
		{"key\n": "x"},
		{"key": "line1\nline2"},
		{"key": "line1\rline2"},
	} {
		if err := SetMany(changes); err == nil {
			t.Fatalf("invalid change accepted: %q", changes)
		}
	}
	if err := Set("title_x", "a\nb"); err == nil {
		t.Fatal("newline value accepted via Set")
	}
	// Empty value still means delete (existing contract).
	if err := Set("pool", "on"); err != nil {
		t.Fatal(err)
	}
	if err := Set("pool", ""); err != nil || Get("pool") != "" {
		t.Fatalf("delete via empty value broke: %v %q", err, Get("pool"))
	}
}
