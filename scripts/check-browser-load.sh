#!/bin/sh
# Run from the repository root on Linux with Chromium and taskset available.
set -eu

cpus=$(awk '/^Cpus_allowed_list:/ {
    n = split($2, ranges, ",")
    for (i = 1; i <= n; i++) {
        nends = split(ranges[i], ends, "-")
        last = nends == 2 ? ends[2] : ends[1]
        for (cpu = ends[1]; cpu <= last; cpu++) print cpu
    }
}' /proc/self/status)
[ -n "$cpus" ]

workers=
cleanup() {
    if [ -n "$workers" ]; then
        kill $workers 2>/dev/null || :
        wait $workers 2>/dev/null || :
    fi
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
for cpu in $cpus; do
    taskset -c "$cpu" yes >/dev/null &
    workers="$workers $!"
    taskset -c "$cpu" yes >/dev/null &
    workers="$workers $!"
done
printf 'Started %s CPU workers (two per available CPU)\n' "$(echo "$workers" | wc -w)"

TEUET_REQUIRE_BROWSER=1 "${GO:-go}" test -v -count=5 \
    -run '^(TestM3BrowserViewsAndLiveWrites|TestHeldReviewNamesVendor)$' \
    ./integration ./internal/webui
kill -0 $workers
