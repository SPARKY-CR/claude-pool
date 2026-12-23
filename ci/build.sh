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
  cp impersonate_proxy.py claude-gateway-watchdog.sh "$stage/lib/"
  cp sync_hermes_models.py install.sh README.md LICENSE SECURITY.md "$stage/"
  if [ "$goos" = "windows" ]; then
    (cd "$OUT" && zip -qr "$name.zip" "$name")
  else
    tar -czf "$OUT/$name.tar.gz" -C "$OUT" "$name"
  fi
  rm -rf "$stage"
done

# checksums for every archive
cd "$OUT"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum claude-pool-* > SHA256SUMS.txt
else
  shasum -a 256 claude-pool-* > SHA256SUMS.txt
fi
echo "done: $OUT"
ls -lh
