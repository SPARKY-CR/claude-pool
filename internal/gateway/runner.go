package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"claude/internal/transport"
)

// realRunner runs one request on one pooled account. With a
// ConversationID it continues that web conversation (delta sending);
// without one it creates a fresh conversation.
type realRunner struct{ proxy string }

func (rr *realRunner) client(account string) (*transport.Client, error) {
	cookie, err := transport.ResolveCookie("", account)
	if err != nil {
		return nil, err
	}
	proxy := transport.ResolveProxy(rr.proxy)
	return transport.New(cookie, proxy)
}

func (rr *realRunner) Run(ctx context.Context, account string, req CoreRequest, onText func(string)) (Result, error) {
	client, err := rr.client(account)
	if err != nil {
		return Result{}, err
	}
	org, err := client.OrgUUID(ctx)
	if err != nil {
		return Result{}, err
	}
	conv := req.ConversationID
	newConv := false
	if conv == "" {
		// Browser shape: conversation created inline in the
		// completion request, not by a separate call.
		conv = transport.UUID()
		newConv = true
	}
	assistantUUID := transport.UUID()
	parent := ""
	if !newConv {
		parent = req.ParentUUID
	}
	res := Result{ConvID: conv, ParentUUID: assistantUUID}
	err = client.Stream(ctx, org, conv, req.Prompt,
		transport.SendOptions{Model: req.Model, Effort: req.Effort, Parent: parent,
			HumanUUID: transport.UUID(), AssistantUUID: assistantUUID,
			NewConversation: newConv, ProjectUUID: req.ProjectUUID},
		func(ev transport.Event) {
			if u := ev.MessageUUID(); u != "" {
				res.ParentUUID = u
			}
			if t := ev.TextDelta(); t != "" {
				res.Text += t
				if onText != nil {
					onText(t)
				}
			}
			res.Thinking += ev.ThinkingDelta()
			if w := ev.MessageLimit(); len(w) > 0 {
				res.MessageLimit = w
			}
		})
	return res, err
}

// Usage returns the account's real quota windows from the usage endpoint.
func (rr *realRunner) Usage(ctx context.Context, account string) ([]transport.UsageWindow, error) {
	client, err := rr.client(account)
	if err != nil {
		return nil, err
	}
	org, err := client.OrgUUID(ctx)
	if err != nil {
		return nil, err
	}
	return client.Usage(ctx, org)
}

// ResetTime asks the usage endpoint when this account frees up.
func (rr *realRunner) ResetTime(ctx context.Context, account string) int64 {
	windows, err := rr.Usage(ctx, account)
	if err != nil {
		return 0
	}
	var latest int64
	for _, win := range windows {
		if win.Percent < 99 || win.ResetsAt == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, win.ResetsAt)
		if err != nil {
			t, err = time.Parse("2006-01-02T15:04:05.999999-07:00", win.ResetsAt)
			if err != nil {
				continue
			}
		}
		if t.Unix() > latest {
			latest = t.Unix()
		}
	}
	return latest
}

// Models returns Claude's live model catalog for this account,
// read from the claude.ai bootstrap payload. Read-only.
func (rr *realRunner) Models(ctx context.Context, account string) ([]transport.ModelInfo, error) {
	client, err := rr.client(account)
	if err != nil {
		return nil, err
	}
	org, err := client.OrgUUID(ctx)
	if err != nil {
		return nil, err
	}
	return client.Models(ctx, org)
}

// EnsureProject finds or creates this account's gateway project
// for this header version and seeds the header doc when its hash
// changed. Different headers get different projects
// (agent-gateway-<hash8>) so agents never overwrite each other;
// the original unsuffixed project is reused while its seeded
// hash matches. Gateway projects are capped below the free
// five-project limit: past the cap this returns an error and the
// caller falls back to the full-header prompt instead of
// evicting anything. The header doc is replaced, never appended;
// duplicate/stale header docs are pruned, and total knowledge
// size is capped so a bloated project cannot fill every chat.
func (rr *realRunner) EnsureProject(ctx context.Context, account, header, hash string) (string, bool, error) {
	client, err := rr.client(account)
	if err != nil {
		return "", false, err
	}
	org, err := client.OrgUUID(ctx)
	if err != nil {
		return "", false, err
	}
	projects, err := client.ListProjects(ctx, org)
	if err != nil {
		return "", false, err
	}
	wantName := projectNameForHash(hash)
	var proj, legacy transport.Project
	gatewayProjects := 0
	for _, p := range projects {
		if isGatewayProject(p.Name) {
			gatewayProjects++
		}
		if p.Name == wantName {
			proj = p
		}
		if p.Name == projectName {
			legacy = p
		}
	}
	// Reuse the legacy unsuffixed project only while it already
	// holds this exact header version; otherwise it belongs to
	// another header and must not be overwritten.
	if proj.UUID == "" && legacy.UUID != "" {
		if docs, derr := client.ListProjectDocs(ctx, org, legacy.UUID); derr == nil {
			mark := projectHeaderMark + hash + " -->"
			for _, d := range docs {
				if d.FileName == projectHeaderDoc && strings.Contains(d.Content, mark) {
					proj = legacy
					break
				}
			}
		}
	}
	if proj.UUID == "" {
		if gatewayProjects >= maxGatewayProjects() {
			// At the cap (frequent header changes or many
			// agents): evict the legacy/oldest gateway project
			// by replacing its header doc instead of failing
			// forever. The gateway invalidates other cached
			// headers pointing at this project when seeded, so
			// a returning header re-seeds rather than silently
			// inheriting the wrong one.
			for _, p := range projects {
				if isGatewayProject(p.Name) {
					proj = p
					break
				}
			}
			if legacy.UUID != "" {
				proj = legacy
			}
		} else {
			proj, err = client.CreateProject(ctx, org, wantName)
			if err != nil {
				return "", false, err
			}
		}
	}
	docs, err := client.ListProjectDocs(ctx, org, proj.UUID)
	if err != nil {
		return "", false, err
	}
	mark := projectHeaderMark + hash + " -->"
	var current *transport.ProjectDoc
	var stale []transport.ProjectDoc
	knowledgeChars := 0
	for i := range docs {
		d := docs[i]
		knowledgeChars += runeLen(d.Content)
		if d.FileName != projectHeaderDoc {
			continue
		}
		if strings.Contains(d.Content, mark) && current == nil {
			current = &docs[i]
		} else {
			// Duplicate, stale-version or corrupted (no mark)
			// header doc: pruned below, never accumulated.
			stale = append(stale, d)
		}
	}
	if current != nil {
		for _, d := range stale {
			_ = client.DeleteProjectDoc(ctx, org, proj.UUID, d.UUID)
		}
		return proj.UUID, false, nil
	}
	// Knowledge cap: header plus whatever else lives in the
	// project must stay well inside the context window.
	otherChars := knowledgeChars
	for _, d := range stale {
		otherChars -= runeLen(d.Content)
	}
	if otherChars+runeLen(header) > projectKnowledgeMaxChars() {
		return "", false, fmt.Errorf("project knowledge too large: %d chars over cap %d", otherChars+runeLen(header), projectKnowledgeMaxChars())
	}
	content := mark + "\n" + header
	if _, err := client.CreateProjectDoc(ctx, org, proj.UUID, projectHeaderDoc, content); err != nil {
		return "", false, err
	}
	for _, d := range stale {
		_ = client.DeleteProjectDoc(ctx, org, proj.UUID, d.UUID)
	}
	instructions := "Follow the system instructions and tool protocol in " +
		projectHeaderDoc + " exactly for every chat in this project."
	if full, err := client.GetProject(ctx, org, proj.UUID); err == nil &&
		full.PromptTemplate != instructions {
		_ = client.SetProjectInstructions(ctx, org, proj.UUID, instructions)
	}
	return proj.UUID, true, nil
}
