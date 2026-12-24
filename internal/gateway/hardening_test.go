package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"claude/internal/transport"
)

// blockingRunner blocks in Run until released or ctx ends, and
// records concurrency. Safe for parallel completions.
type blockingRunner struct {
	mu          sync.Mutex
	entered     chan string
	release     chan struct{}
	inFlight    int
	maxInFlight int
	accounts    []string
}

func newBlockingRunner() *blockingRunner {
	return &blockingRunner{
		entered: make(chan string, 16),
		release: make(chan struct{}, 16),
	}
}

func (b *blockingRunner) Run(ctx context.Context, account string, req CoreRequest, onText func(string)) (Result, error) {
	b.mu.Lock()
	b.inFlight++
	if b.inFlight > b.maxInFlight {
		b.maxInFlight = b.inFlight
	}
	b.accounts = append(b.accounts, account)
	b.mu.Unlock()
	b.entered <- account
	defer func() {
		b.mu.Lock()
		b.inFlight--
		b.mu.Unlock()
	}()
	select {
	case <-b.release:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	if onText != nil {
		onText("ok")
	}
	conv := req.ConversationID
	if conv == "" {
		conv = "conv-" + account
	}
	return Result{Text: "ok", ConvID: conv}, nil
}

func (b *blockingRunner) ResetTime(ctx context.Context, account string) int64 {
	return time.Now().Add(time.Hour).Unix()
}

func (b *blockingRunner) Usage(ctx context.Context, account string) ([]transport.UsageWindow, error) {
	return nil, nil
}

func waitEntered(t *testing.T, b *blockingRunner, what string) string {
	t.Helper()
	select {
	case account := <-b.entered:
		return account
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s to enter Run", what)
		return ""
	}
}

func assertNotEntered(t *testing.T, b *blockingRunner, what string) {
	t.Helper()
	select {
	case account := <-b.entered:
		t.Fatalf("%s entered Run (account %s) while it should be serialized", what, account)
	case <-time.After(200 * time.Millisecond):
	}
}

func userReq(session, text string) gwRequest {
	return gwRequest{SessionID: session, Turns: []Turn{{Role: "user", Text: text}}}
}

// Same session: serialized. Different sessions: parallel, and the
// pool spreads them over different accounts.
func TestPerSessionLocking(t *testing.T) {
	setupHome(t, "a1", "a2")
	br := newBlockingRunner()
	srv := testServer(br)

	// Two different sessions enter Run concurrently.
	done := make(chan error, 4)
	go func() { _, err := srv.complete(context.Background(), userReq("s1", "hi"), nil); done <- err }()
	go func() { _, err := srv.complete(context.Background(), userReq("s2", "hi"), nil); done <- err }()
	first := waitEntered(t, br, "first session")
	second := waitEntered(t, br, "second session")
	if first == second {
		t.Fatalf("parallel sessions piled onto one account: %s", first)
	}
	br.mu.Lock()
	maxInFlight := br.maxInFlight
	br.mu.Unlock()
	if maxInFlight != 2 {
		t.Fatalf("maxInFlight = %d, want 2 (different sessions parallel)", maxInFlight)
	}

	// A second request for session s1 must wait for the first.
	go func() { _, err := srv.complete(context.Background(), userReq("s1", "again"), nil); done <- err }()
	assertNotEntered(t, br, "same-session request")

	br.release <- struct{}{}
	br.release <- struct{}{}
	// Now the queued s1 request may enter.
	waitEntered(t, br, "queued same-session request")
	br.release <- struct{}{}
	for i := 0; i < 3; i++ {
		if err := <-done; err != nil {
			t.Fatalf("complete: %v", err)
		}
	}
}

// Without a session header, identity is the history prefix
// (system + first turn): same opening serializes, a different
// opening runs in parallel.
func TestPerSessionLockingHistoryPrefix(t *testing.T) {
	setupHome(t, "a1", "a2")
	br := newBlockingRunner()
	srv := testServer(br)
	mk := func(first, last string) gwRequest {
		return gwRequest{System: "sys", Turns: []Turn{
			{Role: "user", Text: first},
			{Role: "assistant", Text: "reply"},
			{Role: "user", Text: last},
		}}
	}
	done := make(chan error, 3)
	go func() { _, err := srv.complete(context.Background(), mk("open A", "q1"), nil); done <- err }()
	waitEntered(t, br, "first")
	go func() { _, err := srv.complete(context.Background(), mk("open A", "q2"), nil); done <- err }()
	assertNotEntered(t, br, "same history prefix")
	go func() { _, err := srv.complete(context.Background(), mk("open B", "q3"), nil); done <- err }()
	waitEntered(t, br, "different history prefix")
	br.release <- struct{}{}
	br.release <- struct{}{}
	waitEntered(t, br, "queued same-prefix request")
	br.release <- struct{}{}
	for i := 0; i < 3; i++ {
		if err := <-done; err != nil {
			t.Fatalf("complete: %v", err)
		}
	}
}

// A queued same-session request whose client disconnects gives up
// and does not wedge the session lock.
func TestQueuedSessionCancel(t *testing.T) {
	setupHome(t, "a1")
	br := newBlockingRunner()
	srv := testServer(br)
	done := make(chan error, 2)
	go func() { _, err := srv.complete(context.Background(), userReq("s1", "hi"), nil); done <- err }()
	waitEntered(t, br, "first")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _, err := srv.complete(ctx, userReq("s1", "queued"), nil); done <- err }()
	assertNotEntered(t, br, "queued request")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued cancel: err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued request did not return after cancel")
	}
	br.release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatalf("first complete: %v", err)
	}
	// Session lock is free again.
	go func() { _, err := srv.complete(context.Background(), userReq("s1", "third"), nil); done <- err }()
	waitEntered(t, br, "third request")
	br.release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatalf("third complete: %v", err)
	}
}

// Upstream timeout bounds a hung completion and maps to 504.
func TestUpstreamTimeout(t *testing.T) {
	setupHome(t, "a1")
	br := newBlockingRunner() // never released; only ctx ends Run
	srv := testServer(br)
	srv.UpstreamTimeout = 100 * time.Millisecond
	start := time.Now()
	_, err := srv.complete(context.Background(), userReq("s1", "hi"), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "test-key")
	if rec.Code != 504 || !strings.Contains(rec.Body.String(), "timed out") {
		t.Fatalf("timeout response: %d %s", rec.Code, rec.Body.String())
	}
}

// Client disconnect cancels the upstream run.
func TestClientDisconnectCancels(t *testing.T) {
	setupHome(t, "a1")
	br := newBlockingRunner()
	srv := testServer(br)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := srv.complete(ctx, userReq("s1", "hi"), nil); done <- err }()
	waitEntered(t, br, "request")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect did not cancel upstream")
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func getHealth(t *testing.T, srv *Server) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health body not JSON: %s", rec.Body.String())
	}
	return rec.Code, body
}

func TestDeepHealth(t *testing.T) {
	setupHome(t, "a1", "a2")

	// Sidecar off: ok, accounts counted.
	srv := testServer(&fakeRunner{})
	srv.Impersonate = "off"
	code, body := getHealth(t, srv)
	if code != 200 || body["status"] != "ok" || body["sidecar"] != "off" ||
		body["accounts"] != float64(2) {
		t.Fatalf("off health: %d %v", code, body)
	}

	// Sidecar up: ok; probe carries no cookie or auth header.
	var sawCookie, sawAuth string
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawCookie = r.Header.Get("Cookie")
		sawAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer sidecar.Close()
	srv.Impersonate = sidecar.URL
	code, body = getHealth(t, srv)
	if code != 200 || body["status"] != "ok" || body["sidecar"] != "ok" {
		t.Fatalf("up health: %d %v", code, body)
	}
	if sawCookie != "" || sawAuth != "" {
		t.Fatalf("health probe leaked headers: cookie=%q auth=%q", sawCookie, sawAuth)
	}

	// Sidecar down: 503 degraded.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	srv.Impersonate = deadURL
	srv.HealthTimeout = time.Second
	code, body = getHealth(t, srv)
	if code != 503 || body["status"] != "degraded" || body["sidecar"] != "down" ||
		body["accounts"] != float64(2) {
		t.Fatalf("down health: %d %v", code, body)
	}

	// Non-loopback sidecar URL is unusable: degraded, never probed.
	srv.Impersonate = "http://example.com:8790"
	code, body = getHealth(t, srv)
	if code != 503 || body["sidecar"] != "down" {
		t.Fatalf("invalid health: %d %v", code, body)
	}
}

// Healthy health polls are not logged; degraded ones are.
func TestHealthRequestLog(t *testing.T) {
	setupHome(t, "a1")
	logs := &syncBuffer{}
	srv := testServer(&fakeRunner{})
	srv.LogWriter = logs
	srv.Impersonate = "off"
	getHealth(t, srv)
	if logs.String() != "" {
		t.Fatalf("healthy health poll logged: %q", logs.String())
	}
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Impersonate = dead.URL
	dead.Close()
	getHealth(t, srv)
	line := logs.String()
	for _, want := range []string{"endpoint=/health", "status=503", "result=error"} {
		if !strings.Contains(line, want) {
			t.Fatalf("degraded health log missing %q: %q", want, line)
		}
	}
}

// One structured line per request; no content, prompt, cookie or key.
func TestRequestLogNoSecrets(t *testing.T) {
	setupHome(t, "a1")
	logs := &syncBuffer{}
	srv := testServer(&fakeRunner{reply: "hello"})
	srv.LogWriter = logs
	srv.Impersonate = "off"
	rec := post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"system","content":"sessionKey=fake-secret-value"},`+
			`{"role":"user","content":"my private prompt text"}]}`,
		"test-key")
	if rec.Code != 200 {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}
	all := logs.String()
	var requestLines []string
	for _, line := range strings.Split(strings.TrimSpace(all), "\n") {
		if strings.Contains(line, "event=request ") {
			requestLines = append(requestLines, line)
		}
	}
	if len(requestLines) != 1 {
		t.Fatalf("want one request event, got: %q", all)
	}
	line := requestLines[0]
	for _, want := range []string{
		"time=", "request_id=", "session=auto:", "endpoint=/v1/chat/completions",
		"account=a1", "model_requested=-", "mode=full", "attempts=1",
		"queue_ms=", "first_token_ms=", "upstream_ms=",
		"duration_ms=", "status=200", "result=ok", "rotated=false",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("log missing %q: %q", want, line)
		}
	}
	for _, banned := range []string{
		"fake-secret-value", "sessionKey", "private prompt", "test-key",
		"hello", "Cookie",
	} {
		if strings.Contains(all, banned) {
			t.Fatalf("log leaked %q: %q", banned, all)
		}
	}
	// Auth failure is logged as an error with no account.
	post(t, srv, "/v1/chat/completions",
		`{"messages":[{"role":"user","content":"hi"}]}`, "wrong-key")
	all = logs.String()
	requestLines = requestLines[:0]
	for _, line := range strings.Split(strings.TrimSpace(all), "\n") {
		if strings.Contains(line, "event=request ") {
			requestLines = append(requestLines, line)
		}
	}
	if len(requestLines) != 2 || !strings.Contains(requestLines[1], "status=401") ||
		!strings.Contains(requestLines[1], "result=error") ||
		!strings.Contains(requestLines[1], "account=-") ||
		strings.Contains(all, "wrong-key") {
		t.Fatalf("auth log line wrong: %q", all)
	}
}

// The rotated flag reaches the log line on a rotation.
func TestRequestLogRotated(t *testing.T) {
	setupHome(t, "a1")
	logs := &syncBuffer{}
	fr := &fakeRunner{replies: []string{"answer one", "not a summary", "answer two"}}
	srv := testServer(fr)
	srv.LogWriter = logs
	srv.RotationThreshold = 50
	post(t, srv, "/v1/chat/completions", longHistory(""), "test-key")
	hist2 := longHistory(`{"role":"assistant","content":"answer one"},` +
		`{"role":"user","content":"next question"}`)
	rec := post(t, srv, "/v1/chat/completions", hist2, "test-key")
	if rec.Code != 200 || rec.Header().Get("X-Claude-Pool-Rotation") != "rotated" {
		t.Fatalf("rotation: %d %s", rec.Code, rec.Body.String())
	}
	var requestLines []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if strings.Contains(line, "event=request ") {
			requestLines = append(requestLines, line)
		}
	}
	if len(requestLines) != 2 || !strings.Contains(requestLines[0], "rotated=false") ||
		!strings.Contains(requestLines[1], "rotated=true") ||
		!strings.Contains(requestLines[1], "mode=rotation") {
		t.Fatalf("rotation log lines: %q", logs.String())
	}
	if !strings.Contains(logs.String(), "event=conv_create") ||
		!strings.Contains(logs.String(), "reason=rotation") {
		t.Fatalf("rotation conv reason not logged: %q", logs.String())
	}
}
