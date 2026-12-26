#!/bin/sh
# Check native release jobs: macos-gate.sh <owner/repo> <run id> [job prefix] [platform] [job count]
#
# Each job must pass or have GitHub's own annotation confirming that no runner was available.
set -eu
prefix=${3:-macos / }
platform=${4:-macOS}
count=${5:-1}
jobs=$(gh api "repos/$1/actions/runs/$2/jobs")
native=$(printf '%s' "$jobs" | jq -ec --arg prefix "$prefix" --argjson count "$count" '
	[.jobs[] | select(.name | startswith($prefix))] | select(length == $count) | .[]
') || {
	echo "::error::Expected $count native $platform job(s). Publication blocked."
	exit 1
}
is() { printf '%s' "$1" | jq -e "$2" >/dev/null; }

while IFS= read -r job; do
	name=$(printf '%s' "$job" | jq -r .name)
	if is "$job" '.conclusion == "success"'; then
		echo "$name passed."
		continue
	fi
	if is "$job" '.conclusion == "cancelled" and (.runner_id // 0) == 0 and .steps == []'; then
		notes=$(gh api "repos/$1/check-runs/$(printf '%s' "$job" | jq .id)/annotations")
		if is "$notes" 'any(.[]; .message | startswith("The job was not acquired by Runner"))'; then
			echo "::warning title=$platform was not checked::GitHub had no runner for $name."
			continue
		fi
	fi
	echo "::error::$name ended as $(printf '%s' "$job" | jq -r .conclusion). Publication blocked."
	exit 1
done <<JOBS
$native
JOBS
