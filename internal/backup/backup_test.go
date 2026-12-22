package backup

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"claude/internal/transport"
)

func sample() Payload {
	return Payload{Version: 1, Accounts: []Account{
		{Name: "main", Session: "fake-session-aaa", Clearance: "fake-cf"},
		{Name: "second", Session: "fake-session-bbb"},
	}, Proxy: "socks5h://127.0.0.1:1080", Config: map[string]string{"pool": "on"}}
}

func TestRoundtripNoPlaintext(t *testing.T) {
	data, err := Encrypt(sample(), "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "fake-session") || strings.Contains(string(data), "fake-cf") {
		t.Fatal("plaintext cookie in backup")
	}
	p, err := Decrypt(data, "correct horse battery")
	if err != nil || len(p.Accounts) != 2 || p.Accounts[0].Clearance != "fake-cf" {
		t.Fatalf("roundtrip: %+v %v", p, err)
	}
	// base64-wrapped form (stdout transfer)
	wrapped := base64.StdEncoding.EncodeToString(data)
	if _, err := Decrypt([]byte(wrapped), "correct horse battery"); err != nil {
		t.Fatal("base64 form:", err)
	}
}

func TestWrongPassphraseAndTamper(t *testing.T) {
	data, _ := Encrypt(sample(), "correct horse battery")
	if _, err := Decrypt(data, "wrong passphrase"); err == nil {
		t.Fatal("wrong passphrase accepted")
	}
	tampered := strings.Replace(string(data), "a", "b", 1)
	if _, err := Decrypt([]byte(tampered), "correct horse battery"); err == nil {
		// first 'a' may be in a label; tamper ciphertext instead
		i := strings.Index(string(data), `"data"`)
		b := []byte(string(data))
		b[i+20] ^= 1
		if _, err := Decrypt(b, "correct horse battery"); err == nil {
			t.Fatal("tampered backup accepted")
		}
	}
	if _, err := Encrypt(sample(), "short"); err == nil {
		t.Fatal("short passphrase accepted")
	}
	if _, err := Decrypt([]byte("not a backup"), "whatever-pass"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestApplyMergeReplacePermissions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.WriteFile(filepath.Join(home, ".claude_session_key_old"), []byte("fake-old"), 0o600)
	saved, skipped, err := Apply(sample(), "merge", nil)
	if err != nil || len(saved) != 2 || len(skipped) != 0 {
		t.Fatalf("merge: %v %v %v", saved, skipped, err)
	}
	if len(transport.ListAccounts()) != 3 {
		t.Fatal("merge dropped existing:", transport.ListAccounts())
	}
	fi, _ := os.Stat(transport.AccountFile("main"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatal("perms:", fi.Mode())
	}
	// replace drops old
	if _, _, err := Apply(sample(), "replace", nil); err != nil {
		t.Fatal(err)
	}
	if len(transport.ListAccounts()) != 2 {
		t.Fatal("replace kept old:", transport.ListAccounts())
	}
	// validation skip
	_, skipped, err = Apply(sample(), "merge", func(a Account) error {
		if a.Name == "second" {
			return os.ErrInvalid
		}
		return nil
	})
	if err != nil || len(skipped) != 1 {
		t.Fatalf("validate skip: %v %v", skipped, err)
	}
	if _, _, err := Apply(sample(), "bogus", nil); err == nil {
		t.Fatal("bogus mode accepted")
	}
}

func TestCollectSkipsTransientConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	os.WriteFile(filepath.Join(home, ".claude_session_key_main"), []byte("fake-session-aaa"), 0o600)
	os.WriteFile(filepath.Join(home, ".claude_cli.conf"), []byte("pool=on\nlimited_until_main=999\npool_seq_main=3\n"), 0o600)
	p, err := Collect()
	if err != nil || len(p.Accounts) != 1 {
		t.Fatalf("collect: %+v %v", p, err)
	}
	if p.Config["pool"] != "on" || p.Config["limited_until_main"] != "" || p.Config["pool_seq_main"] != "" {
		t.Fatal("config filter:", p.Config)
	}
}
