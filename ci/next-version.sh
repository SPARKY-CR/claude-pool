#!/usr/bin/env bash
# Print the next release version: highest existing vX.Y.Z tag with
# patch incremented (v1.1.0 -> v1.1.1). No tags yet -> v0.1.0.
# Tags come from arguments when given (tests), else from git.
set -euo pipefail

if [ "$#" -gt 0 ]; then
  tags="$*"
else
  tags="$(git tag --list 'v*' 2>/dev/null || true)"
fi

best_major=0 best_minor=0 best_patch=0 found=0
for tag in $tags; do
  if [[ "$tag" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
    major=$((10#${BASH_REMATCH[1]}))
    minor=$((10#${BASH_REMATCH[2]}))
    patch=$((10#${BASH_REMATCH[3]}))
    if [ "$found" -eq 0 ] ||
       [ "$major" -gt "$best_major" ] ||
       { [ "$major" -eq "$best_major" ] && [ "$minor" -gt "$best_minor" ]; } ||
       { [ "$major" -eq "$best_major" ] && [ "$minor" -eq "$best_minor" ] && [ "$patch" -gt "$best_patch" ]; }; then
      best_major=$major best_minor=$minor best_patch=$patch found=1
    fi
  fi
done

if [ "$found" -eq 0 ]; then
  echo "v0.1.0"
else
  echo "v${best_major}.${best_minor}.$((best_patch + 1))"
fi
