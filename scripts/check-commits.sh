#!/usr/bin/env bash
# Validasi Conventional Commits + Signed-off-by untuk rentang commit.
# Pemakaian: check-commits.sh origin/main..HEAD
set -euo pipefail
range=${1:-HEAD}
pattern='^(feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert)(\([a-z0-9_/-]+\))?!?: .+'
fail=0
while IFS= read -r line; do
  sha=${line%% *}
  # merge commit dari GitHub (PR merge) bukan karya penulis; lewati.
  if [ -n "$(git rev-parse "$sha^2" 2>/dev/null)" ]; then
    continue
  fi
  subject=$(git log -1 --format=%s "$sha")
  if ! echo "$subject" | grep -qE "$pattern"; then
    echo "commit $sha: subjek tidak konvensional: $subject" >&2
    fail=1
  fi
  if ! git log -1 --format='%(trailers:key=Signed-off-by)' "$sha" | grep -q '<'; then
    echo "commit $sha: tanpa Signed-off-by" >&2
    fail=1
  fi
done < <(git log --format='%H' $range)
if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "semua commit pada $range valid"
