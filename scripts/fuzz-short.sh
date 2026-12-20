#!/bin/sh
# Fuzz singkat semua target yang terdaftar (durasi per target = argumen 1, default 30s).
# Dipakai `make fuzz-short` dan job CI fuzz-short.
set -eu

DUR="${1:-30s}"
TARGETS=$(grep -rhoE '^func Fuzz[A-Za-z0-9_]+\(' --include='*_test.go' . \
  | sed 's/^func //; s/($//; s/(//' | sort -u)

[ -n "$TARGETS" ] || { echo "tidak ada target Fuzz"; exit 0; }

rc=0
for t in $TARGETS; do
  pkg=$(grep -rlE "^func $t\(" --include='*_test.go' . | head -1 | xargs dirname)
  echo "== fuzz $t ($pkg, $DUR)"
  go test "$pkg" -run "^$" -fuzz "^$t\$" -fuzztime "$DUR" || rc=1
done
exit $rc
