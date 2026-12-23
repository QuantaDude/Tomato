#!/bin/sh
# Fails if any run of consecutive line comments (//, -- or #) is longer than 3 lines.
set -eu
MAX=3
ROOT=${1:-.}
# mktemp instead of a fixed path: a crashed earlier run must not fail this one
FAILFILE=$(mktemp) || exit 1
trap 'rm -f "$FAILFILE"' EXIT
find "$ROOT" -type f \( -name '*.go' -o -name '*.sql' -o -name '*.sh' \) \
  -not -path '*/.git/*' -not -path '*/vendor/*' -print | while read -r f; do
  awk -v max="$MAX" -v file="$f" '
    /^[ \t]*(\/\/|--|#)/ && !/^#!/ { run++; if (run == max + 1) { printf "%s:%d: comment block longer than %d lines\n", file, NR - max, max; bad = 1 } next }
    { run = 0 }
    END { exit bad }' "$f" || echo "FAIL" >> "$FAILFILE"
done
if [ -s "$FAILFILE" ]; then exit 1; fi
