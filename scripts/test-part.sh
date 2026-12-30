#!/bin/sh
# Run one part of go test ./..., for example test-part.sh 2/7 -race.
set -eu
wrapped=0
if [ "${1:-}" = --run ]; then
	shift
	wrapped=1
fi
spec=${1:-}
part=${spec%%/*}
parts=${spec#*/}
case "$part/$parts" in
	*[!0-9/]* | /* | */ | */*/*) part=0 ;;
esac
if [ "$spec" != "$part/$parts" ] || [ "$part" -lt 1 ] || [ "$part" -gt "$parts" ]; then
	echo "usage: $0 <part>/<parts> [go test flags]" >&2
	exit 2
fi
shift

if [ "$wrapped" = 0 ]; then
	# Go invokes the wrapper in each package directory. Listing and running the same
	# binary avoids a separate build and lets testing start as soon as a package links.
	TEUET_TEST_PART_SCRIPT=$(cd "$(dirname "$0")" && pwd)/$(basename "$0")
	export TEUET_TEST_PART_SCRIPT
	runner="sh -c 'exec sh \"\$TEUET_TEST_PART_SCRIPT\" --run \"\$@\"' sh $spec"
	exec "${GO:-go}" test -count=1 -exec "$runner" "$@" ./...
fi

binary=$1
shift
list=$("$binary" -test.list=.) || { printf '%s\n' "$list" >&2; exit 1; }
# Keep the binary's order, which spreads tests from each source file across parts.
names=$(printf '%s\n' "$list" | awk '/^(Test|Fuzz|Example)[^[:space:]]*$/')
names_of() { printf '%s\n' "$names" | awk -v i="$1" -v n="$parts" 'NF && NR % n == i % n'; }
together=$(for i in $(seq "$parts"); do names_of "$i"; done | LC_ALL=C sort)
expected=$(printf '%s\n' "$names" | LC_ALL=C sort -u)
[ "$together" = "$expected" ] || { echo "${binary##*/}: parts do not cover each listed test exactly once" >&2; exit 1; }

# A small package may have no tests in this part. Still execute its TestMain.
mine=$(names_of "$part")
pattern=$(printf '%s\n' "$mine" | paste -sd '|' -)
exec "$binary" "$@" "-test.run=^($pattern)\$"
