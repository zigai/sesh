#!/bin/sh
# Maintain the per-package test durations that test-shard.sh balances by.
#
#   usage: test-timings.sh record < go-test-output > timings.txt
#          test-timings.sh merge OLD NEW... > timings.txt
#
# record reads plain go test output and prints "package seconds" for every
# package that finished, passed or failed. merge combines timings files; a
# package keeps its value from the last file that has it.
set -eu

case ${1:?pass record or merge} in
    record)
        awk '($1 == "ok" || $1 == "FAIL") && $3 ~ /^[0-9.]+s$/ { sub(/s$/, "", $3); print $2, $3 }'
        ;;
    merge)
        shift
        for file in "$@"; do
            if [ -f "$file" ]; then cat "$file"; fi
        done | awk 'NF >= 2 { seconds[$1] = $2 } END { for (package in seconds) print package, seconds[package] }' | LC_ALL=C sort
        ;;
    *)
        echo "unknown command: $1" >&2
        exit 2
        ;;
esac
