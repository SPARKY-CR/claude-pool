package transport

// Regression tests for the 2026-12-24 audit findings in this
// package: C-02 (SOCKS handshake deadline/cancel), C-03 (sidecar
// transport leak), C-07 (usage scale), C-12 (body/stream idle
// timeouts), C-16 (SSE line > 1 MiB), C-25 (SOCKS details).
// Each test fails on the pre-fix behaviour.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// ---- C-02 / C-25: SOCKS ----

func stalledProxy(t *testing.T) (string, chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	held := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held <- c // accept, never reply
		}
	}()
	return ln.Addr().String(), held
}

func TestSocksHandshakeHonoursCtxDeadline(t *testing.T) {
	addr, _ := stalledProxy(t)
	u, _ := url.Parse("socks5h://" + addr)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := socksDial(u, true)(ctx, "tcp", "claude.ai:443")
	if err == nil {
		t.Fatal("stalled handshake must fail")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("dial blocked %v past a 300ms ctx deadline", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestSocksHandshakeHonoursCtxCancel(t *testing.T) {
	addr, _ := stalledProxy(t)
	u, _ := url.Parse("socks5h://" + addr)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := socksDial(u, true)(ctx, "tcp", "claude.ai:443")
		done <- err
	}()
	time.Sleep(150 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not unblock the handshake")
	}
}

func TestSocksHandshakeTimeoutWithoutCtxDeadline(t *testing.T) {
	old := socksHandshakeTimeout
	socksHandshakeTimeout = 300 * time.Millisecond
	defer func() { socksHandshakeTimeout = old }()
	addr, _ := stalledProxy(t)
	u, _ := url.Parse("socks5h://" + addr)
	start := time.Now()
	_, err := socksDial(u, true)(context.Background(), "tcp", "claude.ai:443")
	if err == nil {
		t.Fatal("stalled handshake must fail even on Background ctx")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("dial blocked %v with a 300ms handshake timeout", elapsed)
	}
}

// fakeSocks serves one SOCKS5 handshake (optional auth), then echoes.
func fakeSocks(t *testing.T, wantUser string, replyATYP byte, truncateBound bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				head := make([]byte, 2)
				if _, err := io.ReadFull(c, head); err != nil {
					return
				}
				methods := make([]byte, int(head[1]))
				if _, err := io.ReadFull(c, methods); err != nil {
					return
				}
				if wantUser != "" {
					c.Write([]byte{5, 2})
					ab := make([]byte, 2)
					if _, err := io.ReadFull(c, ab); err != nil {
						return
					}
					rest := make([]byte, int(ab[1])+1)
					if _, err := io.ReadFull(c, rest); err != nil {
						return
					}
					pass := make([]byte, int(rest[len(rest)-1]))
					if _, err := io.ReadFull(c, pass); err != nil {
						return
					}
					c.Write([]byte{1, 0})
				} else {
					c.Write([]byte{5, 0})
				}
				req := make([]byte, 4)
				if _, err := io.ReadFull(c, req); err != nil {
					return
				}
				var skip int
				switch req[3] {
				case 1:
					skip = 4
				case 4:
					skip = 16
				case 3:
					lb := make([]byte, 1)
					io.ReadFull(c, lb)
					skip = int(lb[0])
				}
				io.CopyN(io.Discard, c, int64(skip+2))
				switch replyATYP {
				case 1:
					c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 80})
				case 3:
					if truncateBound {
						c.Write([]byte{5, 0, 0, 3, 9, 'x'}) // then close
						return
					}
					c.Write(append([]byte{5, 0, 0, 3, 4}, []byte("host")...))
					c.Write([]byte{0, 80})
				default: // unknown ATYP
					c.Write([]byte{5, 0, 0, replyATYP})
					return
				}
				io.Copy(c, c) // echo
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestSocksHandshakeSuccessAndDeadlineCleared(t *testing.T) {
	old := socksHandshakeTimeout
	socksHandshakeTimeout = 250 * time.Millisecond
	defer func() { socksHandshakeTimeout = old }()
	addr := fakeSocks(t, "user", 1, false)
	u, _ := url.Parse("socks5h://user:pass@" + addr)
	conn, err := socksDial(u, true)(context.Background(), "tcp", "claude.ai:443")
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	defer conn.Close()
	// Past the handshake timeout the conn must still work: the
	// handshake deadline must not leak into the stream's life.
	time.Sleep(400 * time.Millisecond)
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("write after handshake timeout: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo = %q err=%v", buf, err)
	}
}

func TestSocksRejectsBadInputsAndReplies(t *testing.T) {
	addr := fakeSocks(t, "", 1, false)
	u, _ := url.Parse("socks5h://" + addr)
	// Hostname too long for the 1-byte length field.
	if _, err := socksDial(u, true)(context.Background(), "tcp",
		strings.Repeat("a", 256)+".example:443"); err == nil {
		t.Fatal("host > 255 bytes must be rejected, not wrapped")
	}
	// Username too long.
	longUser, _ := url.Parse("socks5h://" + strings.Repeat("u", 256) + ":p@" + addr)
	if _, err := socksDial(longUser, true)(context.Background(), "tcp", "claude.ai:443"); err == nil {
		t.Fatal("username > 255 bytes must be rejected, not wrapped")
	}
	// Unknown bound-address type.
	badAddr := fakeSocks(t, "", 9, false)
	bu, _ := url.Parse("socks5h://" + badAddr)
	if _, err := socksDial(bu, true)(context.Background(), "tcp", "claude.ai:443"); err == nil ||
		!strings.Contains(err.Error(), "unknown address type") {
		t.Fatalf("unknown ATYP: err=%v", err)
	}
	// Truncated bound address: no half-handshaken conn.
	truncAddr := fakeSocks(t, "", 3, true)
	tu, _ := url.Parse("socks5h://" + truncAddr)
	if conn, err := socksDial(tu, true)(context.Background(), "tcp", "claude.ai:443"); err == nil {
		conn.Close()
		t.Fatal("truncated bound address must fail the dial")
	}
}

// ---- C-03: sidecar transport reuse ----

func TestSidecarTransportReusedNoLeak(t *testing.T) {
	if sidecarTransport.IdleConnTimeout <= 0 {
		t.Fatal("shared sidecar transport must reap idle conns")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	c := &Client{}
	call := func() {
		resp, err := c.doViaSidecarURL(context.Background(), "GET",
			"https://claude.ai/x", http.Header{}, nil, srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	call() // warm the pool
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	before := runtime.NumGoroutine()
	const n = 30
	for i := 0; i < n; i++ {
		call()
	}
	runtime.GC()
	time.Sleep(300 * time.Millisecond)
	if growth := runtime.NumGoroutine() - before; growth >= n {
		t.Fatalf("goroutines grew by %d over %d sidecar calls (per-request transport leak)", growth, n)
	}
}

// ---- C-07: usage scale decided per response ----

func TestParseUsageScalePerResponse(t *testing.T) {
	// Percent scale: 1.0 is 1%, not 100%; ordering preserved.
	w := ParseUsage(map[string]any{
		"five_hour": map[string]any{"utilization": 1.0},
		"seven_day": map[string]any{"utilization": 1.5},
	})
	if len(w) != 2 || w[0].Percent != 1.0 || w[1].Percent != 1.5 {
		t.Fatalf("percent scale: %+v", w)
	}
	// All windows <= 1 percent: 1.0 is 1%, not a full window.
	w = ParseUsage(map[string]any{
		"five_hour": map[string]any{"utilization": 42.0},
		"seven_day": map[string]any{"utilization": 1.0},
	})
	if len(w) != 2 || w[0].Percent != 42 || w[1].Percent != 1.0 {
		t.Fatalf("small percent scale: %+v", w)
	}
	// Percent scale with a small window: 0.5 means 0.5%.
	w = ParseUsage(map[string]any{
		"five_hour": map[string]any{"utilization": 0.5},
		"seven_day": map[string]any{"utilization": 31.0},
	})
	if len(w) != 2 || w[0].Percent != 0.5 || w[1].Percent != 31 {
		t.Fatalf("mixed magnitudes, one scale: %+v", w)
	}
}

// ---- C-16: long SSE lines ----

func TestScanSSELongLine(t *testing.T) {
	big := strings.Repeat("x", 2<<20) // 2 MiB, over the old 1 MiB cap
	body := "data: {\"type\":\"a\"}\n\n" +
		"data: {\"type\":\"big\",\"delta\":{\"type\":\"text_delta\",\"text\":\"" + big + "\"}}\n\n" +
		"data: {\"type\":\"b\"}\n\n"
	var types []string
	var textLen int
	err := ScanSSE(strings.NewReader(body), func(e Event) {
		types = append(types, e.Type)
		textLen += len(e.TextDelta())
	})
	if err != nil {
		t.Fatalf("long line aborted the stream: %v", err)
	}
	if fmt.Sprint(types) != "[a big b]" || textLen != len(big) {
		t.Fatalf("events=%v textLen=%d", types, textLen)
	}
}

func TestScanSSEOversizedLineErrors(t *testing.T) {
	old := maxSSELineBytes
	maxSSELineBytes = 1024
	defer func() { maxSSELineBytes = old }()
	body := "data: \"" + strings.Repeat("x", 4096) + "\"\n\n"
	if err := ScanSSE(strings.NewReader(body), func(Event) {}); err == nil {
		t.Fatal("line past the safety cap must error, not truncate silently")
	}
}

func TestScanSSEFinalLineAndCRLF(t *testing.T) {
	body := "event: x\r\ndata: {\"type\":\"x\"}\r\n\r\ndata: {\"type\":\"y\"}" // no trailing newline
	var types []string
	if err := ScanSSE(strings.NewReader(body), func(e Event) { types = append(types, e.Type) }); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(types) != "[x y]" {
		t.Fatalf("events=%v", types)
	}
}

// ---- C-12: body / stream timeouts ----

func TestNonStreamBodyStallTimesOut(t *testing.T) {
	old := nonStreamTimeout
	nonStreamTimeout = 300 * time.Millisecond
	defer func() { nonStreamTimeout = old }()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{"uuid":"org1"`)) // headers + partial body, then stall
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	client, err := NewFull("sessionKey=fake", "", "off")
	if err != nil {
		t.Fatal(err)
	}
	client.Base = srv.URL
	start := time.Now()
	_, err = client.Organizations(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("stalled body blocked for %v", elapsed)
	}
}

func streamClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := NewFull("sessionKey=fake", "", "off")
	if err != nil {
		t.Fatal(err)
	}
	c.Base = srv.URL
	return c
}

func TestStreamIdleTimeoutAfterEvent(t *testing.T) {
	old := streamIdleTimeout
	streamIdleTimeout = 300 * time.Millisecond
	defer func() { streamIdleTimeout = old }()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	var text strings.Builder
	start := time.Now()
	err := streamClient(t, srv).Stream(context.Background(), "org1", "conv1", "hello",
		SendOptions{}, func(e Event) { text.WriteString(e.TextDelta()) })
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("err = %v, want stalled-stream error", err)
	}
	if text.String() != "hi" {
		t.Fatalf("events before the stall lost: %q", text.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("idle stream blocked for %v", elapsed)
	}
}

func TestStreamIdleTimeoutBeforeHeaders(t *testing.T) {
	old := streamIdleTimeout
	streamIdleTimeout = 300 * time.Millisecond
	defer func() { streamIdleTimeout = old }()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	start := time.Now()
	err := streamClient(t, srv).Stream(context.Background(), "org1", "conv1", "hello",
		SendOptions{}, func(Event) {})
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("err = %v, want stalled-stream error", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("header stall blocked for %v", elapsed)
	}
}

func TestStreamSlowButFlowingSurvives(t *testing.T) {
	old := streamIdleTimeout
	streamIdleTimeout = 400 * time.Millisecond
	defer func() { streamIdleTimeout = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for i := 0; i < 6; i++ { // ~600ms total, gaps well under idle
			fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"%d\"}}\n\n", i)
			fl.Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()
	var text strings.Builder
	err := streamClient(t, srv).Stream(context.Background(), "org1", "conv1", "hello",
		SendOptions{}, func(e Event) { text.WriteString(e.TextDelta()) })
	if err != nil {
		t.Fatalf("flowing stream must not be cut by the idle watch: %v", err)
	}
	if text.String() != "012345" {
		t.Fatalf("text=%q", text.String())
	}
}

// ---- Persian UTF-8: no byte truncation in this package ----

func TestPersianUTF8NotTruncated(t *testing.T) {
	// Summary delta passes through whole.
	summary := strings.Repeat("خلاصهٔ فکر کردن ", 40)
	raw := "data: {\"delta\":{\"type\":\"thinking_summary_delta\",\"summary\":\"" + summary + "\"}}\n\n"
	var got string
	if err := ScanSSE(strings.NewReader(raw), func(e Event) { got += e.SummaryDelta() }); err != nil {
		t.Fatal(err)
	}
	if got != summary || !utf8.ValidString(got) {
		t.Fatalf("summary mangled: %q", got)
	}
	// Masked email keeps a whole first rune.
	if m := MaskEmail("مرتضی@example.com"); m != "م***@example.com" || !utf8.ValidString(m) {
		t.Fatalf("mask = %q", m)
	}
	// Account name from a long non-ASCII local part stays valid.
	name := AccountNameForEmail(strings.Repeat("مرتضی", 30) + "@example.com")
	if !utf8.ValidString(name) || !ValidAccount(name) {
		t.Fatalf("account name = %q", name)
	}
}
