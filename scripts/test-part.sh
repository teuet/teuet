#!/bin/sh
# Run one part of the tests: test-part.sh <part>/<parts> [go test flags], for example 2/4 -race.
#
# Every <parts>-th name of `go test -list`, sorted, belongs to a part, so a new package or
# test lands in exactly one without a list to maintain. A name that two packages share counts
# once: both run in the same part. Before it runs, each part checks that the listed packages
# are those of `go list` and that all parts together are the listed tests, each once.
set -eu
part=${1%%/*}
parts=${1#*/}
[ "$1" = "$part/$parts" ] && [ "$part" -ge 1 ] && [ "$part" -le "$parts" ] || {
	echo "usage: $0 <part>/<parts> [go test flags]" >&2
	exit 2
}
shift
go=${GO:-go}

list=$("$go" test "$@" -list . ./...) || { printf '%s\n' "$list" >&2; exit 1; }
packages=$("$go" list ./... | sort)
listed=$(printf '%s\n' "$list" | awk '$1 == "ok" || $1 == "?" { print $2 }' | sort)
[ "$listed" = "$packages" ] || { echo "the listed packages are not those of go list ./..." >&2; exit 1; }

names=$(printf '%s\n' "$list" | grep -E '^(Test|Fuzz|Example)' | sort -u)
names_of() { printf '%s\n' "$names" | awk -v i="$1" -v n="$parts" 'NR % n == i % n'; }
together=$(for i in $(seq "$parts"); do names_of "$i"; done | sort)
[ "$together" = "$names" ] || { echo "the $parts parts together are not the listed tests" >&2; exit 1; }

mine=$(names_of "$part")
[ -n "$mine" ] || { echo "part $part of $parts is empty" >&2; exit 1; }
echo "part $part of $parts: $(printf '%s\n' "$mine" | wc -l) of $(printf '%s\n' "$names" | wc -l) test names"
exec "$go" test "$@" -run "^($(printf '%s\n' "$mine" | paste -sd '|' -))\$" ./...
