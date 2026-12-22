package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"claude/internal/config"
)

// Session affinity: the gateway remembers which Claude web conversation
// (on which pooled account) already holds a given agent conversation,
// so each request sends only the new turns (delta) instead of the full
// history. Only hashes of turns are stored, never their content.
// On an account switch a compact recap is sent once, then delta again.
// A history that does not extend the stored one (fork/edit) falls back
// to a full-context new conversation.

const (
	maxSessions  = 64
	sessionTTL   = 7 * 24 * time.Hour
	sessionsFile = ".claude_gateway_sessions"
)

type gwSession struct {
	Key     string `json:"key"`
	Account string `json:"account"`
	ConvID  string `json:"conv_id"`
	// Convs remembers this session's web conversation per pooled
	// account, so switching back to an account reuses its chat
	// instead of creating a new one every rotation.
	Convs      map[string]string `json:"convs,omitempty"`
	SystemHash string            `json:"system_hash"`
	ToolsHash  string            `json:"tools_hash"`
	TurnHashes []string          `json:"turn_hashes"`
	// EstTokens is the estimated size of the web conversation;
	// Rotations/TurnsAtRotation guard the rotation loop.
	EstTokens       int `json:"est_tokens,omitempty"`
	Rotations       int `json:"rotations,omitempty"`
	TurnsAtRotation int `json:"turns_at_rotation,omitempty"`
	// RetrievedIDs are memory-index segments already injected, so
	// retrieval does not repeat the same excerpt every turn.
	RetrievedIDs []string `json:"retrieved_ids,omitempty"`
	UpdatedAt    int64    `json:"updated_at"`
}

func hashOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func turnHash(t Turn) string {
	var calls strings.Builder
	for _, c := range t.Calls {
		calls.WriteString(c.ID + "|" + c.Name + "|" + c.Arguments + ";")
	}
	errFlag := ""
	if t.CallErr {
		errFlag = "err"
	}
	return hashOf(t.Role, t.Text, calls.String(), t.CallID, errFlag)
}

func turnHashes(turns []Turn) []string {
	out := make([]string, len(turns))
	for i, t := range turns {
		out[i] = turnHash(t)
	}
	return out
}

func toolsHash(tools []Tool) string {
	var b strings.Builder
	for _, t := range tools {
		b.WriteString(t.Name + "|" + string(t.Schema) + ";")
	}
	return hashOf(b.String())
}

func sessionsPath() string { return filepath.Join(config.Home(), sessionsFile) }

// storedState is the on-disk gateway state: sessions plus the
// reused auxiliary conversation and orphan (created but unused)
// conversation per account. Older files without aux/orphans load
// fine; older binaries ignore the extra fields.
type storedState struct {
	Sessions []*gwSession      `json:"sessions"`
	Aux      map[string]string `json:"aux,omitempty"`
	Orphans  map[string]string `json:"orphans,omitempty"`
}

// loadSessionsLocked reads the persisted state once per Server.
// Caller holds s.mu.
func (s *Server) loadSessionsLocked() {
	if s.sessions != nil {
		return
	}
	s.sessions = map[string]*gwSession{}
	s.auxConvs = map[string]string{}
	s.orphanConvs = map[string]string{}
	b, err := os.ReadFile(sessionsPath())
	if err != nil {
		return
	}
	var stored storedState
	if json.Unmarshal(b, &stored) != nil {
		return
	}
	cutoff := time.Now().Add(-sessionTTL).Unix()
	for _, sess := range stored.Sessions {
		if sess != nil && sess.Key != "" && sess.UpdatedAt >= cutoff {
			s.sessions[sess.Key] = sess
		}
	}
	for account, conv := range stored.Aux {
		if conv != "" {
			s.auxConvs[account] = conv
		}
	}
	for account, conv := range stored.Orphans {
		if conv != "" {
			s.orphanConvs[account] = conv
		}
	}
}

// saveSessionsLocked persists the map chmod 600 with TTL/cap pruning.
// Caller holds s.mu.
func (s *Server) saveSessionsLocked() {
	cutoff := time.Now().Add(-sessionTTL).Unix()
	var list []*gwSession
	for key, sess := range s.sessions {
		if sess.UpdatedAt < cutoff {
			delete(s.sessions, key)
			continue
		}
		list = append(list, sess)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].UpdatedAt > list[j].UpdatedAt })
	if len(list) > maxSessions {
		for _, sess := range list[maxSessions:] {
			delete(s.sessions, sess.Key)
		}
		list = list[:maxSessions]
	}
	b, err := json.Marshal(storedState{
		Sessions: list,
		Aux:      s.auxConvs,
		Orphans:  s.orphanConvs,
	})
	if err != nil {
		return
	}
	// Atomic write under a file lock, so a second gateway process
	// cannot interleave a torn state file.
	config.WithFileLock(sessionsPath(), func() error {
		return config.WritePrivate(sessionsPath(), b)
	})
}

// findSessionLocked locates the stored session this request continues.
// With an explicit session header the key is direct; otherwise the
// session whose stored turn hashes are the longest prefix of the
// current history (same system) wins. Returns nil for a fresh or
// forked conversation. Caller holds s.mu.
func (s *Server) findSessionLocked(req gwRequest, hashes []string) *gwSession {
	s.loadSessionsLocked()
	sysHash := hashOf(req.System)
	matches := func(sess *gwSession) bool {
		if sess == nil || sess.SystemHash != sysHash || sess.ConvID == "" {
			return false
		}
		if len(sess.TurnHashes) == 0 || len(sess.TurnHashes) >= len(hashes) {
			return false
		}
		for i, h := range sess.TurnHashes {
			if hashes[i] != h {
				return false
			}
		}
		// Delta must carry something new for the model.
		for _, t := range req.Turns[len(sess.TurnHashes):] {
			if t.Role == "user" || t.Role == "tool" {
				return true
			}
		}
		return false
	}
	if req.SessionID != "" {
		if sess := s.sessions[sessionKey(req.SessionID)]; matches(sess) {
			return sess
		}
		return nil
	}
	var best *gwSession
	for _, sess := range s.sessions {
		if matches(sess) && (best == nil || len(sess.TurnHashes) > len(best.TurnHashes)) {
			best = sess
		}
	}
	return best
}

func sessionKey(header string) string { return "hdr:" + hashOf(header) }

// sessionStoreKey is the map key a request's session is stored under.
func sessionStoreKey(req gwRequest) string {
	if req.SessionID != "" {
		return sessionKey(req.SessionID)
	}
	// Key by system + first turn; lookup is by prefix, so forks
	// with the same opening simply replace the stored branch.
	first := ""
	if len(req.Turns) > 0 {
		first = turnHash(req.Turns[0])
	}
	return "auto:" + hashOf(req.System, first)
}

// storeSessionLocked records the conversation state after a successful
// reply, including a synthetic assistant turn so the agent's next
// history (which echoes this reply) prefix-matches. Caller holds s.mu.
func (s *Server) storeSessionLocked(req gwRequest, account, convID string, res Result, estTokens, rotations, turnsAtRotation int, retrievedIDs []string) {
	s.loadSessionsLocked()
	turns := append([]Turn{}, req.Turns...)
	turns = append(turns, Turn{Role: "assistant", Text: res.Text, Calls: res.Calls})
	key := sessionStoreKey(req)
	if len(retrievedIDs) > 32 {
		retrievedIDs = retrievedIDs[len(retrievedIDs)-32:]
	}
	convs := map[string]string{}
	if prev := s.sessions[key]; prev != nil {
		for a, c := range prev.Convs {
			convs[a] = c
		}
		if prev.Account != "" && prev.ConvID != "" {
			convs[prev.Account] = prev.ConvID
		}
	}
	convs[account] = convID
	s.sessions[key] = &gwSession{
		Key:             key,
		Account:         account,
		ConvID:          convID,
		Convs:           convs,
		SystemHash:      hashOf(req.System),
		ToolsHash:       toolsHash(req.Tools),
		TurnHashes:      turnHashes(turns),
		EstTokens:       estTokens,
		Rotations:       rotations,
		TurnsAtRotation: turnsAtRotation,
		RetrievedIDs:    retrievedIDs,
		UpdatedAt:       time.Now().Unix(),
	}
	s.saveSessionsLocked()
}

// --- auxiliary / orphan conversation reuse ---
//
// An auxiliary conversation is reused for agent side calls (title,
// summary) so they do not create a new web chat each time. An
// orphan conversation was created but its first send failed before
// any text streamed (429, auth, network); reusing it for the next
// fresh conversation on that account bounds orphan chats to one
// per account instead of one per failed attempt.

func (s *Server) auxConv(account string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadSessionsLocked()
	return s.auxConvs[account]
}

func (s *Server) orphanConv(account string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadSessionsLocked()
	return s.orphanConvs[account]
}

func (s *Server) recordOrphan(account, conv string) {
	if conv == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadSessionsLocked()
	s.orphanConvs[account] = conv
	s.saveSessionsLocked()
}

// forgetConv drops every stored reference to a conversation that
// turned out to be gone (404), so it is never reused again.
func (s *Server) forgetConv(account, conv string) {
	if conv == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadSessionsLocked()
	if s.auxConvs[account] == conv {
		delete(s.auxConvs, account)
	}
	if s.orphanConvs[account] == conv {
		delete(s.orphanConvs, account)
	}
	for _, sess := range s.sessions {
		if sess.Convs[account] == conv {
			delete(sess.Convs, account)
		}
	}
	s.saveSessionsLocked()
}

// claimOrphan atomically takes the orphan conversation so two
// parallel sessions never reuse the same web chat.
func (s *Server) claimOrphan(account string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadSessionsLocked()
	conv := s.orphanConvs[account]
	if conv != "" {
		delete(s.orphanConvs, account)
		s.saveSessionsLocked()
	}
	return conv
}
