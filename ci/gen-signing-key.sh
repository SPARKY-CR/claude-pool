#!/usr/bin/env bash
# Generate the claude-pool release-signing key pair (Ed25519).
# Run this YOURSELF on your own device (Termux: pkg install openssl).
# The private key is written to a chmod-600 file and printed
# NOWHERE; paste its contents only into the GitHub Actions secret
# RELEASE_SIGNING_KEY (repo Settings -> Secrets and variables ->
# Actions -> New repository secret). Never send the private key
# in chat, never commit it. Keep an offline backup: if it is
# lost, a new key must be embedded and users update once by hand.
# The printed PUBLIC key is safe to share; it gets embedded in
# install.sh (RELEASE_PUBKEY_B64) and internal/commands/
# release_signing.go (releasePublicKeyB64).
set -euo pipefail

OUT="${1:-$HOME/claude-pool-release-key.pem}"
if [ -e "$OUT" ]; then
  echo "Refusing to overwrite existing key file: $OUT" >&2
  echo "Move it away first if you really want a new key." >&2
  exit 1
fi
command -v openssl >/dev/null 2>&1 || {
  echo "Need openssl. Termux: pkg install openssl" >&2; exit 1; }

umask 077
openssl genpkey -algorithm ed25519 -out "$OUT" 2>/dev/null
chmod 600 "$OUT"

# Raw 32-byte public key, base64 (last 32 bytes of the DER form).
PUB_B64="$(openssl pkey -in "$OUT" -pubout -outform DER 2>/dev/null \
  | tail -c 32 | openssl base64 -A)"

echo "Private key written to: $OUT (chmod 600, keep it secret + backed up offline)"
echo
echo "PUBLIC key (safe to share, embed this):"
echo "$PUB_B64"
echo
echo "Next steps:"
echo " 1. GitHub repo -> Settings -> Secrets and variables -> Actions"
echo "    -> New repository secret: name RELEASE_SIGNING_KEY,"
echo "    value = the whole contents of $OUT"
echo " 2. Apply the workflow env block from SECURITY.md (manual step)."
echo " 3. Send the PUBLIC key above to be embedded in the code."
