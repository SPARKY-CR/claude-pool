#!/usr/bin/env bash
# Tests for ci/next-version.sh. Run: bash ci/test-next-version.sh
set -euo pipefail
cd "$(dirname "$0")/.."

check() { # expected, tags...
  local expected="$1"; shift
  local got
  got="$(bash ci/next-version.sh "$@")"
  if [ "$got" != "$expected" ]; then
    echo "FAIL: tags [$*] -> $got, want $expected" >&2
    exit 1
  fi
  echo "ok: [$*] -> $got"
}

# Explicit empty tag list: with no argument the script reads real git
# tags, which exist in CI (fetch-depth: 0) and broke this check there.
check v0.1.0 ""
check v1.1.1 v1.0.0 v1.1.0
check v1.10.1 v1.9.9 v1.10.0
check v2.0.1 v1.9.9 v2.0.0
check v1.2.4 v1.2.3 not-a-tag v1.2 v1.2.3-rc1
check v0.1.1 v0.1.0
echo "all next-version tests passed"
