// Package redact masks credential-shaped values in text that is
// about to be stored (gateway memory), logged, or sent to the
// model (command output). It is deliberately shape-based: ordinary
// identifiers, git SHAs, UUIDs, file paths and model ids pass
// through unchanged, while assignments and known token formats are
// replaced with [redacted]. Defence in depth, not a guarantee: a
// secret with no recognisable shape can still slip through, which
// is why sensitive files are refused before they are read at all.
package redact

import (
	"regexp"
	"strings"
)

const Marker = "[redacted]"

var (
	// PEM private-key blocks, whole block.
	pemRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`)
	// key = value / key: value for credential-ish keys, quoted or not.
	assignRe = regexp.MustCompile(`(?i)\b([A-Za-z0-9_-]*?(?:sessionkey(?:lc)?|cf_clearance|cookie|set-cookie|api[_-]?key|apikey|access[_-]?token|refresh[_-]?token|id[_-]?token|auth[_-]?token|token|secret|client[_-]?secret|password|passwd|pwd|private[_-]?key|secret[_-]?key|access[_-]?key|[_-](?:token|secret|password|passwd|key)|authorization|x-api-key))\b(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s;,]+)`)
	// Authorization: Bearer/Basic <value> and bare Bearer <value>.
	bearerRe = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	// URL userinfo: scheme://user:pass@host
	urlUserinfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)
	// Known token shapes.
	tokenRes = []*regexp.Regexp{
		regexp.MustCompile(`\bsk-(?:ant-)?[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`\bsk-local-[A-Fa-f0-9]{16,}`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`),
		regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{20,}`),
		regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{16,}`),
		// JWT: three base64url segments, header starts eyJ.
		regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`),
	}
	// Cookie-style name=value for the cookies this tool handles,
	// even inside a longer Cookie header value.
	cookieRe = regexp.MustCompile(`(?i)\b(sessionKeyLC|sessionKey|cf_clearance|__cf_bm|_cfuvid)=([^\s;,]+)`)
)

// Text returns s with credential-shaped values replaced by Marker.
// The key name is kept (api_key=[redacted]) so the surrounding
// sentence/command stays understandable.
func Text(s string) string {
	if s == "" {
		return s
	}
	s = pemRe.ReplaceAllString(s, Marker)
	s = urlUserinfoRe.ReplaceAllString(s, "${1}"+Marker+"@")
	s = bearerRe.ReplaceAllString(s, "${1} "+Marker)
	s = cookieRe.ReplaceAllString(s, "${1}="+Marker)
	s = assignRe.ReplaceAllString(s, "${1}${2}"+Marker)
	for _, re := range tokenRes {
		s = re.ReplaceAllString(s, Marker)
	}
	return s
}

// LooksSecret reports whether s carries a credential-shaped value
// or names a credential plainly. Used to drop whole lines/anchors
// where redaction alone is not enough.
func LooksSecret(s string) bool {
	if Text(s) != s {
		return true
	}
	lower := strings.ToLower(s)
	for _, m := range []string{
		"sessionkey", "session_key", "cf_clearance", "api_key",
		"apikey", "password", "passwd", "client_secret",
		"private key", "authorization:", "set-cookie",
	} {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}
