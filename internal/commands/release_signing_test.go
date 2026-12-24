package commands

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Release signing: good signature passes; tampered sums, wrong
// key, missing/malformed signature and malformed embedded key all
// fail closed.
func TestVerifyReleaseSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sums := strings.Repeat("a", 64) + "  install.sh\n"
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(sums)))
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	if err := verifyReleaseSignature(sums, sig, pubB64); err != nil {
		t.Fatalf("good signature refused: %v", err)
	}
	// Trailing newline in the published .sig file is fine.
	if err := verifyReleaseSignature(sums, sig+"\n", pubB64); err != nil {
		t.Fatalf("signature with newline refused: %v", err)
	}
	wrongKeySig := base64.StdEncoding.EncodeToString(ed25519.Sign(otherPriv, []byte(sums)))
	for name, tc := range map[string][3]string{
		"tampered sums":    {sums + "x", sig, pubB64},
		"wrong key sig":    {sums, wrongKeySig, pubB64},
		"other pubkey":     {sums, sig, base64.StdEncoding.EncodeToString(otherPub)},
		"missing sig":      {sums, "", pubB64},
		"malformed sig":    {sums, "!!!not-base64!!!", pubB64},
		"short sig":        {sums, base64.StdEncoding.EncodeToString([]byte("short")), pubB64},
		"empty pubkey":     {sums, sig, ""},
		"malformed pubkey": {sums, sig, "%%%"},
		"short pubkey":     {sums, sig, base64.StdEncoding.EncodeToString([]byte("tiny"))},
	} {
		if err := verifyReleaseSignature(tc[0], tc[1], tc[2]); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// The embedded key must be a real 32-byte Ed25519 public key and
// must match install.sh exactly, so installer and updater can
// never verify against different keys.
func TestEmbeddedReleasePublicKeyMatchesInstaller(t *testing.T) {
	pub, err := base64.StdEncoding.DecodeString(releasePublicKeyB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("embedded release public key malformed: %v", err)
	}
	installer, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^RELEASE_PUBKEY_B64="([^"]*)"`).FindSubmatch(installer)
	if m == nil {
		t.Fatal("RELEASE_PUBKEY_B64 not found in install.sh")
	}
	if string(m[1]) != releasePublicKeyB64 {
		t.Fatal("install.sh public key differs from embedded key")
	}
}
