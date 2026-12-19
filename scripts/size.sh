#!/bin/sh
# Report production (non-test) Go lines per package, grouped by role.
# This is an observation, not a quota (AGENTS.md prime directive): growth must be
# explainable, and simpler shapes win regardless of any number.
#
# Groups follow SPEC §1.1, §4.9, §12.2 and §15:
#   kernel     L0, the single writer
#   data plane code that runs on nodes or outside the kernel (node agent, merge queue)
#   plugins    out-of-process adapter host and adapters
#   cli        operator surface
set -eu
kernel=0
data=0
plugin=0
cli=0
for d in $(find internal cmd plugins -name '*.go' ! -name '*_test.go' -exec dirname {} \; | sort -u); do
	n=$(find "$d" -maxdepth 1 -name '*.go' ! -name '*_test.go' -exec cat {} + | wc -l)
	t=$(find "$d" -maxdepth 1 -name '*_test.go' -exec cat {} + | wc -l)
	case "$d" in
	internal/cli* | cmd/* | internal/webui*) g=cli; cli=$((cli + n)) ;;
	internal/plugin* | plugins/*) g=plugins; plugin=$((plugin + n)) ;;
	internal/nodeagent* | internal/merge* | internal/cas*) g="data plane"; data=$((data + n)) ;;
	*) g=kernel; kernel=$((kernel + n)) ;;
	esac
	printf '%-28s %-10s %6d  (tests %d)\n' "$d" "$g" "$n" "$t"
done
printf '\n%-28s %6d\n%-28s %6d\n%-28s %6d\n%-28s %6d\n%-28s %6d\n' \
	"kernel (L0)" "$kernel" "data plane" "$data" "plugins" "$plugin" "cli" "$cli" \
	"total" $((kernel + data + plugin + cli))
