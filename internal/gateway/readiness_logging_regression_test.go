package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"claude/internal/accounts"
	"claude/internal/transport"
)

// Bare 403 on one account: fail over, do not bench it invalid.
// Explicit auth-invalid 403: bench it (control).
func TestBare403DoesNotBenchAccount(t *testing.T) {
	setupHome(t, "a1", "a2")
	fr := &fakeRunner{reply: "hi", status: map[string]int{"a1": 403}}
	srv := testServer(fr)
	srv.Impersonate = "off"
	srv.Pool = &accounts.Pool{OrderCfg: "a1 a2"}
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("failover: %d %s", rec.Code, rec.Body.String())
	}
	if accounts.IsInvalid("a1") {
		t.Fatal("bare 403 benched a1 as invalid")
	}
	// Control: explicit session-dead 403 benches.
	setupHome(t, "a1", "a2")
	rr := &regressionRunner{reply: "hi", errs: []error{
		&transport.Error{Status: 403, Msg: "invalid session", AuthInvalid: true}, nil}}
	srv2 := testServer(rr)
	srv2.Impersonate = "off"
	srv2.Pool = &accounts.Pool{OrderCfg: "a1 a2"}
	rec = post(t, srv2, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 200 {
		t.Fatalf("control failover: %d %s", rec.Code, rec.Body.String())
	}
	if !accounts.IsInvalid("a1") {
		t.Fatal("explicit auth-invalid 403 did not bench a1")
	}
}

// Startup readiness: wait/retry a booting sidecar, bounded.
func TestWaitForSidecarReady(t *testing.T) {
	setupHome(t, "a1")
	var healthy atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer ts.Close()

	srv := testServer(&fakeRunner{})
	srv.Impersonate = ts.URL
	srv.HealthTimeout = 200 * time.Millisecond
	srv.SidecarReadyTimeout = 5 * time.Second
	go func() {
		time.Sleep(600 * time.Millisecond)
		healthy.Store(true)
	}()
	start := time.Now()
	if !srv.waitForSidecarReady(context.Background()) {
		t.Fatal("sidecar that came up during wait not ready")
	}
	if time.Since(start) < 500*time.Millisecond {
		t.Fatal("returned before sidecar was healthy (no retry)")
	}

	// Bounded: never-healthy sidecar times out, does not hang.
	healthy.Store(false)
	srv.SidecarReadyTimeout = 700 * time.Millisecond
	start = time.Now()
	if srv.waitForSidecarReady(context.Background()) {
		t.Fatal("down sidecar reported ready")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("wait not bounded: %v", elapsed)
	}

	// No sidecar configured: ready immediately.
	srv.Impersonate = "off"
	if !srv.waitForSidecarReady(context.Background()) {
		t.Fatal("sidecar off must be ready")
	}
	// Canceled context stops the wait promptly.
	srv.Impersonate = ts.URL
	srv.SidecarReadyTimeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start = time.Now()
	if srv.waitForSidecarReady(ctx) {
		t.Fatal("canceled wait reported ready")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("canceled wait hung")
	}
}

// Log file: append across restarts, rotate keeping .1, never
// wipe on rotation failure / external replacement / symlink.
func TestLogSinkAppendRotateNeverWipe(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.log")
	os.WriteFile(path, []byte("prior-run line\n"), 0o600)

	// Restart (new sink): appends, prior line kept.
	sink := &logSink{path: path, max: 1 << 20}
	sink.write("new-run line\n")
	sink.close()
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "prior-run line") ||
		!strings.Contains(string(data), "new-run line") {
		t.Fatalf("restart wiped log:\n%s", data)
	}

	// Rotation keeps the old content in .1.
	sink = &logSink{path: path, max: 10}
	sink.write("after-rotate line\n")
	sink.close()
	old, err := os.ReadFile(path + ".1")
	if err != nil || !strings.Contains(string(old), "prior-run line") {
		t.Fatalf("rotated .1 lost prior lines: %v\n%s", err, old)
	}
	data, _ = os.ReadFile(path)
	if !strings.Contains(string(data), "after-rotate line") {
		t.Fatalf("new log missing line:\n%s", data)
	}

	// Rotation failure (.1 is a directory): keep appending to
	// the original, lose nothing.
	os.Remove(path + ".1")
	os.Mkdir(path+".1", 0o755)
	sink = &logSink{path: path, max: 10}
	sink.write("still-appended line\n")
	data, _ = os.ReadFile(path)
	if !strings.Contains(string(data), "after-rotate line") ||
		!strings.Contains(string(data), "still-appended line") {
		t.Fatalf("rotation failure wiped/dropped log:\n%s", data)
	}

	// External replacement (rename away + recreate): next line
	// lands in the current file, not the rotated copy.
	os.Rename(path, path+".old")
	os.WriteFile(path, []byte("external line\n"), 0o600)
	sink.write("post-replace line\n")
	sink.close()
	data, _ = os.ReadFile(path)
	if !strings.Contains(string(data), "external line") ||
		!strings.Contains(string(data), "post-replace line") {
		t.Fatalf("external replacement mishandled:\n%s", data)
	}
	old, _ = os.ReadFile(path + ".old")
	if strings.Contains(string(old), "post-replace line") {
		t.Fatal("line written into rotated-away file")
	}

	// Symlinked log path is refused: target untouched.
	target := filepath.Join(dir, "target.txt")
	os.WriteFile(target, []byte("keep me\n"), 0o644)
	os.Chmod(target, 0o644)
	link := filepath.Join(dir, "link.log")
	if err := os.Symlink(target, link); err == nil {
		(&logSink{path: link, max: 1 << 20}).write("should not land\n")
		data, _ = os.ReadFile(target)
		if string(data) != "keep me\n" {
			t.Fatalf("symlink target modified: %q", data)
		}
		if info, _ := os.Stat(target); info.Mode().Perm() != 0o644 {
			t.Fatalf("symlink target chmodded: %v", info.Mode().Perm())
		}
	}
}
