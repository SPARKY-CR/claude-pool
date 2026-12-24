#!/usr/bin/env bash
# Installer helper tests: version pin validation, mandatory
# checksum (good/bad/missing/duplicate), unsafe tar refusal.
set -euo pipefail
cd "$(dirname "$0")/.."
export INSTALL_SH_LIB=1
# shellcheck disable=SC1091
source ./install.sh

fail() { echo "FAIL: $*" >&2; exit 1; }
valid_version v1.2.3 || fail "v1.2.3 refused"
valid_version v0.10.20 || fail "v0.10.20 refused"
valid_version main && fail "main accepted as pin"
valid_version ../v1.2.3 && fail "traversal tag accepted"
valid_version 'v1.2.3;rm' && fail "metachar tag accepted"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/pkg"
echo hello > "$TMP/pkg/claude"
tar -czf "$TMP/claude-pool-v1.2.3-linux-amd64.tar.gz" -C "$TMP" pkg
archive="claude-pool-v1.2.3-linux-amd64.tar.gz"
(cd "$TMP" && sha256sum "$archive" > SHA256SUMS.txt)
verify_checksum "$archive" "$TMP/SHA256SUMS.txt" || fail "good checksum refused"
echo tamper >> "$TMP/$archive"
verify_checksum "$archive" "$TMP/SHA256SUMS.txt" 2>/dev/null && fail "tampered archive accepted"
(cd "$TMP" && sha256sum "$archive" > SHA256SUMS.txt)
cp "$TMP/SHA256SUMS.txt" "$TMP/dup.txt" && cat "$TMP/dup.txt" >> "$TMP/SHA256SUMS.txt"
verify_checksum "$archive" "$TMP/SHA256SUMS.txt" 2>/dev/null && fail "duplicate checksum accepted"
printf '%s  other.tar.gz\n' "$(printf '0%.0s' {1..64})" > "$TMP/SHA256SUMS.txt"
verify_checksum "$archive" "$TMP/SHA256SUMS.txt" 2>/dev/null && fail "missing checksum accepted"

# Unsafe tar: ../ entry and symlink entry are refused.
mkdir -p "$TMP/evil"
echo x > "$TMP/evil/x"
tar -czf "$TMP/evil.tar.gz" -C "$TMP/evil" ../evil/x 2>/dev/null || true
if tar -tzf "$TMP/evil.tar.gz" | grep -q '\.\.'; then
  safe_tar_list "$TMP/evil.tar.gz" 2>/dev/null && fail "traversal tar accepted"
fi
# Release signature: good passes; tampered sums, wrong key,
# missing/malformed signature and malformed pubkey fail closed.
if command -v openssl >/dev/null 2>&1; then
  openssl genpkey -algorithm ed25519 -out "$TMP/key.pem" 2>/dev/null
  openssl genpkey -algorithm ed25519 -out "$TMP/other.pem" 2>/dev/null
  pub_b64="$(openssl pkey -in "$TMP/key.pem" -pubout -outform DER 2>/dev/null | tail -c 32 | openssl base64 -A)"
  other_pub_b64="$(openssl pkey -in "$TMP/other.pem" -pubout -outform DER 2>/dev/null | tail -c 32 | openssl base64 -A)"
  printf '%s  install.sh\n' "$(printf 'c%.0s' {1..64})" > "$TMP/SHA256SUMS.txt"
  openssl pkeyutl -sign -inkey "$TMP/key.pem" -rawin \
    -in "$TMP/SHA256SUMS.txt" -out "$TMP/sig.bin" 2>/dev/null
  openssl base64 -A -in "$TMP/sig.bin" > "$TMP/SHA256SUMS.txt.sig"
  verify_signature "$TMP/SHA256SUMS.txt" "$TMP/SHA256SUMS.txt.sig" "$pub_b64" \
    || fail "good signature refused"
  cp "$TMP/SHA256SUMS.txt" "$TMP/sums.bak"
  echo tamper >> "$TMP/SHA256SUMS.txt"
  verify_signature "$TMP/SHA256SUMS.txt" "$TMP/SHA256SUMS.txt.sig" "$pub_b64" 2>/dev/null \
    && fail "tampered sums accepted"
  cp "$TMP/sums.bak" "$TMP/SHA256SUMS.txt"
  verify_signature "$TMP/SHA256SUMS.txt" "$TMP/SHA256SUMS.txt.sig" "$other_pub_b64" 2>/dev/null \
    && fail "wrong public key accepted"
  : > "$TMP/empty.sig"
  verify_signature "$TMP/SHA256SUMS.txt" "$TMP/empty.sig" "$pub_b64" 2>/dev/null \
    && fail "missing signature accepted"
  echo '!!!not-base64!!!' > "$TMP/bad.sig"
  verify_signature "$TMP/SHA256SUMS.txt" "$TMP/bad.sig" "$pub_b64" 2>/dev/null \
    && fail "malformed signature accepted"
  verify_signature "$TMP/SHA256SUMS.txt" "$TMP/SHA256SUMS.txt.sig" 'dGlueQ==' 2>/dev/null \
    && fail "malformed public key accepted"
  verify_signature "$TMP/SHA256SUMS.txt" "$TMP/nope.sig" "$pub_b64" 2>/dev/null \
    && fail "absent signature file accepted"
fi

ln -s /etc/passwd "$TMP/pkg/link"
tar -czf "$TMP/link.tar.gz" -C "$TMP" pkg
safe_tar_list "$TMP/link.tar.gz" 2>/dev/null && fail "symlink tar accepted"
rm "$TMP/pkg/link"
tar -czf "$TMP/good.tar.gz" -C "$TMP" pkg
safe_tar_list "$TMP/good.tar.gz" || fail "good tar refused"
echo "install.sh tests OK"
