#!/usr/bin/env bash
# claude-pool one-line installer for Linux, Termux and macOS.
#   curl -fsSL https://raw.githubusercontent.com/SPARKY-CR/claude-pool/main/install.sh | bash
# Downloads the latest release binary + sidecar, verifies the
# checksum, installs to ~/.local/bin (Termux: $PREFIX/bin).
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

main() {
  local target version archive url install_dir stage run_cmd
  target="$(detect_target)"

  echo "claude-pool installer"
  echo "---------------------"
  step 1 "Target: ${target}"

  # Latest release tag from the GitHub API (no auth needed).
  TMP_DIR="$(mktemp -d)"
  download "https://api.github.com/repos/${REPO}/releases/latest" "$TMP_DIR/release.json" || {
    echo "No release found yet. Build from source: git clone https://github.com/${REPO} && cd claude-pool && bash ci/build.sh" >&2
    exit 1
  }
  version="$(grep -o '"tag_name": *"[^"]*"' "$TMP_DIR/release.json" | head -1 | cut -d'"' -f4)"
  if [ -z "$version" ]; then
    echo "Could not read latest release tag." >&2; exit 1
  fi
  archive="claude-pool-${version}-${target}.tar.gz"
  url="https://github.com/${REPO}/releases/download/${version}/${archive}"
  step 2 "Downloading ${archive} (${version})"
  download "$url" "$TMP_DIR/$archive"
  download "https://github.com/${REPO}/releases/download/${version}/SHA256SUMS.txt" "$TMP_DIR/SHA256SUMS.txt"

  step 3 "Verifying checksum"
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$TMP_DIR" && grep " ${archive}\$" SHA256SUMS.txt | sha256sum -c - >/dev/null) || {
      echo "Checksum verification failed; not installing." >&2; exit 1
    }
  elif command -v shasum >/dev/null 2>&1; then
    (cd "$TMP_DIR" && grep " ${archive}\$" SHA256SUMS.txt | shasum -a 256 -c - >/dev/null) || {
      echo "Checksum verification failed; not installing." >&2; exit 1
    }
  else
    echo "No sha256sum/shasum found; cannot verify download." >&2; exit 1
  fi
  echo "Checksum OK"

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

main "$@"
