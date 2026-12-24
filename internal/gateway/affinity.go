package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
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
	Convs map[string]string `json:"convs,omitempty"`
	// Parents remembers the last assistant message uuid per
	// account conversation, sent as parent_message_uuid on
	// follow-ups exactly like the browser does. Missing it
	// made every delta a parentless branch off the root.
	Parents    map[string]string `json:"parents,omitempty"`
	ParentUUID string            `json:"parent_uuid,omitempty"`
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

var (
	reminderRe  = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	timestampRe = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ][0-9:]{5,8}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b|\b\d{4}-\d{2}-\d{2}\b|\b\d{2}:\d{2}(?::\d{2})?\b`)
	uuidRe      = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
)

// canonicalText strips volatile agent injections (system reminders,
// timestamps, session uuids) and whitespace differences so the same
// history hashes the same across tool rounds.
func canonicalText(text string) string {
	text = reminderRe.ReplaceAllString(text, " ")
	text = timestampRe.ReplaceAllString(text, " <time> ")
	text = uuidRe.ReplaceAllString(text, " <id> ")
	return strings.Join(strings.Fields(text), " ")
}

func canonicalJSON(raw string) string {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return strings.Join(strings.Fields(raw), " ")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return string(bytes.TrimSpace(b))
}

// turnHash is canonical: tool call ids (gateway-generated, agent may
// reassign) and argument formatting do not affect it.
func turnHash(t Turn) string {
	var calls strings.Builder
	for _, c := range t.Calls {
		calls.WriteString(c.Name + "|" + canonicalJSON(c.Arguments) + ";")
	}
	errFlag := ""
	if t.CallErr {
		errFlag = "err"
	}
	return hashOf(t.Role, canonicalText(t.Text), calls.String(), errFlag)
}

// legacyTurnHash is the pre-canonical hash, matched so sessions
// stored by older binaries still delta instead of forking once.
func legacyTurnHash(t Turn) string {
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

func systemHash(system string) string { return hashOf(canonicalText(system)) }

func turnHashes(turns []Turn) []string {
	out := make([]string, len(turns))
	for i, t := range turns {
		out[i] = turnHash(t)
	}
	return out
}

// toolsHash hashes the slimmed, name-sorted tool list the
// model actually sees, so an agent reordering tools or
// tweaking a long description does not trigger a full
// tool-list resend in the next delta.
func toolsHash(tools []Tool) string {
	var b strings.Builder
	for _, t := range slimTools(tools) {
		b.WriteString(t.Name + "|" + t.Description + "|" + string(t.Schema) + ";")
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
	// Tombstones for deleted aux/orphan convs (account -> conv
	// ids), so merging another process's state does not
	// resurrect a claimed/forgotten conversation. Older
	// binaries ignore these fields.
	DeletedAux     map[string][]string `json:"deleted_aux,omitempty"`
	DeletedOrphans map[string][]string `json:"deleted_orphans,omitempty"`
}

// markDirtyLocked records a key/account this process changed, so
// the save-time merge keeps this process's version. Caller holds s.mu.
func (s *Server) markDirtyLocked(set *map[string]bool, key string) {
	if *set == nil {
		*set = map[string]bool{}
	}
	(*set)[key] = true
}

func (s *Server) addTombstoneLocked(set *map[string]map[string]bool, account, conv string) {
	if *set == nil {
		*set = map[string]map[string]bool{}
	}
	if (*set)[account] == nil {
		(*set)[account] = map[string]bool{}
	}
	(*set)[account][conv] = true
}

func (s *Server) clearTombstoneLocked(set map[string]map[string]bool, account, conv string) {
	if set[account] != nil {
		delete(set[account], conv)
	}
}

func tombstoneList(set map[string]map[string]bool) map[string][]string {
	if len(set) == 0 {
		return nil
	}
	out := map[string][]string{}
	for account, convs := range set {
		for conv := range convs {
			out[account] = append(out[account], conv)
		}
		if len(out[account]) == 0 {
			delete(out, account)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func readStoredState() storedState {
	var stored storedState
	b, err := os.ReadFile(sessionsPath())
	if err != nil {
		return stored
	}
	json.Unmarshal(b, &stored)
	return stored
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
	s.deletedAux = map[string]map[string]bool{}
	s.deletedOrphans = map[string]map[string]bool{}
	stored := readStoredState()
	cutoff := time.Now().Add(-sessionTTL).Unix()
	for _, sess := range stored.Sessions {
		if sess != nil && sess.Key != "" && sess.UpdatedAt >= cutoff {
			s.sessions[sess.Key] = sess
		}
	}
	for account, convs := range stored.DeletedAux {
		for _, conv := range convs {
			s.addTombstoneLocked(&s.deletedAux, account, conv)
		}
	}
	for account, convs := range stored.DeletedOrphans {
		for _, conv := range convs {
			s.addTombstoneLocked(&s.deletedOrphans, account, conv)
		}
	}
	for account, conv := range stored.Aux {
		if conv != "" && !s.deletedAux[account][conv] {
			s.auxConvs[account] = conv
		}
	}
	// Legacy orphan ids are deliberately dropped: an inline-created
	// conversation whose first send failed may not exist server-side.
}

// mergeDiskStateLocked folds the on-disk state (possibly written
// by a second gateway process since this process loaded) into
// memory before saving, so saving does not silently overwrite
// the other process's sessions/aux/orphans with this process's
// stale copies. Entries this process changed since load/last
// save (dirty) win; tombstoned aux/orphan convs stay deleted.
// Caller holds s.mu and the file lock.
func (s *Server) mergeDiskStateLocked(disk storedState) {
	cutoff := time.Now().Add(-sessionTTL).Unix()
	for _, sess := range disk.Sessions {
		if sess == nil || sess.Key == "" || sess.UpdatedAt < cutoff {
			continue
		}
		if s.dirtySessions[sess.Key] {
			continue
		}
		if cur := s.sessions[sess.Key]; cur == nil || sess.UpdatedAt >= cur.UpdatedAt {
			s.sessions[sess.Key] = sess
		}
	}
	for account, convs := range disk.DeletedAux {
		for _, conv := range convs {
			s.addTombstoneLocked(&s.deletedAux, account, conv)
		}
	}
	for account, convs := range disk.DeletedOrphans {
		for _, conv := range convs {
			s.addTombstoneLocked(&s.deletedOrphans, account, conv)
		}
	}
	s.auxConvs = mergeConvMap(disk.Aux, s.auxConvs, s.dirtyAux, s.deletedAux)
	s.orphanConvs = mergeConvMap(disk.Orphans, s.orphanConvs, s.dirtyOrphans, s.deletedOrphans)
}

// mergeConvMap: disk is the base (another process's newer state),
// this process's dirty accounts overlay it, tombstones delete.
func mergeConvMap(disk, mem map[string]string, dirty map[string]bool, deleted map[string]map[string]bool) map[string]string {
	out := map[string]string{}
	for account, conv := range disk {
		if conv != "" && !deleted[account][conv] {
			out[account] = conv
		}
	}
	for account := range dirty {
		if conv, ok := mem[account]; ok && conv != "" && !deleted[account][conv] {
			out[account] = conv
		} else {
			delete(out, account)
		}
	}
	return out
}

// saveSessionsLocked persists the map chmod 600 with TTL/cap
// pruning. Under the file lock it first merges the current
// on-disk state (see mergeDiskStateLocked), so two gateway
// processes sharing the state file do not lose each other's
// updates; the lock alone only prevented torn files.
// Caller holds s.mu.
func (s *Server) saveSessionsLocked() {
	s.loadSessionsLocked()
	err := config.WithFileLock(sessionsPath(), func() error {
		s.mergeDiskStateLocked(readStoredState())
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
			Sessions:       list,
			Aux:            s.auxConvs,
			Orphans:        s.orphanConvs,
			DeletedAux:     tombstoneList(s.deletedAux),
			DeletedOrphans: tombstoneList(s.deletedOrphans),
		})
		if err != nil {
			return err
		}
		return config.WritePrivate(sessionsPath(), b)
	})
	if err == nil {
		s.dirtySessions = nil
		s.dirtyAux = nil
		s.dirtyOrphans = nil
	}
}

// sessionMatch is a tolerant continuation match.
type sessionMatch struct {
	sess       *gwSession
	key        string // stored session's key (also set for delta_empty, for locking)
	deltaStart int    // index into req.Turns where new turns begin
	matched    int    // stored turns matched
	reason     string // exact|tolerant|system_changed|history_rewritten|no_stored|delta_empty
}

// cloneSession deep-copies a stored session so a completion can
// read it outside s.mu while other requests store/forget theirs.
// Stored sessions are never mutated in place (forgetConv replaces
// them copy-on-write); the clone is the second half of that rule.
func cloneSession(sess *gwSession) *gwSession {
	if sess == nil {
		return nil
	}
	cp := *sess
	if sess.Convs != nil {
		cp.Convs = make(map[string]string, len(sess.Convs))
		for a, c := range sess.Convs {
			cp.Convs[a] = c
		}
	}
	if sess.Parents != nil {
		cp.Parents = make(map[string]string, len(sess.Parents))
		for a, p := range sess.Parents {
			cp.Parents[a] = p
		}
	}
	cp.TurnHashes = append([]string(nil), sess.TurnHashes...)
	cp.RetrievedIDs = append([]string(nil), sess.RetrievedIDs...)
	return &cp
}

// matchSessionLocked locates the stored session this request
// continues. Matching is tolerant to agent history rewrites across
// tool rounds: inserted reminder turns, volatile system text
// (timestamps/session ids), reassigned tool call ids, and a
// minority of rewritten stored turns still delta-reuse the web
// conversation instead of forking to a full new chat. Caller
// holds s.mu.
func (s *Server) matchSessionLocked(req gwRequest) sessionMatch {
	s.loadSessionsLocked()
	type cand struct {
		sess *gwSession
	}
	var candidates []*gwSession
	if req.SessionID != "" {
		if sess := s.sessions[sessionKey(req.SessionID)]; sess != nil {
			candidates = append(candidates, sess)
		}
	} else {
		for _, sess := range s.sessions {
			candidates = append(candidates, sess)
		}
	}
	if len(candidates) == 0 {
		return sessionMatch{reason: "no_stored"}
	}
	// Canonical + legacy hashes per current turn; empty canonical
	// turns (pure reminders) are skipped for matching. An empty
	// tool result is NOT skipped: it is real new content (a
	// command with no output), and dropping it made the delta
	// look empty and forked a fresh chat with the full history.
	type ht struct{ canon, legacy string }
	var cur []ht
	var curIdx []int
	for i, t := range req.Turns {
		if canonicalText(t.Text) == "" && len(t.Calls) == 0 &&
			t.Role != "tool" && t.CallID == "" {
			continue
		}
		cur = append(cur, ht{turnHash(t), legacyTurnHash(t)})
		curIdx = append(curIdx, i)
	}
	// N10: hash->positions index so alignment is near-linear.
	posByHash := map[string][]int{}
	for j, h := range cur {
		posByHash[h.canon] = append(posByHash[h.canon], j)
		if h.legacy != h.canon {
			posByHash[h.legacy] = append(posByHash[h.legacy], j)
		}
	}
	best := sessionMatch{reason: "history_rewritten"}
	for _, sess := range candidates {
		if sess == nil || sess.ConvID == "" || len(sess.TurnHashes) == 0 {
			continue
		}
		// Greedy subsequence alignment of stored hashes in current.
		matched, lastPos := 0, -1
		pos := 0
		tailMatched := false
		for hi, sh := range sess.TurnHashes {
			found := -1
			for _, j := range posByHash[sh] {
				if j >= pos {
					found = j
					break
				}
			}
			if found >= 0 {
				matched++
				lastPos = found
				pos = found + 1
				if hi == len(sess.TurnHashes)-1 {
					tailMatched = true
				}
			}
		}
		if matched == 0 {
			continue
		}
		// Require most of the stored history to survive; a
		// genuinely different conversation must fork.
		if matched*5 < len(sess.TurnHashes)*4 {
			continue
		}
		// N3: an undone/edited tail must fork, not append the
		// edited turn onto the retracted branch.
		if !tailMatched {
			continue
		}
		deltaStart := len(req.Turns)
		if lastPos+1 < len(curIdx) {
			deltaStart = curIdx[lastPos+1]
		}
		// Delta must carry something new for the model. Any new
		// tool turn counts, even with empty output; a user turn
		// needs non-reminder text.
		hasNew := false
		for _, t := range req.Turns[deltaStart:] {
			if t.Role == "tool" || t.CallID != "" ||
				(t.Role == "user" && canonicalText(t.Text) != "") {
				hasNew = true
			}
		}
		if !hasNew {
			if best.sess == nil {
				best = sessionMatch{sess: sess, key: sess.Key, deltaStart: deltaStart, matched: matched, reason: "delta_empty"}
			}
			continue
		}
		reason := "tolerant"
		if matched == len(sess.TurnHashes) && lastPos == matched-1 {
			reason = "exact"
		}
		if sess.SystemHash != systemHash(req.System) && sess.SystemHash != hashOf(req.System) {
			reason = "system_changed"
		}
		m := sessionMatch{sess: sess, key: sess.Key, deltaStart: deltaStart, matched: matched, reason: reason}
		if best.sess == nil || best.reason == "delta_empty" || m.matched > best.matched {
			best = m
		}
	}
	if best.reason == "delta_empty" {
		// Nothing new: treat as fork/new so caller does not
		// send an empty delta, but keep the reason (and the
		// matched key, so the caller still serializes on the
		// same session) for logs/locking.
		return sessionMatch{key: best.key, matched: best.matched, reason: "delta_empty"}
	}
	return best
}

func sessionKey(header string) string { return "hdr:" + hashOf(header) }

// sessionStoreKey is the map key a request's session is stored
// under, and the per-session lock key. The system text is hashed
// canonically (timestamps/session ids stripped, exactly like
// matching): hashing the raw text gave every volatile system
// prompt a new lock key, so concurrent requests of one
// conversation ran unserialized into the same web chat.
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
	return "auto:" + hashOf(canonicalText(req.System), first)
}

// storeSessionLocked records the conversation state after a successful
// reply, including a synthetic assistant turn so the agent's next
// history (which echoes this reply) prefix-matches. Caller holds s.mu.
//
// preserveKey, when set, is the matched session's existing key:
// the session stays under it instead of migrating to this
// request's store key (which differs after a system-text change
// or when only some requests carry X-Session-Id). Migrating left
// duplicate sessions for one conversation and split the lock.
// rotated reports a successful rotation send: every other
// account's pre-rotation chat is dropped, so a later switch
// opens a fresh chat instead of appending a recap into the old,
// large one the rotation existed to shed.
func (s *Server) storeSessionLocked(req gwRequest, account, convID string, res Result, estTokens, rotations, turnsAtRotation int, retrievedIDs []string, preserveKey string, rotated bool) {
	s.loadSessionsLocked()
	turns := append([]Turn{}, req.Turns...)
	turns = append(turns, Turn{Role: "assistant", Text: res.Text, Calls: res.Calls})
	key := sessionStoreKey(req)
	if preserveKey != "" {
		key = preserveKey
	}
	if len(retrievedIDs) > 32 {
		retrievedIDs = retrievedIDs[len(retrievedIDs)-32:]
	}
	convs := map[string]string{}
	parents := map[string]string{}
	if prev := s.sessions[key]; prev != nil && !rotated && preserveKey != "" {
		for a, c := range prev.Convs {
			convs[a] = c
		}
		for a, p := range prev.Parents {
			parents[a] = p
		}
		if prev.Account != "" && prev.ConvID != "" {
			convs[prev.Account] = prev.ConvID
			if prev.ParentUUID != "" && parents[prev.Account] == "" {
				parents[prev.Account] = prev.ParentUUID
			}
		}
	}
	if preserveKey == "" {
		// Fork/new branch under a reused key: drop the old
		// branch's rotation memory so it is never retrieved
		// into this conversation (N8).
		if _, ok := s.memory[hashOf(key)]; ok {
			delete(s.memory, hashOf(key))
			s.markDirtyLocked(&s.dirtyMemory, hashOf(key))
			s.saveMemoryLocked()
		}
	}
	convs[account] = convID
	if res.ParentUUID != "" {
		parents[account] = res.ParentUUID
	}
	s.markDirtyLocked(&s.dirtySessions, key)
	s.sessions[key] = &gwSession{
		Key:             key,
		Account:         account,
		ConvID:          convID,
		Convs:           convs,
		Parents:         parents,
		ParentUUID:      res.ParentUUID,
		SystemHash:      systemHash(req.System),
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
	s.markDirtyLocked(&s.dirtyOrphans, account)
	s.clearTombstoneLocked(s.deletedOrphans, account, conv)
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
		s.markDirtyLocked(&s.dirtyAux, account)
		s.addTombstoneLocked(&s.deletedAux, account, conv)
	}
	if s.orphanConvs[account] == conv {
		delete(s.orphanConvs, account)
		s.markDirtyLocked(&s.dirtyOrphans, account)
		s.addTombstoneLocked(&s.deletedOrphans, account, conv)
	}
	for key, sess := range s.sessions {
		knownConv := sess.Convs[account] == conv
		currentConv := sess.Account == account && sess.ConvID == conv
		if knownConv || currentConv {
			// Copy-on-write: a completion may hold a snapshot
			// of this session and read it outside s.mu, so the
			// stored object is replaced, never mutated.
			cp := cloneSession(sess)
			if knownConv {
				delete(cp.Convs, account)
				delete(cp.Parents, account)
			}
			if currentConv {
				cp.ParentUUID = ""
				cp.ConvID = ""
				cp.Account = ""
			}
			s.sessions[key] = cp
			s.markDirtyLocked(&s.dirtySessions, key)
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
		s.markDirtyLocked(&s.dirtyOrphans, account)
		s.addTombstoneLocked(&s.deletedOrphans, account, conv)
		s.saveSessionsLocked()
	}
	return conv
}
