#!/usr/bin/env bash
# agent-pass.sh -- run one coding-agent pass and verify it actually
# changed files when edits were expected.
#
# Why: an agent pass driven through the gateway once emitted its fix
# as chat text without applying it; the pass looked successful and
# had to be relaunched by hand. This wrapper lives in the driving
# tooling layer only -- it never manipulates agent internals. It
# snapshots the worktree (git status + content hashes of changed and
# untracked files, or a plain file manifest outside git), runs the
# pass, and compares. If nothing changed and changes were expected,
# it relaunches ONCE with an explicit "apply, do not just describe"
# instruction appended to the prompt. A second talk-only pass fails
# loudly (exit 3) instead of pretending success.
#
# Usage:
#   agent-pass.sh [--expect-changes|--no-expect-changes] \
#       --dir DIR --prompt-file FILE -- CMD [ARGS...]
#
# The prompt file path is exported as $AGENT_PASS_PROMPT_FILE for CMD
# (e.g. a claude-code invocation reading it). On relaunch the prompt
# file is NOT modified; a copy with the apply instruction appended
# is passed via the same variable.
#
# Exit codes: 0 = pass ok (changed, or no changes expected),
#             3 = talk-only twice, other = CMD's own failure.
set -u

EXPECT=1
DIR="."
PROMPT_FILE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --expect-changes) EXPECT=1; shift ;;
    --no-expect-changes) EXPECT=0; shift ;;
    --dir) DIR="$2"; shift 2 ;;
    --prompt-file) PROMPT_FILE="$2"; shift 2 ;;
    --) shift; break ;;
    *) echo "agent-pass: unknown arg $1" >&2; exit 2 ;;
  esac
done
[ $# -ge 1 ] || { echo "usage: agent-pass.sh [--dir DIR] [--prompt-file FILE] -- CMD..." >&2; exit 2; }
cd "$DIR" || exit 2

# Snapshot: names + content hashes. Git worktrees use status so
# ignored build output does not count as an applied fix; plain
# directories fall back to a full manifest (excluding .git).
snapshot() {
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    git status --porcelain=v1 -uall 2>/dev/null | sort
    git diff HEAD --no-color 2>/dev/null | sha256sum
    git ls-files --others --exclude-standard -z 2>/dev/null |
      sort -z | xargs -0 -r sha256sum 2>/dev/null
  else
    find . -type f -not -path './.git/*' -print0 |
      sort -z | xargs -0 -r sha256sum 2>/dev/null
  fi
}

BEFORE="$(snapshot)"
if [ -n "$PROMPT_FILE" ]; then
  AGENT_PASS_PROMPT_FILE="$PROMPT_FILE" "$@"
else
  "$@"
fi
RC=$?
if [ "$RC" -ne 0 ]; then
  echo "agent-pass: pass failed (rc=$RC); not relaunching" >&2
  exit "$RC"
fi
AFTER="$(snapshot)"
if [ "$EXPECT" -eq 0 ] || [ "$BEFORE" != "$AFTER" ]; then
  echo "agent-pass: ok (files changed: $([ "$BEFORE" != "$AFTER" ] && echo yes || echo no))"
  exit 0
fi

echo "agent-pass: pass produced NO file changes; relaunching once with apply instruction" >&2
RELAUNCH_PROMPT=""
if [ -n "$PROMPT_FILE" ] && [ -f "$PROMPT_FILE" ]; then
  RELAUNCH_PROMPT="$(mktemp)"
  cat "$PROMPT_FILE" >"$RELAUNCH_PROMPT"
  cat >>"$RELAUNCH_PROMPT" <<'EOF'

IMPORTANT: the previous pass described the fix but did not apply it.
Apply the changes to the files now with your edit tools. Do not only
describe them in text. Verify with the test suite before finishing.
EOF
  AGENT_PASS_PROMPT_FILE="$RELAUNCH_PROMPT" "$@"
else
  AGENT_PASS_RELAUNCH=1 "$@"
fi
RC=$?
[ -n "$RELAUNCH_PROMPT" ] && rm -f "$RELAUNCH_PROMPT"
if [ "$RC" -ne 0 ]; then
  echo "agent-pass: relaunch failed (rc=$RC)" >&2
  exit "$RC"
fi
AFTER2="$(snapshot)"
if [ "$BEFORE" != "$AFTER2" ]; then
  echo "agent-pass: ok after relaunch (files changed)"
  exit 0
fi
echo "agent-pass: STILL no file changes after relaunch; treating as failure" >&2
exit 3
