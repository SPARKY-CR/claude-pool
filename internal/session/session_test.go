package session

import (
	"strings"
	"testing"
)

func TestTranscriptCompatAndRecap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tr := &Transcript{}
	tr.Add("hello", "hi there")
	tr.Add("next", "answer")
	loaded := Load()
	if len(loaded.Pairs) != 2 || loaded.Pairs[0].User != "hello" {
		t.Fatalf("compat load failed: %+v", loaded.Pairs)
	}
	recap := loaded.Recap()
	if !strings.Contains(recap, "hello") || !strings.Contains(recap, "Continue from there") {
		t.Fatalf("recap missing context: %s", recap)
	}
}

func TestRecapCap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tr := &Transcript{}
	for i := 0; i < 10; i++ {
		tr.Pairs = append(tr.Pairs, Pair{strings.Repeat("x", 2000), strings.Repeat("y", 2000)})
	}
	if len(tr.Recap()) > 7000 {
		t.Fatal("recap not capped")
	}
}
