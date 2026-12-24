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
ln -s /etc/passwd "$TMP/pkg/link"
tar -czf "$TMP/link.tar.gz" -C "$TMP" pkg
safe_tar_list "$TMP/link.tar.gz" 2>/dev/null && fail "symlink tar accepted"
rm "$TMP/pkg/link"
tar -czf "$TMP/good.tar.gz" -C "$TMP" pkg
safe_tar_list "$TMP/good.tar.gz" || fail "good tar refused"
echo "install.sh tests OK"
