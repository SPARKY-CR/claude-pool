package accounts

import (
	"claude/internal/config"
	"claude/internal/transport"
)

// EmailOf returns the saved email for an account name, if known.
// Stored in the private config file (chmod 600), never in logs.
func EmailOf(name string) string {
	return transport.NormalizeEmail(config.Get("account_email_" + name))
}

// SetEmail records an account email learned from Claude bootstrap.
func SetEmail(name, email string) {
	email = transport.NormalizeEmail(email)
	if name == "" || email == "" {
		return
	}
	config.LogSaveError("account email for "+name, config.Set("account_email_"+name, email))
}

// NameForEmail finds an existing saved account with this email.
func NameForEmail(email string) string {
	email = transport.NormalizeEmail(email)
	if email == "" {
		return ""
	}
	for _, name := range transport.ListAccounts() {
		if EmailOf(name) == email {
			return name
		}
	}
	return ""
}
