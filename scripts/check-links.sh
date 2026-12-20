#!/usr/bin/env bash
# Memeriksa semua tautan relatif di berkas markdown menunjuk file yang ada.
# Direferensikan CI (job docs). Repo tidak mempublikasikan docs/ saat ini;
# tautan ke docs/ dilewati (sumber dokumentasi berada luar repo publik).
set -u
fail=0
while IFS= read -r -d '' f; do
  dir=$(dirname "$f")
  # tautan markdown, hanya path relatif
  while IFS= read -r link; do
    case "$link" in
      http://*|https://*|mailto:*|*://*) continue ;;
      docs/*) continue ;;
    esac
    if [ ! -e "$dir/$link" ]; then
      echo "tautan putus: $f -> $link" >&2
      fail=1
    fi
  done < <(grep -oE '\]\([^)#]+' "$f" 2>/dev/null | sed -E 's/^\]\(//')
done < <(find . -name '*.md' -not -path './docs/*' -print0)
if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "semua tautan relatif valid"
exit 0

