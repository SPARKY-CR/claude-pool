package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// Concurrent writers setting different keys must not lose each
// other's settings (flock-serialized read-modify-write).
func TestConfigConcurrentSetNoLoss(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := Set("style", "warm"); err != nil {
		t.Fatal(err)
	}
	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- Set(fmt.Sprintf("key_%d", i), strconv.Itoa(i))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if Get("style") != "warm" {
		t.Fatal("pre-existing key lost")
	}
	for i := 0; i < writers; i++ {
		if got := Get(fmt.Sprintf("key_%d", i)); got != strconv.Itoa(i) {
			t.Fatalf("key_%d = %q, want %d (lost update)", i, got, i)
		}
	}
}

// Update makes a read-increment-write atomic: no lost increments.
func TestConfigUpdateAtomicCounter(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const writers = 32
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := Update(func(cur map[string]string) map[string]string {
				n, _ := strconv.Atoi(cur["counter"])
				return map[string]string{"counter": strconv.Itoa(n + 1)}
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := Get("counter"); got != strconv.Itoa(writers) {
		t.Fatalf("counter = %q, want %d", got, writers)
	}
}

// SetMany applies all keys in one update; empty value deletes.
func TestConfigSetMany(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	Set("a", "1")
	Set("b", "2")
	if err := SetMany(map[string]string{"a": "10", "b": "", "c": "3"}); err != nil {
		t.Fatal(err)
	}
	if Get("a") != "10" || Get("b") != "" || Get("c") != "3" {
		t.Fatalf("a=%q b=%q c=%q", Get("a"), Get("b"), Get("c"))
	}
}

// Writes are atomic: no tmp files left behind, perms stay 600, and
// a reader always sees a complete file.
func TestConfigAtomicWrite(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for i := 0; i < 20; i++ {
		if err := Set("k", strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
		if Get("k") != strconv.Itoa(i) {
			t.Fatalf("read after write: %q", Get("k"))
		}
	}
	ents, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if filepath.Ext(e.Name()) != ".lock" && e.Name() != ".claude_cli.conf" {
			t.Fatalf("leftover file %s (tmp not renamed/cleaned)", e.Name())
		}
	}
	info, err := os.Stat(Path())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config perms %v", info.Mode().Perm())
	}
}

// Helper process for the cross-process test: sets one key from the
// environment and exits. Not a standalone test.
func TestConfigChildHelper(t *testing.T) {
	key := os.Getenv("CONFIG_CHILD_KEY")
	if key == "" {
		t.Skip("helper only")
	}
	if err := Set(key, os.Getenv("CONFIG_CHILD_VALUE")); err != nil {
		t.Fatal(err)
	}
	// Also bump a shared counter through Update.
	err := Update(func(cur map[string]string) map[string]string {
		n, _ := strconv.Atoi(cur["child_counter"])
		return map[string]string{"child_counter": strconv.Itoa(n + 1)}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Concurrent CLI + gateway processes must not lose settings: spawn
// real child processes writing the same config at the same time.
func TestConfigCrossProcessNoLoss(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := Set("style", "warm"); err != nil {
		t.Fatal(err)
	}
	const children = 8
	var wg sync.WaitGroup
	errs := make(chan error, children)
	for i := 0; i < children; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0],
				"-test.run=^TestConfigChildHelper$", "-test.count=1")
			cmd.Env = append(os.Environ(),
				"HOME="+home,
				fmt.Sprintf("CONFIG_CHILD_KEY=child_%d", i),
				fmt.Sprintf("CONFIG_CHILD_VALUE=%d", i),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				errs <- fmt.Errorf("child %d: %v\n%s", i, err, out)
			}
		}(i)
	}
	// The parent writes at the same time, like the gateway would.
	if err := Set("pool", "on"); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if Get("style") != "warm" || Get("pool") != "on" {
		t.Fatalf("parent keys lost: style=%q pool=%q", Get("style"), Get("pool"))
	}
	for i := 0; i < children; i++ {
		if got := Get(fmt.Sprintf("child_%d", i)); got != strconv.Itoa(i) {
			t.Fatalf("child_%d = %q (lost update across processes)", i, got)
		}
	}
	if got := Get("child_counter"); got != strconv.Itoa(children) {
		t.Fatalf("child_counter = %q, want %d", got, children)
	}
}
