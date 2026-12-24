#!/bin/sh
# claude-gateway-watchdog.sh -- keep the Claude pool gateway and its
# browser-fingerprint sidecar alive without systemd.
#
# It starts the sidecar (127.0.0.1:8790) and the gateway
# (127.0.0.1:8787), polls their /health endpoints, and restarts
# whichever is down, with exponential backoff so a broken setup
# cannot spin in a hot restart loop. Logs are capped by size
# (copy-truncate rotation, one old copy kept, chmod 600).
#
# Usage:
#   ./lib/claude-gateway-watchdog.sh           # run in foreground
#   nohup ./lib/claude-gateway-watchdog.sh >> watchdog.log 2>&1 &
#   ./lib/claude-gateway-watchdog.sh status    # pids + health bodies
#   ./lib/claude-gateway-watchdog.sh stop      # stop watchdog + children
# (Old flat layout next to the binary still works.)
#
# Configuration (environment):
#   CLAUDE_GATEWAY_DIR   install folder with the binary
#                        (default: parent of lib/, else script folder)
#   CLAUDE_BIN           gateway binary (default: claude-amd64 or
#                        claude-arm64 in CLAUDE_GATEWAY_DIR, else claude)
#   PYTHON               python for the sidecar (default: python3)
#   SIDECAR_SCRIPT       default: $CLAUDE_GATEWAY_DIR/lib/impersonate_proxy.py
#                        (falls back to the old flat location)
#   WATCHDOG_SIDECAR     auto (default) | on | off
#                        auto: use the sidecar when python3 + curl_cffi
#                        are available, else run the gateway direct.
#                        on: sidecar required. off: gateway direct.
#   GATEWAY_HOST         default 127.0.0.1; non-loopback refused
#                        unless CLAUDE_ALLOW_REMOTE=1 (plain HTTP)
#   GATEWAY_PORT         default 8787
#   SIDECAR_PORT         default 8790
#   WATCHDOG_LOG_DIR     default $CLAUDE_GATEWAY_DIR/logs
#   WATCHDOG_INTERVAL    health-check seconds (default 10)
#   WATCHDOG_MAX_LOG_BYTES  per-log cap before rotation (default 5242880)
#   WATCHDOG_START_WAIT  seconds to wait for health after a start (15)
#   GATEWAY_EXTRA_ARGS   extra gateway flags, e.g. "--api-key ..." is
#                        NOT recommended here; prefer ~/.claude_api_key
#   SIDECAR_EXTRA_ARGS   extra sidecar flags, e.g. "--impersonate safari"
#
# Safe on a small sandbox: no systemd, no root, binds localhost only,
# one instance at a time (lock dir with stale-pid takeover). Run it
# as the same user that ran `claude setup`, so HOME finds the
# pooled accounts. A reboot still needs a manual start (or cron
# @reboot) -- there is no service manager to hook into.

set -u
umask 077

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
# New layout: watchdog lives in <install>/lib/, binary at <install>/claude.
# Old flat layout: watchdog next to the binary. Support both.
case "$SCRIPT_DIR" in
    */lib) DEFAULT_DIR=$(dirname -- "$SCRIPT_DIR") ;;
    *)     DEFAULT_DIR=$SCRIPT_DIR ;;
esac
DIR=${CLAUDE_GATEWAY_DIR:-$DEFAULT_DIR}
PYTHON=${PYTHON:-python3}
if [ -n "${SIDECAR_SCRIPT:-}" ]; then
    :
elif [ -f "$DIR/lib/impersonate_proxy.py" ]; then
    SIDECAR_SCRIPT=$DIR/lib/impersonate_proxy.py
elif [ -f "$SCRIPT_DIR/impersonate_proxy.py" ]; then
    SIDECAR_SCRIPT=$SCRIPT_DIR/impersonate_proxy.py
else
    SIDECAR_SCRIPT=$DIR/lib/impersonate_proxy.py
fi
SIDECAR_MODE=${WATCHDOG_SIDECAR:-auto}
HOST=${GATEWAY_HOST:-127.0.0.1}
PORT=${GATEWAY_PORT:-8787}
SIDECAR_PORT=${SIDECAR_PORT:-8790}
LOG_DIR=${WATCHDOG_LOG_DIR:-$DIR/logs}
RUN_DIR=${WATCHDOG_RUN_DIR:-$LOG_DIR}
INTERVAL=${WATCHDOG_INTERVAL:-10}
MAX_LOG=${WATCHDOG_MAX_LOG_BYTES:-5242880}
START_WAIT=${WATCHDOG_START_WAIT:-15}
GATEWAY_EXTRA_ARGS=${GATEWAY_EXTRA_ARGS:-}
SIDECAR_EXTRA_ARGS=${SIDECAR_EXTRA_ARGS:-}

GW_LOG=$LOG_DIR/gateway.log
SC_LOG=$LOG_DIR/sidecar.log
GW_PIDFILE=$RUN_DIR/gateway.pid
SC_PIDFILE=$RUN_DIR/sidecar.pid
LOCK_DIR=$RUN_DIR/watchdog.lock.d

GW_PID=""
SC_PID=""
GW_FAILS=0
SC_FAILS=0
GW_NEXT_TRY=0
SC_NEXT_TRY=0
SIDECAR_ON=0

log() {
    printf '%s watchdog: %s\n' "$(date '+%Y-%m-%dT%H:%M:%S%z')" "$*"
}

now() { date +%s; }

pid_alive() {
    [ -n "$1" ] && kill -0 "$1" 2>/dev/null
}

is_loopback_host() {
    case $1 in
        127.*|localhost|*.localhost|::1) return 0 ;;
        *) return 1 ;;
    esac
}

valid_number() { # value min max
    case $1 in ''|*[!0-9]*) return 1 ;; esac
    [ "$1" -ge "$2" ] && [ "$1" -le "$3" ]
}

# pid_matches PID PATTERN: when /proc is available, the pid must
# actually be our process (guards pidfile PID-reuse: stop must
# never kill an unrelated process that inherited the number).
pid_matches() {
    pid_alive "$1" || return 1
    if [ -r "/proc/$1/cmdline" ]; then
        tr '\0' ' ' < "/proc/$1/cmdline" 2>/dev/null | grep -F -q -- "$2"
        return $?
    fi
    return 0
}

refuse_symlink() {
    if [ -L "$1" ]; then
        log "refusing symlinked path: $1"
        return 1
    fi
    return 0
}

# http_get URL -> body on stdout, non-zero exit when unreachable.
http_get() {
    if command -v curl >/dev/null 2>&1; then
        curl -sS -m 3 "$1" 2>/dev/null
    elif command -v wget >/dev/null 2>&1; then
        wget -qO- -T 3 "$1" 2>/dev/null
    else
        "$PYTHON" -c 'import sys,urllib.request;print(urllib.request.urlopen(sys.argv[1],timeout=3).read().decode())' "$1" 2>/dev/null
    fi
}

gateway_health() {
    case $HOST in
        *:*) http_get "http://[$HOST]:$PORT/health" ;;
        *)   http_get "http://$HOST:$PORT/health" ;;
    esac
}
sidecar_health() { http_get "http://127.0.0.1:$SIDECAR_PORT/health"; }

# rotate_log FILE: copy-truncate past the cap, keep one old copy.
rotate_log() {
    refuse_symlink "$1" || return 0
    refuse_symlink "$1.1" || return 0
    [ -f "$1" ] || return 0
    size=$(wc -c < "$1" 2>/dev/null | tr -d ' ')
    case $size in ''|*[!0-9]*) return 0 ;; esac
    if [ "$size" -gt "$MAX_LOG" ]; then
        cp "$1" "$1.1" 2>/dev/null && chmod 600 "$1.1" 2>/dev/null
        : > "$1"
        log "rotated $1 (was $size bytes, cap $MAX_LOG)"
    fi
}

# backoff FAILS -> seconds to wait before the next restart attempt.
backoff() {
    case $1 in
        0|1) echo "$INTERVAL" ;;
        2) echo $((INTERVAL * 2)) ;;
        3) echo $((INTERVAL * 4)) ;;
        4) echo $((INTERVAL * 8)) ;;
        *) echo 120 ;;
    esac
}

stop_pid() { # pid [cmdline-pattern]
    pid=$1
    if [ -n "${2:-}" ]; then
        pid_matches "$pid" "$2" || return 0
    else
        pid_alive "$pid" || return 0
    fi
    kill "$pid" 2>/dev/null
    i=0
    while pid_alive "$pid" && [ "$i" -lt 5 ]; do
        sleep 1
        i=$((i + 1))
    done
    if pid_alive "$pid"; then
        kill -9 "$pid" 2>/dev/null
    fi
}

prepare_log() {
    refuse_symlink "$1" || return 1
    [ -f "$1" ] || : > "$1"
    chmod 600 "$1" 2>/dev/null
}

start_sidecar() {
    stop_pid "$SC_PID" "impersonate_proxy.py"
    prepare_log "$SC_LOG" || return 1
    log "starting sidecar on 127.0.0.1:$SIDECAR_PORT"
    # Word splitting of *_EXTRA_ARGS is intentional (local config).
    # shellcheck disable=SC2086
    "$PYTHON" "$SIDECAR_SCRIPT" --port "$SIDECAR_PORT" $SIDECAR_EXTRA_ARGS \
        >> "$SC_LOG" 2>&1 &
    SC_PID=$!
    printf '%s\n' "$SC_PID" > "$SC_PIDFILE"
    chmod 600 "$SC_PIDFILE" 2>/dev/null
    i=0
    while [ "$i" -lt "$START_WAIT" ]; do
        if sidecar_health >/dev/null; then
            log "sidecar healthy (pid $SC_PID)"
            SC_FAILS=0
            return 0
        fi
        pid_alive "$SC_PID" || break
        sleep 1
        i=$((i + 1))
    done
    SC_FAILS=$((SC_FAILS + 1))
    SC_NEXT_TRY=$(( $(now) + $(backoff "$SC_FAILS") ))
    log "sidecar not healthy (failures $SC_FAILS, next try in $(backoff "$SC_FAILS")s; see $SC_LOG)"
    return 1
}

start_gateway() {
    stop_pid "$GW_PID" "serve"
    prepare_log "$GW_LOG" || return 1
    if [ "$SIDECAR_ON" -eq 1 ]; then
        imp="http://127.0.0.1:$SIDECAR_PORT"
    else
        imp="off"
    fi
    log "starting gateway on $HOST:$PORT (impersonate $imp)"
    # shellcheck disable=SC2086
    "$CLAUDE_BIN" serve --host "$HOST" --port "$PORT" \
        --impersonate "$imp" $GATEWAY_EXTRA_ARGS \
        >> "$GW_LOG" 2>&1 &
    GW_PID=$!
    printf '%s\n' "$GW_PID" > "$GW_PIDFILE"
    chmod 600 "$GW_PIDFILE" 2>/dev/null
    i=0
    while [ "$i" -lt "$START_WAIT" ]; do
        body=$(gateway_health) && case $body in
            *'"status":"ok"'*)
                if pid_alive "$GW_PID"; then
                    log "gateway healthy (pid $GW_PID): $body"
                else
                    log "gateway port already served by another process: $body"
                fi
                GW_FAILS=0
                return 0
                ;;
        esac
        pid_alive "$GW_PID" || break
        sleep 1
        i=$((i + 1))
    done
    GW_FAILS=$((GW_FAILS + 1))
    GW_NEXT_TRY=$(( $(now) + $(backoff "$GW_FAILS") ))
    log "gateway not healthy (failures $GW_FAILS, next try in $(backoff "$GW_FAILS")s; see $GW_LOG)"
    return 1
}

find_binary() {
    if [ -n "${CLAUDE_BIN:-}" ]; then
        [ -x "$CLAUDE_BIN" ] && return 0
        log "CLAUDE_BIN=$CLAUDE_BIN is not executable"
        return 1
    fi
    case $(uname -m) in
        aarch64|arm64) candidates="claude-arm64 claude-amd64 claude" ;;
        *) candidates="claude-amd64 claude-arm64 claude" ;;
    esac
    for name in $candidates; do
        if [ -x "$DIR/$name" ]; then
            CLAUDE_BIN=$DIR/$name
            return 0
        fi
    done
    if command -v claude >/dev/null 2>&1; then
        CLAUDE_BIN=$(command -v claude)
        return 0
    fi
    log "no gateway binary found in $DIR (set CLAUDE_BIN)"
    return 1
}

sidecar_available() {
    command -v "$PYTHON" >/dev/null 2>&1 || return 1
    [ -f "$SIDECAR_SCRIPT" ] || return 1
    "$PYTHON" -c 'import curl_cffi' >/dev/null 2>&1
}

cleanup() {
    log "stopping"
    stop_pid "$GW_PID" "serve"
    stop_pid "$SC_PID" "impersonate_proxy.py"
    rm -f "$GW_PIDFILE" "$SC_PIDFILE"
    rm -rf "$LOCK_DIR"
    exit 0
}

acquire_lock() {
    refuse_symlink "$LOG_DIR" || return 1
    refuse_symlink "$RUN_DIR" || return 1
    mkdir -p "$LOG_DIR" "$RUN_DIR" || return 1
    refuse_symlink "$LOCK_DIR" || return 1
    refuse_symlink "$GW_PIDFILE" || return 1
    refuse_symlink "$SC_PIDFILE" || return 1
    chmod 700 "$LOG_DIR" 2>/dev/null
    if mkdir "$LOCK_DIR" 2>/dev/null; then
        printf '%s\n' "$$" > "$LOCK_DIR/pid"
        return 0
    fi
    old=$(cat "$LOCK_DIR/pid" 2>/dev/null || echo "")
    if pid_matches "$old" "claude-gateway-watchdog"; then
        log "another watchdog is already running (pid $old); exiting"
        return 1
    fi
    log "taking over stale watchdog lock (old pid ${old:-unknown})"
    rm -rf "$LOCK_DIR"
    mkdir "$LOCK_DIR" 2>/dev/null || return 1
    printf '%s\n' "$$" > "$LOCK_DIR/pid"
    return 0
}

cmd_status() {
    mkdir -p "$LOG_DIR" "$RUN_DIR" 2>/dev/null
    for pair in "watchdog:$LOCK_DIR/pid" "gateway:$GW_PIDFILE" "sidecar:$SC_PIDFILE"; do
        name=${pair%%:*}
        file=${pair#*:}
        pid=$(cat "$file" 2>/dev/null || echo "")
        if pid_alive "$pid"; then
            echo "$name: running (pid $pid)"
        else
            echo "$name: not running"
        fi
    done
    echo "gateway health: $(gateway_health || echo unreachable)"
    echo "sidecar health: $(sidecar_health || echo unreachable)"
}

cmd_stop() {
    pid=$(cat "$LOCK_DIR/pid" 2>/dev/null || echo "")
    if pid_matches "$pid" "claude-gateway-watchdog"; then
        log "stopping watchdog pid $pid"
        kill "$pid" 2>/dev/null
        i=0
        while pid_alive "$pid" && [ "$i" -lt 10 ]; do
            sleep 1
            i=$((i + 1))
        done
    fi
    # Fallback: children recorded in pidfiles.
    for file in "$GW_PIDFILE" "$SC_PIDFILE"; do
        pid=$(cat "$file" 2>/dev/null || echo "")
        case $file in
            *gateway*) stop_pid "$pid" "serve" ;;
            *)         stop_pid "$pid" "impersonate_proxy.py" ;;
        esac
        rm -f "$file"
    done
    rm -rf "$LOCK_DIR"
    echo "stopped"
}

cmd_run() {
    if ! is_loopback_host "$HOST" && [ "${CLAUDE_ALLOW_REMOTE:-}" != "1" ]; then
        log "refusing non-loopback GATEWAY_HOST=$HOST over plain HTTP; set CLAUDE_ALLOW_REMOTE=1 only behind a TLS proxy/SSH tunnel"
        exit 1
    fi
    valid_number "$PORT" 1 65535 || { log "bad GATEWAY_PORT=$PORT"; exit 1; }
    valid_number "$SIDECAR_PORT" 1 65535 || { log "bad SIDECAR_PORT=$SIDECAR_PORT"; exit 1; }
    valid_number "$INTERVAL" 1 3600 || { log "bad WATCHDOG_INTERVAL=$INTERVAL"; exit 1; }
    valid_number "$MAX_LOG" 1024 1073741824 || { log "bad WATCHDOG_MAX_LOG_BYTES=$MAX_LOG"; exit 1; }
    valid_number "$START_WAIT" 1 600 || { log "bad WATCHDOG_START_WAIT=$START_WAIT"; exit 1; }
    find_binary || exit 1
    case $SIDECAR_MODE in
        off)
            SIDECAR_ON=0
            log "sidecar disabled (WATCHDOG_SIDECAR=off); gateway direct"
            ;;
        on)
            if sidecar_available; then
                SIDECAR_ON=1
            else
                log "sidecar required but python3/curl_cffi/script missing; exiting"
                exit 1
            fi
            ;;
        auto)
            if sidecar_available; then
                SIDECAR_ON=1
            else
                SIDECAR_ON=0
                log "sidecar unavailable (python3/curl_cffi missing); gateway direct"
            fi
            ;;
        *)
            log "bad WATCHDOG_SIDECAR=$SIDECAR_MODE (auto|on|off)"
            exit 1
            ;;
    esac
    acquire_lock || exit 1
    trap cleanup INT TERM
    log "watchdog up (pid $$, dir $DIR, binary $CLAUDE_BIN, interval ${INTERVAL}s)"
    if [ "$SIDECAR_ON" -eq 1 ]; then
        start_sidecar || true
    fi
    start_gateway || true
    while :; do
        sleep "$INTERVAL" &
        wait $! 2>/dev/null
        rotate_log "$GW_LOG"
        [ "$SIDECAR_ON" -eq 1 ] && rotate_log "$SC_LOG"
        if [ "$SIDECAR_ON" -eq 1 ]; then
            if sidecar_health >/dev/null; then
                SC_FAILS=0
            elif [ "$(now)" -ge "$SC_NEXT_TRY" ]; then
                log "sidecar health check failed; restarting"
                start_sidecar || true
            fi
        fi
        body=$(gateway_health) || body=""
        case $body in
            *'"status":"ok"'*)
                GW_FAILS=0
                ;;
            *'"status":"degraded"'*)
                # Gateway is up but its sidecar probe fails. If the
                # sidecar itself is healthy now, the gateway holds a
                # stale view; restart it. Otherwise the sidecar
                # restart above is the fix -- give it a cycle.
                if [ "$SIDECAR_ON" -eq 0 ] || sidecar_health >/dev/null; then
                    if [ "$(now)" -ge "$GW_NEXT_TRY" ]; then
                        log "gateway degraded but sidecar ok; restarting gateway: $body"
                        start_gateway || true
                    fi
                else
                    log "gateway degraded (sidecar down): $body"
                fi
                ;;
            *)
                if [ "$(now)" -ge "$GW_NEXT_TRY" ]; then
                    log "gateway health check failed; restarting"
                    start_gateway || true
                fi
                ;;
        esac
    done
}

if [ "${WATCHDOG_LIB:-}" = "1" ]; then
    return 0 2>/dev/null || exit 0
fi

case ${1:-run} in
    run) cmd_run ;;
    status) cmd_status ;;
    stop) cmd_stop ;;
    -h|--help|help)
        sed -n '2,45p' "$0" | sed 's/^# \{0,1\}//'
        ;;
    *)
        echo "usage: $0 [run|status|stop]" >&2
        exit 2
        ;;
esac
