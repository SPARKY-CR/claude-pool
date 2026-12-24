// Package backup exports/imports accounts as one encrypted file.
// Passphrase -> PBKDF2-HMAC-SHA256 (600k iterations) -> AES-256-GCM.
// Plaintext cookies never touch disk or logs.
package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"claude/internal/config"
	"claude/internal/transport"
)

const Iterations = 600000

type Account struct {
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Session   string `json:"session"`
	Clearance string `json:"clearance,omitempty"`
}
type Payload struct {
	Version  int               `json:"version"`
	Created  string            `json:"created"`
	Accounts []Account         `json:"accounts"`
	Proxy    string            `json:"proxy,omitempty"`
	Config   map[string]string `json:"config,omitempty"`
}
type envelope struct {
	Magic      string `json:"magic"`
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"`
	Nonce      string `json:"nonce"`
	Data       string `json:"data"`
}

func pbkdf2(pass, salt []byte, iter, keyLen int) []byte {
	hLen := 32
	blocks := (keyLen + hLen - 1) / hLen
	var dk []byte
	for block := 1; block <= blocks; block++ {
		mac := hmac.New(sha256.New, pass)
		mac.Write(salt)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(block))
		mac.Write(b[:])
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			mac = hmac.New(sha256.New, pass)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func Collect() (Payload, error) {
	names := transport.ListAccounts()
	if len(names) == 0 {
		return Payload{}, errors.New("no accounts saved; run setup first")
	}
	p := Payload{Version: 1, Created: time.Now().UTC().Format(time.RFC3339), Config: map[string]string{}}
	for _, n := range names {
		b, err := os.ReadFile(transport.AccountFile(n))
		if err != nil {
			return Payload{}, err
		}
		s, c := transport.ParseCookieText(string(b))
		if s == "" {
			continue
		}
		p.Accounts = append(p.Accounts, Account{Name: n, Email: transport.NormalizeEmail(config.Get("account_email_" + n)), Session: s, Clearance: c})
	}
	if len(p.Accounts) == 0 {
		return Payload{}, errors.New("no valid accounts saved")
	}
	if b, err := os.ReadFile(config.ProxyPath()); err == nil {
		p.Proxy = strings.TrimSpace(string(b))
	}
	// Settings only; skip transient pool/limit state.
	if b, err := os.ReadFile(config.Path()); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok || k == "" {
				continue
			}
			switch k {
			case "pool", "pool_order", "pool_quiet", "autoswitch", "style", "theme",
				"think", "effort", "model", "semantic_summary",
				"rotation_threshold_tokens":
			default:
				continue
			}
			p.Config[k] = v
		}
	}
	return p, nil
}

func Encrypt(p Payload, passphrase string) ([]byte, error) {
	if len(passphrase) < 8 {
		return nil, errors.New("passphrase must be at least 8 characters")
	}
	plain, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	key := pbkdf2([]byte(passphrase), salt, Iterations, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, nonce, plain, []byte("claude-backup-v1"))
	env := envelope{"claude-backup-v1", "pbkdf2-hmac-sha256", Iterations,
		base64.StdEncoding.EncodeToString(salt),
		base64.StdEncoding.EncodeToString(nonce),
		base64.StdEncoding.EncodeToString(ct)}
	out, err := json.MarshalIndent(env, "", "  ")
	return append(out, '\n'), err
}

func Decrypt(data []byte, passphrase string) (Payload, error) {
	// Accept base64-wrapped form (stdout transfer).
	trim := strings.TrimSpace(string(data))
	if !strings.HasPrefix(trim, "{") {
		if raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(trim), "")); err == nil {
			data = raw
		}
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return Payload{}, errors.New("not a claude backup file")
	}
	if env.Magic != "claude-backup-v1" || env.KDF != "pbkdf2-hmac-sha256" {
		return Payload{}, errors.New("unsupported backup format")
	}
	if env.Iterations < 100000 || env.Iterations > 5000000 {
		return Payload{}, errors.New("unsupported backup parameters")
	}
	salt, err1 := base64.StdEncoding.DecodeString(env.Salt)
	nonce, err2 := base64.StdEncoding.DecodeString(env.Nonce)
	ct, err3 := base64.StdEncoding.DecodeString(env.Data)
	if err1 != nil || err2 != nil || err3 != nil || len(salt) < 8 || len(nonce) != 12 {
		return Payload{}, errors.New("corrupt backup file")
	}
	key := pbkdf2([]byte(passphrase), salt, env.Iterations, 32)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, ct, []byte("claude-backup-v1"))
	if err != nil {
		return Payload{}, errors.New("wrong passphrase or tampered backup")
	}
	var p Payload
	if err := json.Unmarshal(plain, &p); err != nil || p.Version != 1 || len(p.Accounts) == 0 {
		return Payload{}, errors.New("corrupt backup payload")
	}
	if len(p.Accounts) > 64 {
		return Payload{}, errors.New("too many accounts in backup")
	}
	seen := map[string]bool{}
	seenEmail := map[string]bool{}
	for i := range p.Accounts {
		a := &p.Accounts[i]
		a.Email = transport.NormalizeEmail(a.Email)
		if a.Email != "" && seenEmail[a.Email] {
			return Payload{}, errors.New("corrupt backup account entry")
		}
		seenEmail[a.Email] = true
		if !transport.ValidAccount(a.Name) || a.Session == "" || seen[a.Name] ||
			len(a.Session) > 4096 || len(a.Clearance) > 4096 ||
			strings.ContainsAny(a.Session+a.Clearance, " \t\r\n;") {
			return Payload{}, errors.New("corrupt backup account entry")
		}
		seen[a.Name] = true
	}
	if p.Proxy != "" && p.Proxy != "off" && !transport.ValidProxy(p.Proxy) {
		return Payload{}, errors.New("corrupt backup proxy")
	}
	// Allowlist: only harmless settings may be restored. Paths,
	// URLs, fallback and logging switches are never imported.
	// project_mode is deliberately absent: Claude Projects mode
	// defaults off and must be enabled explicitly on each device,
	// never silently turned on by restoring a backup.
	allowed := map[string]bool{
		"pool": true, "pool_order": true, "pool_quiet": true, "autoswitch": true,
		"style": true, "theme": true, "think": true, "effort": true, "model": true,
		"semantic_summary": true, "rotation_threshold_tokens": true,
	}
	for k, v := range p.Config {
		if !allowed[k] || strings.ContainsAny(v, "\r\n") || len(v) > 512 {
			delete(p.Config, k)
		}
	}
	return p, nil
}

// Apply writes accounts. mode: "merge" keep existing not in backup,
// "replace" delete existing accounts not in backup — but only
// after every restored account is written, so a failed write
// never leaves local accounts deleted with nothing in their
// place (C-14). Accounts in the backup that fail validation (or
// that the user cancelled, passed via ApplyKeeping's keepNames)
// keep their same-name local account: "cancel, save nothing for
// these accounts" must not delete the local one.
// validate, if non-nil, is called per account before writing it;
// accounts failing validation are skipped and reported.
func Apply(p Payload, mode string, validate func(Account) error) (saved, skipped []string, err error) {
	return ApplyKeeping(p, mode, validate, nil)
}

// ApplyKeeping is Apply plus extra local account names that
// replace mode must not delete (e.g. backup accounts the user
// cancelled during the restore check, which are no longer in p).
func ApplyKeeping(p Payload, mode string, validate func(Account) error, keepNames []string) (saved, skipped []string, err error) {
	if mode != "merge" && mode != "replace" {
		return nil, nil, fmt.Errorf("mode must be merge or replace")
	}
	var valid []Account
	for _, a := range p.Accounts {
		if validate != nil {
			if err := validate(a); err != nil {
				skipped = append(skipped, a.Name)
				continue
			}
		}
		valid = append(valid, a)
	}
	if len(valid) == 0 {
		return saved, skipped, errors.New("no account passed validation; nothing restored")
	}
	for _, a := range valid {
		a.Name = restoreName(a, mode, saved)
		content := a.Session
		if a.Clearance != "" {
			content = "sessionKey=" + a.Session + "\ncf_clearance=" + a.Clearance + "\n"
		}
		// Cookies are stored plaintext in a 0600 file (see the
		// warning shown by setup/restore): WritePrivate keeps the
		// mode private, but anyone with access to this user
		// account or an unencrypted disk image can read them.
		if err := config.WritePrivate(transport.AccountFile(a.Name), []byte(content)); err != nil {
			return saved, skipped, err
		}
		if a.Email != "" {
			if err := config.Set("account_email_"+a.Name, a.Email); err != nil {
				return saved, skipped, err
			}
		}
		saved = append(saved, a.Name)
	}
	if mode == "replace" {
		// Delete only now that every restored account is on
		// disk. Keep: everything just saved, every account
		// named in the backup (including validation-skipped
		// ones), and caller-kept names (user-cancelled).
		keep := map[string]bool{}
		for _, n := range saved {
			keep[n] = true
		}
		for _, a := range p.Accounts {
			keep[a.Name] = true
		}
		for _, n := range keepNames {
			keep[n] = true
		}
		var removed []string
		for _, n := range transport.ListAccounts() {
			if keep[n] {
				continue
			}
			if err := os.Remove(transport.AccountFile(n)); err != nil {
				return saved, skipped, fmt.Errorf("removing replaced account %s: %w", n, err)
			}
			removed = append(removed, n)
		}
		if len(removed) > 0 {
			// Drop the removed accounts' config state too,
			// so a later account reusing the name does not
			// inherit a stale email/health/limit mark.
			changes := map[string]string{}
			for _, n := range removed {
				for _, prefix := range []string{
					"account_email_", "pool_seq_", "last_",
					"limited_until_", "limited_source_", "limited_marked_at_",
					"health_status_", "health_reason_", "health_default_model_",
					"health_checked_at_", "health_last_success_", "health_last_failure_",
				} {
					changes[prefix+n] = ""
				}
			}
			if err := config.SetMany(changes); err != nil {
				return saved, skipped, err
			}
		}
	}
	if p.Proxy != "" {
		if err := transport.SaveProxy(p.Proxy); err != nil {
			return saved, skipped, err
		}
	}
	if len(p.Config) > 0 {
		keys := make([]string, 0, len(p.Config))
		for k := range p.Config {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		changes := map[string]string{}
		for _, k := range keys {
			if k == "project_mode" {
				continue // defaults off; explicit opt-in only
			}
			changes[k] = p.Config[k]
		}
		if err := config.SetMany(changes); err != nil {
			return saved, skipped, err
		}
	}
	return saved, skipped, nil
}

// restoreName picks the local name for a restored account. An
// existing account with the same email is updated in place. In
// merge mode a name that already belongs to a different (or
// unknown) account is never overwritten: the restored account is
// saved under its email-derived name, with a hash suffix or counter
// if that is taken too. Replace mode keeps the backup name, as the
// user explicitly chose to replace local accounts.
func restoreName(a Account, mode string, alreadySaved []string) string {
	existing := transport.ListAccounts()
	if a.Email != "" {
		for _, name := range existing {
			if transport.NormalizeEmail(config.Get("account_email_"+name)) == a.Email {
				return name
			}
		}
	}
	if mode != "merge" {
		return a.Name
	}
	taken := map[string]bool{}
	for _, name := range existing {
		taken[name] = true
	}
	for _, name := range alreadySaved {
		taken[name] = true
	}
	if !taken[a.Name] {
		return a.Name
	}
	candidate := transport.AccountNameForEmail(a.Email)
	if candidate == "" {
		candidate = a.Name + "_restored"
	}
	if !taken[candidate] {
		return candidate
	}
	if a.Email != "" {
		if c := candidate + "_" + transport.EmailHashSuffix(a.Email); !taken[c] {
			return c
		}
	}
	for i := 2; ; i++ {
		c := candidate + "_" + strconv.Itoa(i)
		if !taken[c] {
			return c
		}
	}
}
