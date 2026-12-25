#!/usr/bin/env bash
# Cross-platform release build. All build logic lives here; the
# GitHub workflow is a thin wrapper that only calls this script.
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${VERSION:-dev}"
# VERSION=auto: next patch release after the highest existing tag.
if [ "$VERSION" = "auto" ]; then
  VERSION="$(bash ci/next-version.sh)"
fi
echo "version: $VERSION"

# Security/quality checks live here, not in the workflow (the
# workflow is a thin wrapper and cannot be pushed by every
# maintainer tool). They run in CI (CI=true) or on demand with
# RUN_CHECKS=1; a plain local release build stays fast/offline.
if [ "${CI:-}" = "true" ] || [ "${RUN_CHECKS:-}" = "1" ]; then
  echo "checks: vet + race + govulncheck + python/shell tests"
  go vet ./...
  if command -v cc >/dev/null 2>&1 || command -v gcc >/dev/null 2>&1; then
    CGO_ENABLED=1 go test -race ./internal/gateway/ ./internal/config/ \
      ./internal/accounts/ ./internal/agent/ ./internal/commands/
  elif [ "${CI:-}" = "true" ]; then
    echo "race tests need a C compiler in CI" >&2; exit 1
  else
    echo "note: no C compiler; race tests skipped locally"
  fi
  # Pinned scanner version (bump deliberately, like action SHAs).
  if command -v govulncheck >/dev/null 2>&1; then
    govulncheck ./...
  else
    go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
  fi
  python3 -m py_compile impersonate_proxy.py sync_hermes_models.py claude_wake_proxy.py
  python3 -m unittest test_impersonate_proxy test_sync_hermes_models test_claude_wake_proxy
  bash -n install.sh claude-gateway-watchdog.sh
  bash ci/test-next-version.sh
  bash ci/test-install.sh
  bash ci/test-watchdog.sh
fi
OUT="${OUT:-dist}"
mkdir -p "$OUT"

# target list: GOOS/GOARCH
TARGETS=(
  "linux/amd64"
  "linux/arm64"
  "android/arm64"
  "windows/amd64"
  "darwin/amd64"
  "darwin/arm64"
)

for target in "${TARGETS[@]}"; do
  goos="${target%/*}"
  goarch="${target#*/}"
  name="claude-pool-${VERSION}-${goos}-${goarch}"
  bin="claude"
  [ "$goos" = "windows" ] && bin="claude.exe"
  stage="$OUT/$name"
  mkdir -p "$stage/lib"
  echo "building $target"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" \
    -o "$stage/$bin" ./cmd/claude
  cp impersonate_proxy.py claude-gateway-watchdog.sh claude_wake_proxy.py "$stage/lib/"
  cp sync_hermes_models.py install.sh README.md LICENSE SECURITY.md "$stage/"
  if [ "$goos" = "windows" ]; then
    (cd "$OUT" && zip -qr "$name.zip" "$name")
  else
    tar -czf "$OUT/$name.tar.gz" -C "$OUT" "$name"
  fi
  rm -rf "$stage"
done

# The installer itself is a release asset so `claude update` can
# checksum-verify it before executing (M1), not just the archive.
cp install.sh "$OUT/install.sh"

# checksums for every archive + the installer
cd "$OUT"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum claude-pool-* install.sh > SHA256SUMS.txt
else
  shasum -a 256 claude-pool-* install.sh > SHA256SUMS.txt
fi
cd ..

# Sign the checksums with the maintainer's Ed25519 release key.
# The private key comes only from the RELEASE_SIGNING_KEY env var
# (GitHub Actions secret, added by the maintainer; see
# SECURITY.md). Once a public key is embedded in install.sh, a
# CI build without the secret fails closed instead of publishing
# an unsigned release users would refuse.
if [ -n "${RELEASE_SIGNING_KEY:-}" ]; then
  go run ./ci/sign-release "$OUT/SHA256SUMS.txt"
elif grep -q '^RELEASE_PUBKEY_B64="[^"]' install.sh && [ "${CI:-}" = "true" ]; then
  echo "RELEASE_SIGNING_KEY secret missing but a public key is embedded; refusing unsigned release" >&2
  exit 1
else
  echo "note: RELEASE_SIGNING_KEY not set; release is unsigned (signing not configured yet)"
fi
echo "done: $OUT"
ls -lh "$OUT"
