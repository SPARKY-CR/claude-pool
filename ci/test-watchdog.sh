#!/usr/bin/env bash
# Watchdog helper tests: loopback host gate, numeric env
# validation, pid-ownership check. No processes are started.
set -euo pipefail
cd "$(dirname "$0")/.."
export WATCHDOG_LIB=1
# shellcheck disable=SC1091
. ./claude-gateway-watchdog.sh

fail() { echo "FAIL: $*" >&2; exit 1; }
is_loopback_host 127.0.0.1 || fail "127.0.0.1 not loopback"
is_loopback_host localhost || fail "localhost not loopback"
is_loopback_host ::1 || fail "::1 not loopback"
is_loopback_host 0.0.0.0 && fail "0.0.0.0 treated as loopback"
is_loopback_host 192.168.1.5 && fail "LAN host treated as loopback"
valid_number 8787 1 65535 || fail "port refused"
valid_number 99999 1 65535 && fail "oversize port accepted"
valid_number '10;rm' 1 3600 && fail "metachar interval accepted"
valid_number '' 1 10 && fail "empty number accepted"
# Our own shell pid matches a pattern from its cmdline only when
# /proc exists; a nonsense pattern must not match.
if [ -r "/proc/$$/cmdline" ]; then
  pid_matches $$ "definitely-not-our-cmdline-xyz" && fail "pid pattern false match"
fi
pid_matches 999999 "serve" && fail "dead pid matched"
echo "watchdog tests OK"
