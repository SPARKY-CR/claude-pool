package transport

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// NormalizeEmail lowercases and trims an account email. Invalid
// values return "" so callers can fall back safely.
func NormalizeEmail(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") ||
		!strings.Contains(domain, ".") || strings.ContainsAny(email, " \t\r\n;") {
		return ""
	}
	return email
}

// AccountNameForEmail derives a filesystem/config-safe account name
// from an email, e.g. alice.smith@example.com -> alice_smith_example_com.
func AccountNameForEmail(email string) string {
	email = NormalizeEmail(email)
	if email == "" {
		return ""
	}
	var b strings.Builder
	lastUnderscore := false
	for _, r := range email {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
			lastUnderscore = false
		default:
			if b.Len() > 0 && !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	name := strings.Trim(b.String(), "_-")
	if len(name) > 64 {
		sum := sha256.Sum256([]byte(email))
		name = strings.Trim(name[:55], "_-") + "_" + hex.EncodeToString(sum[:])[:8]
	}
	if name == "" || !ValidAccount(name) {
		sum := sha256.Sum256([]byte(email))
		return "account-" + hex.EncodeToString(sum[:])[:8]
	}
	return name
}

// EmailHashSuffix disambiguates a safe-name collision.
func EmailHashSuffix(email string) string {
	sum := sha256.Sum256([]byte(NormalizeEmail(email)))
	return hex.EncodeToString(sum[:])[:6]
}

// MaskEmail keeps only a hint for logs: a***@example.com.
func MaskEmail(email string) string {
	email = NormalizeEmail(email)
	if email == "" {
		return "-"
	}
	local, domain, _ := strings.Cut(email, "@")
	return string([]rune(local)[0]) + "***@" + domain
}

// MaskAccountForLog masks email-derived account identity in logs.
// Legacy names without known email stay readable.
func MaskAccountForLog(name, email string) string {
	if NormalizeEmail(email) != "" {
		return MaskEmail(email)
	}
	return name
}
