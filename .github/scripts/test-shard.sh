#!/bin/sh
# Print the packages assigned to one shard of the test matrix.
#
#   usage: test-shard.sh TIMINGS INDEX COUNT < packages.txt
#
# TIMINGS holds "package seconds" lines from test-timings.sh; a missing file
# gives every package the same weight. INDEX is 1-based. Packages are assigned
# longest first to the least loaded shard.
set -eu

timings=${1:?pass the timings file}
index=${2:?pass the 1-based shard index}
count=${3:?pass the shard count}
[ -f "$timings" ] || timings=/dev/null

awk -v timings="$timings" '
    BEGIN {
        while ((getline line < timings) > 0) {
            if (split(line, field) >= 2) { weight[field[1]] = field[2] }
        }
    }
    {
        package = $1
        seconds = ($1 in weight) ? weight[$1] : 60
        print seconds, package
    }
' | LC_ALL=C sort -rn | awk -v want="$index" -v shards="$count" '
    {
        seconds = $1
        package = $2
        target = 1
        for (shard = 2; shard <= shards; shard++) {
            if (load[shard] < load[target]) { target = shard }
        }
        load[target] += seconds
        if (target == want) { print package }
    }
'
