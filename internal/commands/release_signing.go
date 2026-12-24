package commands

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"strings"
)

// releasePublicKeyB64 is the maintainer's Ed25519 release-signing
// public key (raw 32 bytes, base64). The matching private key
// lives only in the GitHub Actions secret RELEASE_SIGNING_KEY,
// added by the maintainer himself; it never appears in this repo,
// in chat, or in logs. Generate a pair with ci/gen-signing-key.sh
// and paste the printed public key here AND into install.sh
// (RELEASE_PUBKEY_B64) in the same commit.
//
// While this is empty, signing is not yet configured and updates
// fall back to checksum-only verification with a printed warning
// (transition state). Once a key is embedded, a missing,
// malformed, wrong-key or tampered signature fails closed: the
// installer is never executed.
const releasePublicKeyB64 = "NZqbKFgc48P6/C1+au/bvQbw0NY8bNuPvwKcA6qKnMk="

// verifyReleaseSignature checks the detached Ed25519 signature
// (base64, as published in SHA256SUMS.txt.sig) over the exact
// SHA256SUMS.txt bytes, against the given raw public key (base64).
func verifyReleaseSignature(sums, sigB64, pubKeyB64 string) error {
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubKeyB64))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("embedded release public key is malformed")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("release signature is missing or malformed")
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), []byte(sums), sig) {
		return fmt.Errorf("release signature does not match SHA256SUMS.txt")
	}
	return nil
}
