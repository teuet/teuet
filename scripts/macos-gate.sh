#!/bin/sh
# Find a push run: macos-gate.sh find <owner/repo> <workflow> <commit>
# Check its native jobs: macos-gate.sh <owner/repo> <run id> [job prefix] [platform] [job count]
#
# Each job must pass or have GitHub's own annotation confirming that no runner was available.
set -eu
if [ "$1" = find ]; then
	runs=$(gh api "repos/$2/actions/workflows/$3/runs?event=push&head_sha=$4")
	printf '%s' "$runs" | jq -er --arg sha "$4" '
		[.workflow_runs[] | select(.event == "push" and .head_sha == $sha)]
		| (map(select(.head_branch == "main"))[0] // .[0]).id // ""
	'
	exit
fi

prefix=${3:-macos / }
platform=${4:-macOS}
count=${5:-1}
is() { printf '%s' "$1" | jq -e "$2" >/dev/null; }

# A matrix can still be forming. Stop as soon as the native jobs finish,
# even if unrelated CI jobs are still running.
run="repos/$1/actions/runs/$2"
while :; do
	status=$(gh api "$run" --jq .status)
	jobs=$(gh api "$run/jobs?per_page=100")
	native=$(printf '%s' "$jobs" | jq -c --arg prefix "$prefix" '
		[.jobs[] | select(.name | startswith($prefix))]
	')
	if is "$native" "length == $count and all(.[]; .conclusion != null)"; then
		break
	fi
	# The release itself is still running, but its fallback jobs have already ended.
	if [ "$status" = completed ] || [ "$2" = "${GITHUB_RUN_ID:-}" ]; then
		echo "::error::Expected $count finished native $platform job(s). Publication blocked."
		exit 1
	fi
	sleep 10
done

native=$(printf '%s' "$native" | jq -c '.[]')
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
