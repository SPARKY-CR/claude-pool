// Package gateway exposes the pooled Claude accounts as a local
// OpenAI/Anthropic-compatible API so other agents (Hermes, OpenCode,
// ...) can use it as their model provider.
//
// Session affinity keeps each agent conversation in one Claude web
// conversation on one pooled account, sending only new turns (delta)
// per request instead of the full history. When that account is rate
// limited, the next healthy account receives a compact recap once and
// then delta again, so rotation stays invisible to the agent.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"claude/internal/accounts"
	"claude/internal/config"
	"claude/internal/health"
	"claude/internal/limits"
	"claude/internal/transport"
)

// CoreRequest is one completion against one pooled account.
// ConversationID reuses an existing web conversation when set.
type CoreRequest struct {
	Prompt         string
	Model          string
	Effort         string
	ConversationID string
	// ProjectUUID creates a fresh conversation inside this
	// Claude Project (header inherited, not resent).
	ProjectUUID string
	// ParentUUID is the last assistant message uuid in the
	// reused conversation (browser parent_message_uuid).
	ParentUUID string
}

type Result struct {
	Text         string
	Thinking     string
	Calls        []ToolCall              // validated tool calls, protocol already stripped
	ConvID       string                  // web conversation used (empty for official API)
	ParentUUID   string                  // assistant message uuid of this reply, next parent
	MessageLimit []transport.LimitWindow // stream message_limit windows
}

// Runner executes a request on one account. onText receives streamed
// text deltas. ResetTime returns the unix reset time for a limited
// account, or 0 when unknown. Usage returns real quota windows when
// the usage endpoint provides them.
type Runner interface {
	Run(ctx context.Context, account string, req CoreRequest, onText func(string)) (Result, error)
	ResetTime(ctx context.Context, account string) int64
	Usage(ctx context.Context, account string) ([]transport.UsageWindow, error)
}

// gwRequest is one agent request, normalized from either API shape.
type gwRequest struct {
	System     string
	Tools      []Tool
	ToolChoice string
	Turns      []Turn
	Model      string
	// RequestedModel is what the client asked for before any
	// defaulting, for honest logging ("" = client sent none).
	RequestedModel string
	Effort         string
	// MaxTokens is the client's output cap (0 = unset). The web
	// route cannot enforce it; the official fallback sends it
	// instead of a hard-coded value.
	MaxTokens int
	SessionID string // optional X-Session-Id header from the agent
}

// outcome is a completed request plus reporting details.
type outcome struct {
	Result        Result
	Account       string                  // pooled account used, or "official"
	PromptSent    string                  // what was actually sent
	ContextTokens int                     // estimated full context incl. cached delta history
	Usage         []transport.UsageWindow // real quota windows, when known
	Rotated       bool                    // long session rotated to fresh context
}

type Server struct {
	APIKey string
	Runner Runner
	Pool   *accounts.Pool
	Proxy  string

	// Official API fallback (off by default; see official.go).
	OfficialEnabled bool
	OfficialKey     string
	OfficialBase    string
	OfficialHTTP    *http.Client
	officialSet     bool

	// RotationThreshold overrides the long-session rotation
	// threshold in estimated tokens (0 = config/default, negative
	// disables). See rotation.go.
	RotationThreshold int

	// BindHost is the address Serve bound ("" in tests embedding
	// Handler directly: no Host check, the embedder owns it).
	// When set, requests whose Host header is not loopback (or
	// explicitly allowed) are refused: DNS-rebinding defence
	// (L1). AllowRemote records the explicit --allow-remote /
	// CLAUDE_ALLOW_REMOTE opt-in for a non-loopback bind (L2).
	BindHost     string
	AllowRemote  bool
	AllowedHosts []string

	// Impersonate is the sidecar base URL for the deep health
	// check ("" = resolve from env/config, "off" = no sidecar).
	Impersonate string
	// UpstreamTimeout bounds one completion (0 = env/config/
	// default 10m, negative disables). ShortTimeout bounds usage/
	// models/reset calls (default 30s). HealthTimeout bounds the
	// sidecar probe (default 2s). See hardening.go.
	UpstreamTimeout time.Duration
	ShortTimeout    time.Duration
	HealthTimeout   time.Duration
	// SidecarReadyTimeout bounds the startup wait for a
	// configured sidecar to answer /health before account
	// validation/catalog refresh begin (0 = default 15s,
	// negative = do not wait). See waitForSidecarReady.
	SidecarReadyTimeout time.Duration
	// Pacer spaces upstream sends per account adaptively and
	// Telemetry records every attempt for self-measured
	// rate-limit timing (see pacing.go). Nil disables each;
	// New() enables both from env/config.
	Pacer     *limits.Pacer
	Telemetry *limits.Store

	// LogWriter, when set, receives all structured log lines
	// (tests/custom sinks). Otherwise lines go to the gateway
	// log file (LogPath or ~/.claude_gateway.log, chmod 600,
	// rotated at LogMaxBytes) and stdout. Never content/secrets.
	LogWriter   io.Writer
	LogPath     string
	LogMaxBytes int64
	sink        *logSink

	// mu guards short bookkeeping sections only (session/memory
	// maps, pool pick + mark-used). Completions themselves run
	// concurrently across sessions; see lockSession.
	mu             sync.Mutex
	sessionLocksMu sync.Mutex
	sessionLocks   map[string]*sessionLockEntry
	modelsMu       sync.Mutex
	modelsCache    *modelCatalog
	modelsFetching chan struct{} // non-nil while a catalog fetch runs
	logMu          sync.Mutex
	sessions       map[string]*gwSession
	memory         map[string]*memoryEntry // rotated-out history index (memory.go)
	auxConvs       map[string]string       // account -> reused auxiliary conversation
	orphanConvs    map[string]string       // account -> created-but-unused conversation
	// Cross-process merge bookkeeping (B17): keys/accounts this
	// process changed since load/last save win over the on-disk
	// copy at save time; everything else takes the disk copy, so
	// a second gateway process's updates are not overwritten by
	// this process's stale in-memory state. deletedAux/Orphans
	// are tombstones (account -> deleted conv ids) so a deletion
	// is not resurrected by another process's stale copy.
	dirtySessions  map[string]bool
	dirtyAux       map[string]bool
	dirtyOrphans   map[string]bool
	dirtyMemory    map[string]bool
	deletedAux     map[string]map[string]bool
	deletedOrphans map[string]map[string]bool
	// ProjectMode overrides Claude Projects mode (nil = env/config,
	// default off). projectCache maps account|headerHash -> project.
	ProjectMode  *bool
	projectCache map[string]projectCacheEntry
	// projectFlight single-flights ensureProject per
	// account|headerHash so concurrent first requests do not all
	// run EnsureProject (duplicate project creation). Guarded by mu.
	projectFlight map[string]*projectFlightCall
	// HealthProbe overrides read-only account validation (tests);
	// nil uses health.RealProbe through Proxy. healthCache is the
	// last check picture served by deep /health without network.
	HealthProbe  health.Probe
	healthMu     sync.Mutex
	healthCache  []health.Result
	usageMu      sync.Mutex
	usageCache   map[string]usageEntry
	modelsFailAt time.Time
}

func New(apiKey, proxy string) *Server {
	return &Server{
		APIKey:          apiKey,
		Runner:          &realRunner{proxy: proxy},
		Pool:            &accounts.Pool{OrderCfg: config.Get("pool_order")},
		Proxy:           proxy,
		Impersonate:     transport.ResolveImpersonate(""),
		OfficialEnabled: officialFallbackEnabled(),
		officialSet:     true,
		Pacer:           limits.NewPacer(),
		Telemetry:       limits.NewStore(),
	}
}

// KeyPath is where the generated local API key is stored.
func KeyPath() string { return filepath.Join(config.Home(), ".claude_api_key") }

// LoadOrCreateKey returns the stored local API key, generating and
// saving one (chmod 600) on first use.
func LoadOrCreateKey() (string, bool, error) {
	config.TightenPrivate(KeyPath())
	if b, err := os.ReadFile(KeyPath()); err == nil {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, false, nil
		}
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", false, err
	}
	key := "sk-local-" + hex.EncodeToString(buf)
	if err := config.WritePrivate(KeyPath(), []byte(key+"\n")); err != nil {
		return "", false, err
	}
	return key, true, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", s.auth(s.handleModels))
	mux.HandleFunc("/v1/chat/completions", s.auth(s.handleChat))
	mux.HandleFunc("/v1/messages", s.auth(s.handleMessages))
	mux.HandleFunc("/v1/messages/count_tokens", s.auth(s.handleCountTokens))
	mux.HandleFunc("/v1/usage", s.auth(s.handleUsage))
	mux.HandleFunc("/v1/limits", s.auth(s.handleLimits))
	mux.HandleFunc("/v1/accounts", s.auth(s.handleAccounts))
	mux.HandleFunc("/health", s.handleHealth)
	return s.withRequestLog(s.withHostCheck(mux))
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if got == "" {
			got = r.Header.Get("x-api-key")
		}
		if s.APIKey == "" || subtle.ConstantTimeCompare([]byte(got), []byte(s.APIKey)) != 1 {
			writeAPIError(w, r, 401, "authentication_error", "Invalid or missing API key.")
			return
		}
		next(w, r)
	}
}

func sessionHeader(r *http.Request) string {
	for _, h := range []string{"X-Session-Id", "X-Claude-Session", "X-Conversation-Id"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

func isAnthropic(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/messages") }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// writeAPIError renders the error in the shape the caller expects.
func writeAPIError(w http.ResponseWriter, r *http.Request, status int, typ, msg string) {
	if isAnthropic(r) {
		writeJSON(w, status, map[string]any{
			"type":  "error",
			"error": map[string]any{"type": typ, "message": msg},
		})
		return
	}
	code := typ
	if status == 429 {
		code = "rate_limit_exceeded"
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": code},
	})
}

// handleUsage reports real quota windows per pooled account (from the
// usage endpoint), clearly separated from token estimates. Auth required.
func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, r, 405, "invalid_request_error", "Method not allowed.")
		return
	}
	type accountUsage struct {
		Account string `json:"account"`
		Email   string `json:"email,omitempty"`
		Windows []any  `json:"windows,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	var out []accountUsage
	for _, account := range transport.ListAccounts() {
		entry := accountUsage{Account: account, Email: accounts.EmailOf(account)}
		ctx, cancel := s.withShortTimeout(r.Context())
		windows, err := s.Runner.Usage(ctx, account)
		cancel()
		if err != nil {
			entry.Error = "usage unavailable"
		}
		for _, win := range windows {
			entry.Windows = append(entry.Windows, map[string]any{
				"name": win.Name, "percent_used": win.Percent, "resets_at": win.ResetsAt,
			})
		}
		out = append(out, entry)
	}
	writeJSON(w, 200, map[string]any{
		"accounts": out,
		"note": "percent_used and resets_at are real values from the usage " +
			"endpoint when present; token counts in completions are estimates.",
	})
}

// usageHeader renders real quota windows for a response header.
func usageHeader(out outcome) string {
	if len(out.Usage) == 0 {
		return ""
	}
	var parts []string
	parts = append(parts, "account="+out.Account)
	for _, win := range out.Usage {
		part := fmt.Sprintf("%s=%.0f%%", win.Name, win.Percent)
		if win.ResetsAt != "" {
			part += "; resets_at=" + win.ResetsAt
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

// errAllLimited carries the earliest reset across the pool.
type errAllLimited struct{ reset int64 }

func (e *errAllLimited) Error() string {
	if e.reset > 0 {
		return fmt.Sprintf("All accounts are rate limited. Earliest reset at %s.",
			time.Unix(e.reset, 0).Format("2006-01-02 15:04"))
	}
	return "All accounts are rate limited."
}

// complete runs one agent request against the pool with session
// affinity: delta into the existing conversation when possible, recap
// once on account switch, full compressed context otherwise. On 429
// the account is marked limited until reset and the same request
// retries on the next healthy account (each at most once). Auth/blocked
// failures try the remaining accounts, then the official API fallback
// when explicitly enabled. Retrying stops once text has streamed.
//
// Only this session is serialized (see lockSession); other sessions
// complete concurrently. The whole completion is bounded by the
// upstream timeout, and a client disconnect cancels the upstream
// request through ctx. Auxiliary side calls (title/summary) reuse a
// dedicated conversation and never touch session state. Every pool
// decision, conversation creation/reuse reason, upstream attempt and
// rate-limit decision is logged (see logging.go) without content.
func (s *Server) complete(ctx context.Context, req gwRequest, onText func(string)) (out outcome, err error) {
	info := reqLogInfoFrom(ctx)
	if info == nil {
		info = &reqLogInfo{session: "-", account: "-", mode: "-", firstTokenMs: -1}
	}
	completeStart := time.Now()
	info.session = sessionHashShort(sessionStoreKey(req))
	info.modelRequested = req.RequestedModel
	if info.modelRequested == "" {
		info.modelRequested = req.Model
	}
	if info.modelRequested == "" {
		info.modelRequested = "-"
	}
	queueStart := time.Now()
	// Serialize on the matched session's key, not only this
	// request's store key: matching scans every stored session,
	// so a conversation stored under another key (system text
	// changed, X-Session-Id present on only some requests) must
	// still take the same lock as its other requests. Peek the
	// match, lock that key, then re-check under the lock; if a
	// different session became the match meanwhile, release and
	// retry on its key (one lock held at a time, bounded).
	lockKey := sessionStoreKey(req)
	var unlock func()
	var lockedMatch sessionMatch
	for attempt := 0; ; attempt++ {
		s.mu.Lock()
		if m := s.matchSessionLocked(req); m.key != "" {
			lockKey = m.key
		}
		s.mu.Unlock()
		var err error
		unlock, err = s.lockSession(ctx, lockKey)
		if err != nil {
			return outcome{}, err
		}
		s.mu.Lock()
		m := s.matchSessionLocked(req)
		s.mu.Unlock()
		lockedMatch = m
		if m.key == "" || m.key == lockKey || attempt >= 3 {
			break
		}
		unlock()
		lockKey = m.key
	}
	defer unlock()
	info.session = sessionHashShort(lockKey)
	info.queueMs = time.Since(queueStart).Milliseconds()
	if d := s.upstreamTimeout(); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	ctx = transport.WithRequestID(ctx, info.requestID)
	defer func() {
		info.account = out.Account
		if info.account == "" {
			info.account = "-"
		}
		info.rotated = out.Rotated
		info.failed = err != nil
	}()
	pool := s.Pool
	if pool == nil {
		pool = &accounts.Pool{OrderCfg: config.Get("pool_order")}
	}
	if len(transport.ListAccounts()) == 0 {
		if s.officialReady() {
			s.logEvent(info, "pool_decision",
				"account", "official", "reason", "no_accounts", "attempt", 1)
			return s.officialOutcome(ctx, req, onText)
		}
		return outcome{}, errors.New("No accounts saved. Run setup first.")
	}
	webModel, modelEnabled := s.resolveWebModel(ctx, req.Model)
	info.modelSent = webModel
	if info.modelSent == "" {
		info.modelSent = "default"
	}
	// Short bookkeeping section: snapshot the stored session (the
	// stored object is never mutated in place, and the copy keeps
	// this completion stable while other sessions store theirs)
	// and resolve retrieval. No network calls under s.mu.
	s.mu.Lock()
	match := lockedMatch // N10: reuse, do not rescan
	if match.sess != nil {
		if cur := s.sessions[match.key]; cur != nil {
			match.sess = cur
		}
	}
	// Deep copy (Convs AND Parents/slices): sharing the stored
	// Parents map raced with forgetConv's delete and could abort
	// the process with a concurrent map read/write fatal.
	sess := cloneSession(match.sess)
	hadStored := s.sessions[sessionStoreKey(req)] != nil
	var delta, prior []Turn
	if sess != nil {
		prior = req.Turns[:match.deltaStart]
		delta = req.Turns[match.deltaStart:]
	}
	rotate := s.shouldRotate(sess, prior, delta)
	// Retrieval of rotated-out detail for a referencing message.
	retrievalBlock, retrievedNow := "", []string(nil)
	if sess != nil && !rotate {
		retrievalBlock, retrievedNow = s.retrieveLocked(sess, delta)
	}
	s.mu.Unlock()

	aux := sess == nil && isAuxiliary(req)
	outcomeKind := "new"
	switch {
	case aux:
		outcomeKind = "auxiliary"
	case sess != nil && rotate:
		outcomeKind = "rotation"
	case sess != nil:
		outcomeKind = "delta"
	case hadStored:
		outcomeKind = "fork"
	}
	toolsChars := 0
	for _, t := range slimTools(req.Tools) {
		toolsChars += runeLen(t.Name) + runeLen(t.Description) + len(t.Schema)
	}
	historyChars := runeLen(renderTurns(req.Turns))
	s.logEvent(info, "session",
		"system_chars", runeLen(req.System),
		"tools_count", len(req.Tools),
		"tools_slim_chars", toolsChars,
		"history_chars", historyChars,
		"outcome", outcomeKind,
		"match_reason", match.reason,
		"matched_turns", match.matched,
		"turns", len(req.Turns),
		"delta_turns", len(delta),
		"model_requested", info.modelRequested,
		"model_sent", info.modelSent,
	)

	fullPrompt := buildPrompt(req.System, req.Tools, req.ToolChoice, req.Turns)
	// One semantic-summary attempt in the old conversation before
	// rotating; failure falls back to the deterministic summary.
	// It is not a client turn and never reaches the client.
	semantic := ""
	if rotate {
		semantic = s.semanticSummary(ctx, sess, webModel)
	}

	tried := map[string]bool{}
	revalidated := map[string]bool{}
	// Failure classes are tracked separately: the billed
	// official fallback is only for auth/blocked on EVERY
	// account. A 5xx/network error or any rate limit must never
	// reach it (see official.go contract).
	var authErr error      // proven auth-invalid only (401 / explicit 403)
	var transientErr error // status 0 / 5xx
	sawRateLimit := false  // any 429 attempt this request
	convGone := false      // pinned conversation vanished; retry same account fresh
	for {
		if ctx.Err() != nil {
			return outcome{}, ctx.Err()
		}
		// A guessed/stale limited mark on the affinity account is
		// revalidated against usage before we abandon the session
		// conversation for a recap elsewhere.
		if sess != nil && !aux && !tried[sess.Account] && !revalidated[sess.Account] {
			if mark := accounts.MarkOf(sess.Account); markRevalidatable(mark, time.Now().Unix()) {
				revalidated[sess.Account] = true
				if !s.revalidateLimited(ctx, info, sess.Account) {
					mark = accounts.MarkOf(sess.Account)
					s.logEvent(info, "rate_limit",
						"kind", "affinity_limited_skip",
						"account", sess.Account,
						"reset_at", mark.Until,
						"reset_source", mark.Source,
					)
				}
			}
		}
		// Pick + mark-used in one short section so concurrent
		// sessions spread over the pool instead of piling onto
		// the same least-recently-used account.
		s.mu.Lock()
		s.loadSessionsLocked()
		account, pickReason := "", "pool_lru"
		if aux {
			pickReason = "auxiliary"
			// Prefer a healthy account that already has an
			// auxiliary conversation to reuse.
			for _, cand := range pool.Order() {
				if !tried[cand] && s.auxConvs[cand] != "" && !accounts.IsInvalid(cand) &&
					accounts.LimitedUntil(cand) <= time.Now().Unix() {
					account = cand
					break
				}
			}
			if account == "" {
				account = pool.Pick(tried)
			}
		} else if sess != nil && !tried[sess.Account] && !accounts.IsInvalid(sess.Account) &&
			accounts.LimitedUntil(sess.Account) <= time.Now().Unix() &&
			(len(modelEnabled) == 0 || modelEnabled[sess.Account]) {
			account, pickReason = sess.Account, "affinity"
		} else if len(modelEnabled) > 0 {
			// Prefer an account where Claude says this model is
			// selectable; fall back to the whole pool after those.
			restricted := map[string]bool{}
			for a := range tried {
				restricted[a] = true
			}
			for _, a := range pool.Order() {
				if !modelEnabled[a] {
					restricted[a] = true
				}
			}
			account = pool.Pick(restricted)
			pickReason = "model_enabled"
			if account == "" {
				account = pool.Pick(tried)
				pickReason = "pool_lru"
			}
		} else {
			account = pool.Pick(tried)
		}
		// Ready-account dispatch: never queue behind a long
		// learned pacing wait when another healthy account can
		// send now (live 2026-12-24: 60s spacing on a near-limit
		// account made a tiny request wait 25s, then fail over).
		// Affinity keeps a higher bar: switching costs a recap.
		if account != "" && s.Pacer != nil {
			threshold := 3 * time.Second
			if pickReason == "affinity" {
				threshold = 15 * time.Second
			}
			if s.Pacer.Estimate(paceKey(account, webModel)) > threshold {
				best, bestWait := "", threshold
				for _, cand := range pool.Order() {
					if cand == account || tried[cand] || accounts.IsInvalid(cand) ||
						accounts.LimitedUntil(cand) > time.Now().Unix() ||
						(len(modelEnabled) > 0 && !modelEnabled[cand]) {
						continue
					}
					if w := s.Pacer.Estimate(paceKey(cand, webModel)); w <= bestWait {
						best, bestWait = cand, w
					}
				}
				if best != "" {
					account, pickReason = best, "ready_account"
				}
			}
		}
		// Limited accounts being skipped, with reset + source, so
		// a stale-mark skip is visible in the log.
		var skipped []string
		nowUnix := time.Now().Unix()
		for _, cand := range pool.Order() {
			if cand == account || tried[cand] {
				continue
			}
			if mark := accounts.MarkOf(cand); mark.Until > nowUnix {
				skipped = append(skipped,
					fmt.Sprintf("%s:%d:%s", cand, mark.Until, mark.Source))
			}
		}
		if account != "" {
			accounts.MarkUsed(account)
		}
		s.mu.Unlock()
		attempt := info.attempts + 1
		skippedField := "-"
		if len(skipped) > 0 {
			skippedField = strings.Join(skipped, ",")
		}
		skippedInvalidField := "-"
		if inv := skippedInvalid(pool.Order(), tried, account); len(inv) > 0 {
			skippedInvalidField = strings.Join(inv, ",")
		}
		s.logEvent(info, "pool_decision",
			"account", account,
			"reason", pickReason,
			"attempt", attempt,
			"failover", attempt > 1,
			"skipped_limited", skippedField,
			"skipped_invalid", skippedInvalidField,
		)
		if account == "" {
			// Everything is limited or tried. Before answering
			// 429, revalidate one stale/guessed mark; a cleared
			// account gets picked on the next loop.
			cleared := false
			for _, cand := range pool.Order() {
				if tried[cand] || revalidated[cand] {
					continue
				}
				if mark := accounts.MarkOf(cand); markRevalidatable(mark, time.Now().Unix()) {
					revalidated[cand] = true
					if s.revalidateLimited(ctx, info, cand) {
						cleared = true
						break
					}
				}
			}
			if cleared {
				continue
			}
			// Classify the untried accounts. The billed
			// official fallback fires only when every account
			// is auth-failed or invalid: any rate limit (tried
			// 429 or an untried limited mark) answers 429 with
			// Retry-After, and any transient 5xx/network
			// failure answers that error -- neither is billed.
			untriedLimited, untriedInvalid, untriedOther := false, false, false
			for _, cand := range pool.Order() {
				if tried[cand] {
					continue
				}
				switch {
				case accounts.LimitedUntil(cand) > time.Now().Unix():
					untriedLimited = true
				case accounts.IsInvalid(cand):
					untriedInvalid = true
				default:
					untriedOther = true
				}
			}
			rateLimited := sawRateLimit || untriedLimited
			if !rateLimited && transientErr == nil && !untriedOther &&
				(authErr != nil || untriedInvalid) {
				if s.officialReady() {
					reason := "all_invalid"
					if authErr != nil {
						reason = "auth_blocked"
					}
					s.logEvent(info, "pool_decision",
						"account", "official", "reason", reason,
						"attempt", attempt)
					return s.officialOutcome(ctx, req, onText)
				}
				if authErr != nil {
					return outcome{}, authErr
				}
				return outcome{}, &transport.Error{
					Status: 401,
					Msg:    "All pooled accounts are invalid or expired. Run claude accounts, then claude setup with a fresh sessionKey.",
				}
			}
			if !rateLimited && transientErr != nil {
				return outcome{}, transientErr
			}
			if !rateLimited && authErr != nil {
				return outcome{}, authErr
			}
			// Rate-limited: fall through to the 429 answer.
			name, reset := pool.EarliestReset()
			source := "-"
			if name != "" {
				source = accounts.MarkOf(name).Source
			}
			if reset <= time.Now().Unix() {
				// Short burst limits are not marked; tell the
				// agent to retry after the learned spacing
				// instead of a guessed quota reset.
				reset = time.Now().Unix() + 30
				if s.Pacer != nil && len(pool.Order()) > 0 {
					if sp := int64(s.Pacer.Spacing(paceKey(pool.Order()[0], webModel)).Seconds()); sp > 0 {
						reset = time.Now().Unix() + sp
					}
				}
				source = "measured_spacing"
			}
			s.logEvent(info, "rate_limit",
				"kind", "all_limited",
				"account", name,
				"reset_at", reset,
				"reset_source", source,
			)
			return outcome{}, &errAllLimited{reset: reset}
		}
		tried[account] = true
		info.attempts = attempt
		info.failover = attempt > 1

		// Decide mode, conversation and the explicit reason a
		// web conversation is created or reused.
		mode, convID, convReason := "full", "", "new_session"
		if hadStored {
			convReason = "fork"
		}
		if attempt > 1 {
			convReason = "failover_retry"
		}
		switch {
		case aux:
			mode = "auxiliary"
			if !convGone {
				convID = s.auxConv(account)
			}
			if convID != "" {
				convReason = "aux_reuse"
			} else if convGone {
				convReason = "conv_gone"
			} else {
				convReason = "auxiliary"
			}
		case rotate && !convGone:
			mode, convReason = "rotation", "rotation"
		case sess != nil && account == sess.Account && !convGone:
			mode, convID, convReason = "delta", sess.ConvID, "delta"
		case sess != nil && account != sess.Account:
			mode = "recap"
			if known := sess.Convs[account]; known != "" && !convGone {
				convID, convReason = known, "account_switch_reuse"
			} else if convGone {
				convReason = "conv_gone"
			} else {
				convReason = "account_switch"
			}
		case convGone:
			convReason = "conv_gone"
		}
		// Inline-created conversations are not safely reusable after a
		// failed first send: Claude may never have created the chat, and
		// continuing its locally generated id returns 404. Always let
		// the runner create a fresh conversation when convID is empty.
		convKind := "create"
		if convID != "" {
			convKind = "reuse"
		}
		s.logEvent(info, "conv_"+convKind,
			"account", account,
			"mode", mode,
			"reason", convReason,
			"turns", len(req.Turns),
			"delta_turns", len(delta),
			"attempt", attempt,
		)

		// Claude Projects mode: seed/refresh the slimmed header
		// in this account's project once per header version; a
		// fresh chat then inherits it and the prompt carries no
		// header. Failure falls back to the full-header prompt.
		projectUUID := ""
		headless := false
		headerChars := 0
		if s.projectMode() && !aux && convID != "" && (strings.TrimSpace(req.System) != "" || len(req.Tools) > 0) {
			headless = true // existing chat already holds header; no project API call (N2)
		} else if s.projectMode() && !aux && (strings.TrimSpace(req.System) != "" || len(req.Tools) > 0) {
			header, headerHash := projectHeader(req.System, req.Tools)
			headerChars = runeLen(header)
			uuid, seeded, perr := s.ensureProject(ctx, account, header, headerHash)
			if perr != nil || uuid == "" {
				s.logEvent(info, "project_fallback",
					"account", account, "mode", mode,
					"header_chars", runeLen(header),
					"error_code", errorCode(perr))
			} else {
				projectUUID = uuid
				// Header lives in project knowledge; resending
				// it into a reused/recap chat duplicated ~19k
				// chars per account switch (measured 2026-12-22:
				// recap prompts of 29852-30133 chars). A reused
				// chat already holds the header from creation
				// or inherits it from the project.
				headless = true
				s.logEvent(info, "project",
					"account", account, "mode", mode,
					"seeded", seeded, "headless", headless,
					"header_chars", runeLen(header),
					"header_hash", headerHash[:8])
			}
		}

		// Choose what to send on this account.
		prompt := fullPrompt
		switch mode {
		case "rotation":
			if headless {
				prompt = buildRotationPromptHead(choiceLine(req.ToolChoice), prior, delta, semantic)
			} else {
				prompt = buildRotationPromptMemory(req.System, req.Tools, req.ToolChoice, prior, delta, semantic)
			}
		case "delta":
			prompt = injectRetrieval(buildDeltaPrompt(req.Tools, req.ToolChoice,
				toolsHash(req.Tools) != sess.ToolsHash, delta), retrievalBlock)
			// Reminders the web conversation already holds are
			// not resent in the delta.
			known := reminderHashes(req.System)
			for _, t := range prior {
				for h := range reminderHashes(t.Text) {
					known[h] = true
				}
			}
			prompt = dedupeReminders(prompt, known)
			if match.reason == "system_changed" && strings.TrimSpace(req.System) != "" {
				prompt = "[System instructions updated. Use these from now on.]\n" +
					slimSystem(req.System) + "\n\n" + prompt
			}
		case "recap":
			if headless {
				prompt = injectRetrieval(buildRecapPromptHead(choiceLine(req.ToolChoice), prior, delta), retrievalBlock)
			} else {
				prompt = injectRetrieval(buildRecapPrompt(req.System, req.Tools, req.ToolChoice, prior, delta), retrievalBlock)
			}
		default:
			if headless {
				prompt = buildPromptWithHead(choiceLine(req.ToolChoice), req.Turns, maxPromptChars)
			}
		}

		// Pace the send behind the account's learned spacing,
		// then run it. A short (burst) 429 with no other healthy
		// account to fail over to is retried here with backoff
		// honoring Retry-After, instead of returning a 429 the
		// agent would sleep minutes on. Every attempt is
		// recorded for self-measured limit timing.
		convTurns := 0
		if sess != nil {
			convTurns = len(sess.TurnHashes)
		}
		backoffs := retryBackoffs()
		inlineCreated := convID == ""
		effectiveChars := runeLen(prompt) + headerChars
		if mode == "delta" {
			effectiveChars += historyChars
		}
		var res Result
		var runErr error
		streamed := false
		for retry := 0; ; retry++ {
			if retry == 0 {
				if err := s.paceWait(ctx, info, account, webModel); err != nil {
					return outcome{}, err
				}
			} else if s.Pacer != nil {
				// Retry backoff already waited; do not stack a
				// pacing wait on top of it.
				s.Pacer.MarkSent(paceKey(account, webModel))
			}
			attemptStart := time.Now()
			streamed = false
			sendProject := ""
			parentUUID := ""
			if convID == "" {
				sendProject = projectUUID
			} else if sess != nil {
				parentUUID = sess.Parents[account]
				if parentUUID == "" && account == sess.Account {
					parentUUID = sess.ParentUUID
				}
			}
			res, runErr = s.Runner.Run(ctx, account,
				CoreRequest{Prompt: prompt, Model: webModel, Effort: req.Effort, ConversationID: convID, ProjectUUID: sendProject, ParentUUID: parentUUID},
				func(t string) {
					if !streamed {
						info.firstTokenMs = time.Since(completeStart).Milliseconds()
					}
					streamed = true
					if onText != nil {
						onText(t)
					}
				})
			attemptMs := time.Since(attemptStart).Milliseconds()
			info.upstreamMs += attemptMs
			// Effective context the server processes: prompt
			// plus project-knowledge header plus history the
			// chat already holds. A 54-char delta in a 26k
			// context burst-limits like a 26k prompt.
			s.recordAttempt(account, webModel, mode, info.session,
				prompt, len(req.Turns), convTurns, attemptStart,
				info.firstTokenMs, runErr, res.MessageLimit, effectiveChars)
			if len(res.MessageLimit) > 0 {
				s.logEvent(info, "message_limit",
					"account", account, "model", webModel,
					"windows", formatLimitWindows(res.MessageLimit))
			}
			errMsg := "-"
			if runErr != nil {
				errMsg = sanitizeLogMsg(runErr.Error())
			}
			s.logEvent(info, "upstream",
				"account", account,
				"mode", mode,
				"conv", convKind,
				"conv_reason", convReason,
				"upstream_status", upstreamStatus(runErr),
				"error_code", errorCode(runErr),
				"error_msg", errMsg,
				"prompt_chars", runeLen(prompt),
				"duration_ms", attemptMs,
				"first_token_ms", info.firstTokenMs,
				"attempt", attempt,
				"retry", retry,
			)
			var te *transport.Error
			if runErr == nil || streamed || retry >= len(backoffs) ||
				!errors.As(runErr, &te) || te.Status != 429 ||
				!shortRateLimit(te) ||
				(len(tried) < len(transport.ListAccounts()) && pool.Pick(tried) != "") {
				// Small-context short 429: rotate immediately.
				// Large-context: rotation sends an ~11k recap
				// into the other account's burst bucket and
				// also 429s (live 2026-12-22); quiet retry on
				// the same conversation is cheaper.
				break
			}
			wait := backoffs[retry]
			if ra := retryAfterSeconds(te.RetryAfter); ra > int64(wait.Seconds()) {
				wait = time.Duration(ra) * time.Second
			}
			s.logEvent(info, "rate_limit",
				"kind", "short_429_retry",
				"account", account,
				"retry", retry+1,
				"wait_sec", int(wait.Seconds()),
				"retry_after", te.RetryAfter,
			)
			// Retry shape: an inline-created chat whose first
			// send failed may not exist server-side, so mint a
			// fresh one (headless inside the project). An
			// existing conversation is retried as-is with the
			// same delta and parent, like a browser resend:
			// minting a fresh chat with the full history only
			// adds another large prompt to a burst window that
			// is already limited (measured 2026-12-22).
			if inlineCreated {
				// Mint a fresh chat, but keep this mode's prompt:
				// for full/auxiliary it already is the full (or
				// headless) prompt, and for rotation/recap the
				// compact seed is the point -- replacing it with
				// the full history would send the largest prompt
				// into a burst window that is already limited,
				// while the session is still recorded as rotated.
				// The retry re-enters the same project (sendProject
				// is recomputed from convID == ""), so a headless
				// seed still inherits its header.
				convID = ""
				convKind = "create"
				convReason = "short_429_fresh_retry"
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return outcome{}, ctx.Err()
			case <-timer.C:
			}
		}
		if runErr != nil {
			if !streamed {
				s.noteAccountOutcome(info, account, runErr)
			}
			// Never persist a failed inline-created conversation id for
			// later reuse; it may not exist server-side.
			var te *transport.Error
			if errors.As(runErr, &te) && !streamed {
				switch {
				case te.Status == 429:
					sawRateLimit = true
					if shortRateLimit(te) && te.RetryAfter != "" {
						// Burst limit: fail over without marking
						// the account limited (Retry-After 0/short
						// is not an exhausted quota).
						s.logEvent(info, "rate_limit",
							"kind", "short_429_failover",
							"account", account,
							"retry_after", te.RetryAfter,
						)
					} else {
						s.markLimitedFromError(ctx, info, account, te)
					}
					continue
				case te.Status == 404 && convID != "":
					// Stored conversation is gone: forget it and
					// retry the same account with a fresh one.
					s.forgetConv(account, convID)
					convGone = true
					delete(tried, account)
					continue
				case te.Status == 403 && !transport.IsAuthInvalid(runErr):
					// Bare 403: Cloudflare/WAF/network block, not
					// proof the cookie died. Fail over as
					// transient; never bench as invalid and
					// never trigger the billed official fallback.
					if transientErr == nil {
						transientErr = runErr
					}
					continue
				case te.Status == 0 || te.Status >= 500:
					// Account-local failure (bad cookie file,
					// proxy/sidecar down, upstream 5xx): try
					// the next pool account instead of dying.
					// Transient, not auth: never the billed
					// official fallback.
					if transientErr == nil {
						transientErr = runErr
					}
					continue
				case transport.IsAuthInvalid(runErr):
					if authErr == nil {
						authErr = runErr
					}
					continue
				}
			}
			return outcome{}, runErr
		}

		s.noteAccountOutcome(info, account, nil)
		// Validate tool output; one repair retry in the same
		// conversation when malformed. With tools the handlers buffer,
		// so neither the protocol nor the repair reaches the client.
		res = s.validateAndRepair(ctx, req, account, webModel, res)
		if res.ConvID == "" {
			res.ConvID = convID
		}
		estTokens := estimateTokens(prompt) + estimateTokens(res.Text)
		rotations, turnsAtRotation := 0, 0
		if sess != nil {
			rotations, turnsAtRotation = sess.Rotations, sess.TurnsAtRotation
			if mode == "delta" {
				estTokens += sess.EstTokens // delta into existing conversation
			}
		}
		retrievedIDs := []string(nil)
		if sess != nil {
			retrievedIDs = append(retrievedIDs, sess.RetrievedIDs...)
		}
		retrievedIDs = append(retrievedIDs, retrievedNow...)
		// Short bookkeeping section: persist aux/orphan state,
		// index rotated-out turns, store the session for delta.
		s.mu.Lock()
		s.loadSessionsLocked()
		if aux {
			if res.ConvID != "" {
				s.auxConvs[account] = res.ConvID
				s.markDirtyLocked(&s.dirtyAux, account)
				s.clearTombstoneLocked(s.deletedAux, account, res.ConvID)
			}
			s.saveSessionsLocked()
		} else {
			preserveKey := ""
			if sess != nil {
				preserveKey = sess.Key
			}
			if rotate && !convGone {
				rotations++
				turnsAtRotation = len(req.Turns) + 1
				// Index the rotated-out older turns for later
				// retrieval, under the session's own key (the
				// key retrieval looks up), not this request's
				// store key.
				older := prior
				if len(prior) > recentTailTurns {
					older = prior[:len(prior)-recentTailTurns]
				}
				memKey := sessionStoreKey(req)
				if preserveKey != "" {
					memKey = preserveKey
				}
				s.indexRotatedLocked(memKey, older)
			}
			if res.ConvID != "" {
				s.storeSessionLocked(req, account, res.ConvID, res,
					estTokens, rotations, turnsAtRotation, retrievedIDs,
					preserveKey, rotate && !convGone)
			} else {
				s.saveSessionsLocked()
			}
		}
		s.mu.Unlock()
		info.mode = mode
		out = outcome{Result: res, Account: account, PromptSent: prompt, ContextTokens: estimateTokens(fullPrompt),
			Rotated: rotate && !convGone && !aux}
		out.Usage = s.cachedUsage(account)
		return out, nil
	}
}

// validateAndRepair parses tool calls out of res.Text, validating them
// against the offered tools. On a problem it asks the model once, in
// the same conversation, to re-emit in the strict format; if that also
// fails, protocol markers are stripped and no calls are returned.
func (s *Server) validateAndRepair(ctx context.Context, req gwRequest, account, webModel string, res Result) Result {
	if len(req.Tools) == 0 {
		// No tools were offered, so there is no protocol to
		// validate: a reply that merely mentions a tool-call tag
		// (explaining XML, this gateway, ...) is plain text.
		// Repairing it would spend an extra upstream turn after
		// the text may already have streamed, and store a
		// different assistant turn than the client received.
		res.Calls = nil
		return res
	}
	clean, calls, problem := validateToolOutputChoice(res.Text, req.Tools, req.ToolChoice)
	if problem == "" {
		res.Text, res.Calls = clean, calls
		return res
	}
	_ = s.paceWait(ctx, reqLogInfoFrom(ctx), account, webModel)
	repairStart := time.Now()
	repaired, err := s.Runner.Run(ctx, account, CoreRequest{
		Prompt:         repairPrompt(problem, res.Text, req.Tools),
		Model:          webModel,
		Effort:         req.Effort,
		ConversationID: res.ConvID,
		ParentUUID:     res.ParentUUID,
	}, nil)
	if err == nil && repaired.ParentUUID != "" {
		res.ParentUUID = repaired.ParentUUID
	}
	s.recordAttempt(account, webModel, "repair", "-", repairPrompt(problem, res.Text, req.Tools),
		len(req.Turns), 0, repairStart, -1, err, repaired.MessageLimit, 0)
	s.logEvent(reqLogInfoFrom(ctx), "upstream",
		"account", account,
		"mode", "repair",
		"conv", "reuse",
		"conv_reason", "tool_repair",
		"upstream_status", upstreamStatus(err),
		"error_code", errorCode(err),
		"duration_ms", time.Since(repairStart).Milliseconds(),
	)
	if err == nil {
		clean2, calls2, problem2 := validateToolOutputChoice(repaired.Text, req.Tools, req.ToolChoice)
		if problem2 == "" {
			res.Text, res.Calls = clean2, calls2
			if repaired.Thinking != "" {
				res.Thinking += repaired.Thinking
			}
			if repaired.ConvID != "" {
				res.ConvID = repaired.ConvID
			}
			return res
		}
	}
	// Repair failed: never leak the protocol to the client.
	res.Text, res.Calls = stripToolProtocol(res.Text), nil
	return res
}

func (s *Server) officialOutcome(ctx context.Context, req gwRequest, onText func(string)) (outcome, error) {
	if info := reqLogInfoFrom(ctx); info != nil {
		info.mode = "official"
		info.attempts++
		info.failover = info.attempts > 1
	}
	start := time.Now()
	res, err := s.officialCall(ctx, req)
	s.logEvent(reqLogInfoFrom(ctx), "upstream",
		"account", "official",
		"mode", "official",
		"conv", "none",
		"conv_reason", "official_fallback",
		"upstream_status", upstreamStatus(err),
		"error_code", errorCode(err),
		"duration_ms", time.Since(start).Milliseconds(),
	)
	if err != nil {
		return outcome{}, err
	}
	if onText != nil && res.Text != "" {
		onText(res.Text)
	}
	return outcome{
		Result:     res,
		Account:    "official",
		PromptSent: buildPrompt(req.System, req.Tools, req.ToolChoice, req.Turns),
	}, nil
}

// fail writes err in the caller's error shape.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		writeAPIError(w, r, 504, "api_error", friendlyErr(err))
		return
	}
	if errors.Is(err, context.Canceled) {
		writeAPIError(w, r, 499, "api_error", friendlyErr(err))
		return
	}
	var limited *errAllLimited
	if errors.As(err, &limited) {
		if limited.reset > 0 {
			w.Header().Set("Retry-After",
				fmt.Sprint(max64(0, limited.reset-time.Now().Unix())))
		}
		writeAPIError(w, r, 429, "rate_limit_error", limited.Error())
		return
	}
	var te *transport.Error
	if errors.As(err, &te) {
		status := te.Status
		if status < 400 || status > 599 {
			status = 502
		}
		typ := "api_error"
		if status == 429 {
			typ = "rate_limit_error"
		}
		writeAPIError(w, r, status, typ, te.Msg)
		return
	}
	writeAPIError(w, r, 502, "api_error", err.Error())
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// estimateTokens is a rough chars/4 estimate; the web endpoint does
// not report exact usage, so numbers are approximate by design. Real
// quota windows are reported separately (see /v1/usage and the
// X-Claude-Pool-Usage response header).
func estimateTokens(s string) int { return (len([]rune(s)) + 3) / 4 }

// webModel is the model id sent to the Claude web endpoint. API model
// ids from agents (e.g. claude-sonnet-4-5-20250929) are rejected there
// with HTTP 400, while the CLI works by sending no model and using the
// account default. So the gateway does the same, unless the user set an
// explicit web_model in config. The requested model name is still echoed
// back to the agent in responses.
func webModel() string { return config.Get("web_model") }

func effortFrom(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "minimal", "off":
		return "off"
	case "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return ""
}
