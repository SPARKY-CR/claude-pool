package commands

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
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
