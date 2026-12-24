package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testKeyPEM(t *testing.T) (string, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), pub
}

func TestSignAndVerifyRoundTrip(t *testing.T) {
	keyPEM, pub := testKeyPEM(t)
	sums := []byte(strings.Repeat("b", 64) + "  install.sh\n")
	sigB64, err := signSums(keyPEM, sums)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(pub, sums, sig) {
		t.Fatal("signature does not verify")
	}
	if ed25519.Verify(pub, []byte("tampered"), sig) {
		t.Fatal("tampered sums verified")
	}
}

func TestSignRefusesBadKeysWithoutLeaking(t *testing.T) {
	for _, bad := range []string{"", "not pem", "-----BEGIN PRIVATE KEY-----\naGVsbG8=\n-----END PRIVATE KEY-----\n"} {
		_, err := signSums(bad, []byte("sums"))
		if err == nil {
			t.Errorf("bad key %q accepted", bad)
		} else if bad != "" && strings.Contains(err.Error(), "aGVsbG8") {
			t.Errorf("error leaked key material: %v", err)
		}
	}
}

func TestRunFailsClosedWithoutSecret(t *testing.T) {
	dir := t.TempDir()
	sums := filepath.Join(dir, "SHA256SUMS.txt")
	if err := os.WriteFile(sums, []byte("x  install.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{sums}, func(string) string { return "" }); err == nil {
		t.Fatal("run without RELEASE_SIGNING_KEY succeeded")
	}
	if _, err := os.Stat(sums + ".sig"); !os.IsNotExist(err) {
		t.Fatal("signature file written despite missing secret")
	}
	keyPEM, _ := testKeyPEM(t)
	if err := run([]string{sums}, func(string) string { return keyPEM }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sums + ".sig"); err != nil {
		t.Fatal("signature file missing after signed run")
	}
}
