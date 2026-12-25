package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"claude/internal/config"
	"claude/internal/redact"
	"claude/internal/transport"
)

// Structured logging: one key=value line per event, written to the
// gateway log file (~/.claude_gateway.log by default, chmod 600,
// size-capped rotation with one .1 copy) and mirrored to stdout
// unless gateway_log_stdout=off. Read it with `claude logs`.
//
// Events: request (one per HTTP request, Hermes-facing status),
// pool_decision (account chosen + why, limited accounts skipped),
// upstream (per attempt: mode, conversation reason, status,
// sanitized error, timing), rate_limit (429 kind + reset source),
// conv_create / conv_reuse (why a web chat was
// created or reused), session (affinity outcome), startup.
//
// Account emails are masked. Never logged: content, prompts, cookies, keys, tokens, raw
// organization/conversation ids. Sessions appear as short hashes;
// error messages are masked and truncated. Disable everything with
// CLAUDE_REQUEST_LOG=off or request_log=off in config; disable only
// the file with CLAUDE_GATEWAY_LOG=off.

// reqLogInfo accumulates per-request facts for the log lines.
type reqLogInfo struct {
	requestID      string
	session        string // short session hash, "-" until known
	account        string
	modelRequested string
	modelSent      string
	mode           string // delta|full|recap|rotation|auxiliary|official
	attempts       int
	failover       bool
	queueMs        int64 // session-lock wait
	firstTokenMs   int64 // -1 until first upstream text
	upstreamMs     int64 // summed attempt time
	rotated        bool
	failed         bool
}

type reqLogKey struct{}

func reqLogInfoFrom(ctx context.Context) *reqLogInfo {
	info, _ := ctx.Value(reqLogKey{}).(*reqLogInfo)
	return info
}

func requestLogEnabled() bool {
	for _, raw := range []string{
		os.Getenv("CLAUDE_REQUEST_LOG"),
		config.Get("request_log"),
	} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "off", "no", "false", "0":
			return false
		case "on", "yes", "true", "1":
			return true
		}
	}
	return true
}

func logStdoutEnabled() bool {
	for _, raw := range []string{
		os.Getenv("CLAUDE_GATEWAY_LOG_STDOUT"),
		config.Get("gateway_log_stdout"),
	} {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "off", "no", "false", "0":
			return false
		case "on", "yes", "true", "1":
			return true
		}
	}
	return true
}

// logField keeps a value safe for a one-line key=value log.
func logField(v string) string {
	if v == "" {
		return "-"
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9', r == '/', r == '-', r == '_',
			r == '.', r == ':', r == ',', r == '+':
			return r
		}
		return '_'
	}, v)
}

var (
	uuidLikeRe  = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	longTokenRe = regexp.MustCompile(`[A-Za-z0-9_\-]{32,}`)
)

// sanitizeLogMsg masks ids/tokens in an error message and makes it
// one-line safe. Error text from the transport is already generic;
// this is belt and braces for unexpected errors.
func sanitizeLogMsg(msg string) string {
	msg = redact.Text(msg)
	msg = uuidLikeRe.ReplaceAllString(msg, "*")
	msg = longTokenRe.ReplaceAllString(msg, "*")
	msg = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '"' || r == '\'' {
			return '_'
		}
		return r
	}, msg)
	if len(msg) > 160 {
		msg = msg[:160]
	}
	if msg == "" {
		return "-"
	}
	return msg
}

// errorCode is a stable, secret-free classification of an error.
func errorCode(err error) string {
	if err == nil {
		return "-"
	}
	var te *transport.Error
	if errors.As(err, &te) && te.Status != 0 {
		return fmt.Sprintf("http_%d", te.Status)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "error"
}

func upstreamStatus(err error) int {
	var te *transport.Error
	if errors.As(err, &te) {
		return te.Status
	}
	return 0
}

// sessionHashShort renders a session store key (already a hash) in
// short form for logs: hdr:ab12cd34ef56 / auto:ab12cd34ef56.
func sessionHashShort(storeKey string) string {
	kind, hash, ok := strings.Cut(storeKey, ":")
	if !ok {
		return "-"
	}
	if len(hash) > 12 {
		hash = hash[:12]
	}
	return kind + ":" + hash
}

// --- log file sink with rotation ---

type logSink struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

func (ls *logSink) openLocked() error {
	// Never append through (or chmod) a symlinked log path: the
	// target could be an unrelated file. Matches the sidecar
	// and watchdog log handling.
	if info, err := os.Lstat(ls.path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return os.ErrInvalid
	}
	// Append, never truncate: a restart must keep prior lines.
	f, err := os.OpenFile(ls.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	os.Chmod(ls.path, 0o600)
	ls.f = f
	ls.size = 0
	if info, err := f.Stat(); err == nil {
		ls.size = info.Size()
	}
	return nil
}

func (ls *logSink) close() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.f != nil {
		ls.f.Close()
		ls.f = nil
	}
}

// resyncLocked reconciles ls.size / the open fd with the file
// currently at ls.path. External rotation (watchdog
// copy-truncate, rename+recreate) must not make us write into
// the rotated copy or rotate early on a stale size.
func (ls *logSink) resyncLocked() {
	if ls.f == nil {
		return
	}
	pathInfo, pathErr := os.Stat(ls.path)
	fdInfo, fdErr := ls.f.Stat()
	if fdErr != nil {
		ls.f.Close()
		ls.f = nil
		return
	}
	if pathErr != nil || !os.SameFile(pathInfo, fdInfo) {
		// Path was replaced/removed externally: reopen so new
		// lines land in the current file, appending to it.
		ls.f.Close()
		ls.f = nil
		return
	}
	ls.size = fdInfo.Size()
}

func (ls *logSink) write(line string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.resyncLocked()
	if ls.f == nil {
		if err := ls.openLocked(); err != nil {
			return
		}
	}
	if ls.max > 0 && ls.size > 0 && ls.size+int64(len(line)) > ls.max {
		// Rotate: keep one old copy, start a fresh file. If
		// the rename fails, reopen the original and keep
		// appending -- rotation trouble must never wipe or
		// drop the log.
		ls.f.Close()
		ls.f = nil
		if err := os.Rename(ls.path, ls.path+".1"); err == nil {
			os.Chmod(ls.path+".1", 0o600)
		}
		if err := ls.openLocked(); err != nil {
			return
		}
	}
	n, err := ls.f.WriteString(line)
	ls.size += int64(n)
	if err != nil {
		ls.f.Close()
		ls.f = nil
	}
}

// writeLog sends one line to the configured destinations.
func (s *Server) writeLog(line string) {
	if !requestLogEnabled() {
		return
	}
	if s.LogWriter != nil {
		s.logMu.Lock()
		io.WriteString(s.LogWriter, line)
		s.logMu.Unlock()
		return
	}
	if path := s.logPath(); path != "" {
		s.logMu.Lock()
		if s.sink == nil || s.sink.path != path {
			if s.sink != nil {
				s.sink.close()
			}
			s.sink = &logSink{path: path, max: s.logMaxBytes()}
		}
		sink := s.sink
		s.logMu.Unlock()
		sink.write(line)
	}
	if logStdoutEnabled() {
		s.logMu.Lock()
		io.WriteString(os.Stdout, line)
		s.logMu.Unlock()
	}
}

func (s *Server) logPath() string {
	if s.LogPath != "" {
		if s.LogPath == "off" || s.LogPath == "none" {
			return ""
		}
		return s.LogPath
	}
	return config.GatewayLogPath()
}

func (s *Server) logMaxBytes() int64 {
	if s.LogMaxBytes > 0 {
		return s.LogMaxBytes
	}
	return config.GatewayLogMaxBytes()
}

// logEvent emits one structured event line. kv is key,value pairs;
// string values are logField-sanitized.
func (s *Server) logEvent(info *reqLogInfo, event string, kv ...any) {
	var b strings.Builder
	b.WriteString("time=")
	b.WriteString(time.Now().UTC().Format(time.RFC3339))
	b.WriteString(" level=info event=")
	b.WriteString(event)
	requestID, session := "-", "-"
	if info != nil {
		if info.requestID != "" {
			requestID = info.requestID
		}
		if info.session != "" {
			session = info.session
		}
	}
	b.WriteString(" request_id=")
	b.WriteString(requestID)
	b.WriteString(" session=")
	b.WriteString(session)
	for i := 0; i+1 < len(kv); i += 2 {
		key, _ := kv[i].(string)
		b.WriteString(" ")
		b.WriteString(key)
		b.WriteString("=")
		switch v := kv[i+1].(type) {
		case string:
			if key == "account" {
				v = transport.MaskAccountForLog(v, config.Get("account_email_"+v))
			}
			b.WriteString(logField(v))
		case bool:
			fmt.Fprintf(&b, "%t", v)
		case int:
			fmt.Fprintf(&b, "%d", v)
		case int64:
			fmt.Fprintf(&b, "%d", v)
		default:
			b.WriteString(logField(fmt.Sprint(v)))
		}
	}
	b.WriteString("\n")
	s.writeLog(b.String())
}

// --- request middleware ---

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Flush preserves streaming (SSE) through the wrapper.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		if !w.wrote {
			w.WriteHeader(http.StatusOK)
		}
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func newRequestID() string {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// withRequestLog assigns a request id (echoed as X-Request-Id so
// Hermes-side logs can be matched) and emits the request event
// line: endpoint, session hash, account, models, mode, stage
// timings, Hermes-facing status and result. Healthy /health polls
// are skipped so watchdog checks do not drown real requests; a
// degraded health result is logged.
func (s *Server) withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := &reqLogInfo{
			requestID:    newRequestID(),
			session:      "-",
			account:      "-",
			mode:         "-",
			firstTokenMs: -1,
		}
		w.Header().Set("X-Request-Id", info.requestID)
		r = r.WithContext(context.WithValue(r.Context(), reqLogKey{}, info))
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/health" && sw.status == http.StatusOK {
			return
		}
		result := "ok"
		if sw.status >= 400 || info.failed {
			result = "error"
		}
		modelSent := info.modelSent
		if modelSent == "" {
			modelSent = "-"
		}
		s.logEvent(info, "request",
			"endpoint", r.URL.Path,
			"account", info.account,
			"model_requested", info.modelRequested,
			"model_sent", modelSent,
			"mode", info.mode,
			"attempts", info.attempts,
			"failover", info.failover,
			"queue_ms", info.queueMs,
			"first_token_ms", info.firstTokenMs,
			"upstream_ms", info.upstreamMs,
			"duration_ms", time.Since(start).Milliseconds(),
			"status", sw.status,
			"result", result,
			"rotated", info.rotated,
		)
	})
}

// requestedOrDash marks "client sent no model" explicitly so the
// log does not claim the defaulted model was requested.
func requestedOrDash(model string) string {
	if model == "" {
		return "-"
	}
	return model
}
