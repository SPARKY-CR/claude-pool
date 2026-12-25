#!/usr/bin/env bash
# Tests for agent-pass.sh: happy path + adversarial (talk-only pass,
# talk-only twice, failing pass, no-changes-expected, prompt intact).
set -u
HERE="$(cd "$(dirname "$0")" && pwd)"
PASS="$HERE/agent-pass.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
fails=0
check() { # name expected_rc actual_rc
  if [ "$2" = "$3" ]; then echo "ok: $1"; else
    echo "FAIL: $1 (want rc=$2 got rc=$3)"; fails=$((fails + 1)); fi
}

mk() { mkdir -p "$TMP/$1"; cd "$TMP/$1" && git init -q . &&
  echo base >f.txt && git add . &&
  git -c user.email=t@t -c user.name=t commit -qm base; }

# 1. happy: pass edits a file -> ok, single run
mk happy; echo prompt >"$TMP/p1"
bash "$PASS" --dir "$TMP/happy" --prompt-file "$TMP/p1" -- \
  bash -c 'echo fixed >> f.txt' >/dev/null 2>&1; check "edit first pass" 0 $?

# 2. adversarial: talk-only, then applies on relaunch -> ok
mk talk; echo prompt >"$TMP/p2"
bash "$PASS" --dir "$TMP/talk" --prompt-file "$TMP/p2" -- \
  bash -c 'if grep -q "did not apply" "$AGENT_PASS_PROMPT_FILE"; then echo fixed >> f.txt; else echo "here is the fix..."; fi' \
  >/dev/null 2>&1; check "talk then apply" 0 $?
grep -q "did not apply" "$TMP/p2" && { echo "FAIL: prompt file mutated"; fails=$((fails+1)); } \
  || echo "ok: prompt file intact"

# 3. adversarial: talk-only twice -> loud failure rc=3
mk talk2
bash "$PASS" --dir "$TMP/talk2" -- bash -c 'echo only words' \
  >/dev/null 2>&1; check "talk twice fails" 3 $?

# 4. failing pass is not relaunched, rc passes through
mk fail
bash "$PASS" --dir "$TMP/fail" -- bash -c 'exit 7' \
  >/dev/null 2>&1; check "failure passthrough" 7 $?

# 5. no changes expected: talk-only is fine
mk review
bash "$PASS" --no-expect-changes --dir "$TMP/review" -- \
  bash -c 'echo review only' >/dev/null 2>&1; check "review pass" 0 $?

# 6. untracked new file counts as applied
mk newfile
bash "$PASS" --dir "$TMP/newfile" -- bash -c 'echo x > new.txt' \
  >/dev/null 2>&1; check "new file counts" 0 $?

# 7. edit then revert to identical content = talk-only
mk revert
bash "$PASS" --dir "$TMP/revert" -- \
  bash -c 'echo tmp >> f.txt; git checkout -q -- f.txt' \
  >/dev/null 2>&1; check "reverted edit fails" 3 $?

[ "$fails" -eq 0 ] && echo "ALL PASS" || echo "$fails FAILURES"
exit "$fails"
