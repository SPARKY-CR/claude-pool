package session

import (
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"claude/internal/config"
)

type Pair struct{ User, Reply string }

type Transcript struct{ Pairs []Pair }

func Path() string { return filepath.Join(config.Home(), ".claude_cli_transcript") }

func Load() *Transcript {
	t := &Transcript{}
	b, err := os.ReadFile(Path())
	if err != nil {
		return t
	}
	var entries []string
	for _, e := range strings.Split(string(b), "\x1e") {
		if e != "" {
			entries = append(entries, e)
		}
	}
	for i := 0; i < len(entries); i += 2 {
		user := entries[i]
		reply := ""
		if i+1 < len(entries) {
			reply = entries[i+1]
		}
		t.Pairs = append(t.Pairs, Pair{
			User:  strings.TrimPrefix(user, "You: "),
			Reply: strings.TrimPrefix(reply, "Claude: "),
		})
	}
	if len(t.Pairs) > 20 {
		t.Pairs = t.Pairs[len(t.Pairs)-20:]
	}
	return t
}

func (t *Transcript) Save() error {
	var sb strings.Builder
	for _, p := range t.Pairs {
		sb.WriteString("You: " + p.User + "\x1e")
		sb.WriteString("Claude: " + p.Reply + "\x1e")
	}
	return config.WritePrivate(Path(), []byte(sb.String()))
}
func (t *Transcript) Add(user, reply string) {
	t.Pairs = append(t.Pairs, Pair{user, reply})
	if len(t.Pairs) > 20 {
		t.Pairs = t.Pairs[len(t.Pairs)-20:]
	}
	t.Save()
}
func (t *Transcript) Clear() {
	t.Pairs = nil
	os.Remove(Path())
}

// Recap is the compact context carried to a different account.
func (t *Transcript) Recap() string {
	if len(t.Pairs) == 0 {
		return ""
	}
	recent := t.Pairs
	if len(recent) > 6 {
		recent = recent[len(recent)-6:]
	}
	var sb strings.Builder
	for _, p := range recent {
		sb.WriteString("You: " + p.User + "\nClaude: " + p.Reply + "\n")
	}
	text := sb.String()
	const cap = 6000
	if len(text) > cap {
		// Cut on a rune boundary: a byte cut mid-rune sent
		// invalid UTF-8 for non-ASCII (e.g. Persian) chats.
		start := len(text) - cap
		for start < len(text) && !utf8.RuneStart(text[start]) {
			start++
		}
		text = "[... earlier messages truncated ...]\n" + text[start:]
	}
	return "Context from our previous conversation (the account changed, " +
		"so this is a recap, not the original chat):\n" + text +
		"\nContinue from there. My next message follows.\n"
}
