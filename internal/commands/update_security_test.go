package commands

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// M1: updater checksum verification fails closed.
func TestVerifyChecksumAsset(t *testing.T) {
	data := []byte("#!/bin/sh\necho hi\n")
	sum := sha256.Sum256(data)
	good := hex.EncodeToString(sum[:]) + "  install.sh\n" +
		strings.Repeat("0", 64) + "  other.tar.gz\n"
	if err := verifyChecksumAsset(data, good, "install.sh"); err != nil {
		t.Fatalf("good checksum refused: %v", err)
	}
	for name, sums := range map[string]string{
		"missing":   strings.Repeat("0", 64) + "  other.tar.gz\n",
		"mismatch":  strings.Repeat("0", 64) + "  install.sh\n",
		"duplicate": good + hex.EncodeToString(sum[:]) + "  install.sh\n",
		"malformed": "not-a-hash  install.sh\n",
		"empty":     "",
	} {
		if err := verifyChecksumAsset(data, sums, "install.sh"); err == nil {
			t.Errorf("%s checksum accepted", name)
		}
	}
	if err := verifyChecksumAsset([]byte("tampered"), good, "install.sh"); err == nil {
		t.Error("tampered installer accepted")
	}
}

func TestValidReleaseTagAndRedirects(t *testing.T) {
	for _, ok := range []string{"v1.2.3", "v0.10.20", "v1.2.3-rc.1"} {
		if !validReleaseTag(ok) {
			t.Errorf("tag %q refused", ok)
		}
	}
	for _, bad := range []string{"", "main", "v1.2", "../v1.2.3", "v1.2.3/x", "v1.2.3?x=1"} {
		if validReleaseTag(bad) {
			t.Errorf("tag %q allowed", bad)
		}
	}
	for _, ok := range []string{
		"https://github.com/SPARKY-CR/claude-pool/releases/download/v1.2.3/install.sh",
		"https://release-assets.githubusercontent.com/x",
		"https://api.github.com/repos/x",
	} {
		if !redirectAllowed(ok) {
			t.Errorf("redirect %q refused", ok)
		}
	}
	for _, bad := range []string{
		"http://github.com/x", "https://evil.example.com/x",
		"https://github.com.evil.example.com/x",
	} {
		if redirectAllowed(bad) {
			t.Errorf("redirect %q allowed", bad)
		}
	}
}
