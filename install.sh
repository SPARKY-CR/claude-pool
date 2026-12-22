#!/usr/bin/env bash
# claude-pool one-line installer for Linux, Termux and macOS.
#   curl -fsSL https://raw.githubusercontent.com/SPARKY-CR/claude-pool/main/install.sh | bash
# Downloads the latest release binary + sidecar, verifies the
# checksum, installs to ~/.local/bin (Termux: $PREFIX/bin).
# No root, no Go needed. Windows: see README (zip download).
set -euo pipefail

REPO="SPARKY-CR/claude-pool"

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
  local target version archive url tmp install_dir
  target="$(detect_target)"
  echo "claude-pool installer: target ${target}"

  # Latest release tag from the GitHub API (no auth needed).
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  download "https://api.github.com/repos/${REPO}/releases/latest" "$tmp/release.json" || {
    echo "No release found yet. Build from source: git clone https://github.com/${REPO} && cd claude-pool && bash ci/build.sh" >&2
    exit 1
  }
  version="$(grep -o '"tag_name": *"[^"]*"' "$tmp/release.json" | head -1 | cut -d'"' -f4)"
  if [ -z "$version" ]; then
    echo "Could not read latest release tag." >&2; exit 1
  fi
  archive="claude-pool-${version}-${target}.tar.gz"
  url="https://github.com/${REPO}/releases/download/${version}/${archive}"
  echo "Downloading ${archive} (${version})"
  download "$url" "$tmp/$archive"
  download "https://github.com/${REPO}/releases/download/${version}/SHA256SUMS.txt" "$tmp/SHA256SUMS.txt"

  echo "Verifying checksum"
  (cd "$tmp" && grep " ${archive}\$" SHA256SUMS.txt | sha256sum -c -) || {
    echo "Checksum verification failed; not installing." >&2; exit 1
  }

  tar -xzf "$tmp/$archive" -C "$tmp"
  local stage="$tmp/claude-pool-${version}-${target}"

  if [ -n "${INSTALL_DIR:-}" ]; then
    install_dir="${INSTALL_DIR}"   # explicit override, e.g. ~/claude-pool
  elif [ -n "${PREFIX:-}" ] && [ -d "${PREFIX}/bin" ]; then
    install_dir="${PREFIX}/bin"   # Termux
  else
    install_dir="${HOME}/.local/bin"
  fi
  mkdir -p "$install_dir"
  install -m 0755 "$stage/claude" "$install_dir/claude"
  install -m 0644 "$stage/impersonate_proxy.py" "$install_dir/impersonate_proxy.py"
  install -m 0755 "$stage/claude-gateway-watchdog.sh" "$install_dir/claude-gateway-watchdog.sh" 2>/dev/null || true

  echo
  echo "Installed: ${install_dir}/claude"
  case ":$PATH:" in
    *":${install_dir}:"*) ;;
    *) echo "Add it to PATH:  export PATH=\"${install_dir}:\$PATH\"" ;;
  esac
  echo
  echo "Next steps:"
  echo "  claude setup    # add an account (sessionKey, hidden paste)"
  echo "  claude serve    # local API gateway on 127.0.0.1:8787"
  echo "  claude limits   # measured rate-limit windows"
}

main "$@"
