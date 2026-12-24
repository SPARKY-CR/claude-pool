#!/usr/bin/env bash
# claude-pool one-line installer for Linux, Termux and macOS.
#   curl -fsSL https://raw.githubusercontent.com/SPARKY-CR/claude-pool/main/install.sh | bash
# Downloads a release binary + sidecar, verifies the checksum
# (mandatory, fail-closed), installs to ~/.local/bin (Termux:
# $PREFIX/bin). Pin a release instead of latest with
#   CLAUDE_POOL_VERSION=v1.2.3 bash install.sh
#   curl -fsSL .../install.sh | bash -s -- --version v1.2.3
# Checksums prove integrity against the release's SHA256SUMS, not
# provenance (no signing key); set CLAUDE_POOL_REQUIRE_ATTESTATION=1
# to also require a GitHub build-provenance attestation via gh.
# Set INSTALL_DIR to install elsewhere, e.g. INSTALL_DIR=$HOME/claude
# No root, no Go needed. Windows: see README (zip download).
set -euo pipefail

REPO="SPARKY-CR/claude-pool"
TMP_DIR=""

cleanup() {
  if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT

step() { printf '[%s/4] %s\n' "$1" "$2"; }

detect_target() {
  local os arch
  case "$(uname -s)" in
    Linux) os="linux" ;;
    Darwin) os="darwin" ;;
    *) echo "Unsupported OS: $(uname -s). See README for Windows/manual install." >&2; exit 1 ;;
  esac
  # Termux runs on Android: use the android build there.
  if [ -n "${TERMUX_VERSION:-}" ] || [ -d /data/data/com.termux ]; then
    os="android"
  fi
  case "$(uname -m)" in
    x86_64|amd64) arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *) echo "Unsupported architecture: $(uname -m)" >&2; exit 1 ;;
  esac
  echo "${os}-${arch}"
}

download() { # url dest
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$1" -o "$2"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$2" "$1"
  else
    echo "Need curl or wget. Termux: pkg install curl" >&2; exit 1
  fi
}

valid_version() {
  case "$1" in
    v[0-9]*.[0-9]*.[0-9]*) ;;
    *) return 1 ;;
  esac
  case "$1" in
    *[!0-9A-Za-z.-]*) return 1 ;;
  esac
  return 0
}

# verify_checksum ARCHIVE SUMSFILE: exactly one well-formed line
# for ARCHIVE and it must match. Anything else fails closed.
verify_checksum() {
  local archive="$1" sums="$2" lines line hash
  lines="$(grep -c " ${archive}\$" "$sums" || true)"
  if [ "$lines" != "1" ]; then
    echo "Checksum verification failed: expected exactly one entry for ${archive}." >&2
    return 1
  fi
  line="$(grep " ${archive}\$" "$sums")"
  hash="${line%% *}"
  case "$hash" in
    *[!0-9a-f]*|'') echo "Checksum verification failed: malformed hash." >&2; return 1 ;;
  esac
  if [ "${#hash}" != "64" ]; then
    echo "Checksum verification failed: malformed hash length." >&2; return 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$(dirname "$sums")" && printf '%s  %s\n' "$hash" "$archive" | sha256sum -c - >/dev/null)
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$(dirname "$sums")" && printf '%s  %s\n' "$hash" "$archive" | shasum -a 256 -c - >/dev/null)
  else
    echo "No sha256sum/shasum found; cannot verify download." >&2; return 1
  fi
}

# safe_tar_list ARCHIVE: refuse absolute paths, .. components and
# link entries before extraction, so a tampered archive cannot
# write outside the staging dir even if checksums were swapped.
safe_tar_list() {
  local entry
  tar -tzf "$1" > "$1.list" || return 1
  while IFS= read -r entry; do
    case "$entry" in
      /*|../*|*/../*|*/..)
        echo "Refusing archive with unsafe path: $entry" >&2; return 1 ;;
    esac
  done < "$1.list"
  if tar -tvzf "$1" | grep -E '^[lh]' >/dev/null 2>&1; then
    echo "Refusing archive containing link entries." >&2; return 1
  fi
  return 0
}

main() {
  local target version archive url install_dir stage run_cmd
  version="${CLAUDE_POOL_VERSION:-}"
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) [ $# -ge 2 ] || { echo "--version needs a tag, e.g. --version v1.2.3" >&2; exit 1; }
        version="$2"; shift 2 ;;
      --version=*) version="${1#--version=}"; shift ;;
      *) echo "Unknown argument: $1 (use --version vX.Y.Z)" >&2; exit 1 ;;
    esac
  done
  if [ -n "$version" ] && ! valid_version "$version"; then
    echo "Bad version tag: $version (expected vX.Y.Z)" >&2; exit 1
  fi
  target="$(detect_target)"

  echo "claude-pool installer"
  echo "---------------------"
  step 1 "Target: ${target}"

  TMP_DIR="$(mktemp -d)"
  if [ -z "$version" ]; then
    # Latest release tag from the GitHub API (no auth needed).
    download "https://api.github.com/repos/${REPO}/releases/latest" "$TMP_DIR/release.json" || {
      echo "No release found yet. Build from source: git clone https://github.com/${REPO} && cd claude-pool && bash ci/build.sh" >&2
      exit 1
    }
    version="$(grep -o '"tag_name": *"[^"]*"' "$TMP_DIR/release.json" | head -1 | cut -d'"' -f4)"
    if ! valid_version "$version"; then
      echo "Could not read a valid latest release tag." >&2; exit 1
    fi
  else
    echo "Pinned release: ${version}"
  fi
  archive="claude-pool-${version}-${target}.tar.gz"
  url="https://github.com/${REPO}/releases/download/${version}/${archive}"
  step 2 "Downloading ${archive} (${version})"
  download "$url" "$TMP_DIR/$archive"
  download "https://github.com/${REPO}/releases/download/${version}/SHA256SUMS.txt" "$TMP_DIR/SHA256SUMS.txt"

  step 3 "Verifying checksum"
  verify_checksum "$archive" "$TMP_DIR/SHA256SUMS.txt" || {
    echo "Checksum verification failed; not installing." >&2; exit 1
  }
  echo "Checksum OK"
  if [ "${CLAUDE_POOL_REQUIRE_ATTESTATION:-}" = "1" ]; then
    if ! command -v gh >/dev/null 2>&1; then
      echo "CLAUDE_POOL_REQUIRE_ATTESTATION=1 but gh is not installed; not installing." >&2; exit 1
    fi
    gh attestation verify "$TMP_DIR/$archive" --repo "$REPO" >/dev/null || {
      echo "Attestation verification failed; not installing." >&2; exit 1
    }
    echo "Attestation OK"
  fi
  safe_tar_list "$TMP_DIR/$archive" || exit 1

  tar -xzf "$TMP_DIR/$archive" -C "$TMP_DIR"
  stage="$TMP_DIR/claude-pool-${version}-${target}"

  if [ -n "${INSTALL_DIR:-}" ]; then
    install_dir="${INSTALL_DIR}"   # explicit override, e.g. ~/claude
  elif [ -n "${PREFIX:-}" ] && [ -d "${PREFIX}/bin" ]; then
    install_dir="${PREFIX}/bin"   # Termux
  else
    install_dir="${HOME}/.local/bin"
  fi
  step 4 "Installing to ${install_dir}"
  mkdir -p "$install_dir/lib"
  install -m 0755 "$stage/claude" "$install_dir/claude"
  # New layout: lib/ holds the sidecar + watchdog. Fall back to the
  # old flat archive layout so older releases still install cleanly.
  if [ -f "$stage/lib/impersonate_proxy.py" ]; then
    install -m 0644 "$stage/lib/impersonate_proxy.py" "$install_dir/lib/impersonate_proxy.py"
    install -m 0755 "$stage/lib/claude-gateway-watchdog.sh" "$install_dir/lib/claude-gateway-watchdog.sh" 2>/dev/null || true
  else
    install -m 0644 "$stage/impersonate_proxy.py" "$install_dir/lib/impersonate_proxy.py"
    install -m 0755 "$stage/claude-gateway-watchdog.sh" "$install_dir/lib/claude-gateway-watchdog.sh" 2>/dev/null || true
  fi
  # Migration: remove old flat copies from previous installs.
  rm -f "$install_dir/impersonate_proxy.py" "$install_dir/claude-gateway-watchdog.sh"

  case ":$PATH:" in
    *":${install_dir}:"*) run_cmd="claude" ;;
    *) run_cmd="${install_dir}/claude" ;;
  esac

  echo
  echo "Installed successfully"
  echo "----------------------"
  echo "Binary : ${install_dir}/claude"
  echo "Lib    : ${install_dir}/lib/ (sidecar + watchdog)"
  echo "Run    : ${run_cmd}"
  echo
  # Sidecar (browser fingerprint) auto-starts when python3 +
  # curl_cffi exist; say exactly how to enable it when they don't.
  if command -v python3 >/dev/null 2>&1 && python3 -c 'import curl_cffi' >/dev/null 2>&1; then
    echo "Sidecar: ready (auto-starts with chat/accounts/serve)"
  elif [ "${INSTALL_SIDECAR:-}" = "1" ] && { [ -n "${TERMUX_VERSION:-}" ] || [ -d /data/data/com.termux ]; }; then
    # Opt-in only: never install packages without being asked.
    echo "Sidecar: installing Python + curl_cffi (INSTALL_SIDECAR=1)..."
    pkg install -y python && pip install 'curl_cffi==0.13.0' \
      && echo "Sidecar: ready (auto-starts with chat/accounts/serve)" \
      || echo "Sidecar: install failed; chat still works direct. Retry: pkg install python && pip install 'curl_cffi==0.13.0'"
  elif [ -n "${TERMUX_VERSION:-}" ] || [ -d /data/data/com.termux ]; then
    echo "Sidecar: off (optional, helps when Cloudflare blocks direct requests)."
    echo "  Enable in one command: pkg install python && pip install 'curl_cffi==0.13.0'"
    echo "  Or reinstall with:     curl -fsSL https://raw.githubusercontent.com/${REPO}/main/install.sh | INSTALL_SIDECAR=1 bash"
  else
    echo "Sidecar: off (optional). Enable: pip install 'curl_cffi==0.13.0'"
  fi
  echo
  echo "Next steps:"
  echo "  ${run_cmd} setup    # add an account (sessionKey, hidden paste)"
  echo "  ${run_cmd} serve    # local API gateway on 127.0.0.1:8787"
  echo "  ${run_cmd} limits   # exact limit windows and resets"
  echo "  ${run_cmd} update   # update to the latest release (accounts kept)"
}

# INSTALL_SH_LIB=1 lets tests source the helpers without installing.
if [ "${INSTALL_SH_LIB:-}" != "1" ]; then
  main "$@"
fi
