package commands

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReadLastLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.log")
	var sb strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	lines, err := readLastLines(path, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 || lines[0] != "line 498" || lines[2] != "line 500" {
		t.Fatalf("tail: %v", lines)
	}
	lines, err = readLastLines(path, 1000)
	if err != nil || len(lines) != 500 {
		t.Fatalf("all: %d lines err=%v", len(lines), err)
	}
	if _, err := readLastLines(filepath.Join(dir, "missing.log"), 10); !os.IsNotExist(err) {
		t.Fatalf("missing file err = %v", err)
	}
	empty := filepath.Join(dir, "empty.log")
	os.WriteFile(empty, nil, 0o600)
	lines, err = readLastLines(empty, 10)
	if err != nil || len(lines) != 0 {
		t.Fatalf("empty: %v err=%v", lines, err)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestFollowLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.log")
	os.WriteFile(path, []byte("old line\n"), 0o600)
	out := &lockedBuffer{}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- followLog(path, out, stop) }()
	time.Sleep(100 * time.Millisecond)
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("new line\n")
	f.Close()
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(out.String(), "new line") {
		if time.Now().After(deadline) {
			t.Fatalf("follow missed append: %q", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if strings.Contains(out.String(), "old line") {
		t.Fatalf("follow replayed old content: %q", out.String())
	}
	// Rotation: file replaced with a smaller one.
	os.WriteFile(path, []byte("after rotation\n"), 0o600)
	deadline = time.Now().Add(3 * time.Second)
	for !strings.Contains(out.String(), "after rotation") {
		if time.Now().After(deadline) {
			t.Fatalf("follow missed rotation: %q", out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(stop)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("follow did not stop")
	}
}
