#!/bin/sh
# Decide whether the macOS job of a release run allows publishing: macos-gate.sh <owner/repo> <run id>
#
# Exit 0 if it passed, or, with a warning, if GitHub had no machine for it. Everything else holds
# the release. A job that a person cancelled in the queue also has no runner and no steps, so
# only GitHub's own message on the job tells that no machine was found.
set -eu
jobs=$(gh api "repos/$1/actions/runs/$2/jobs")
job=$(printf '%s' "$jobs" | jq -ec '[.jobs[] | select(.name | startswith("macos / "))] | if length == 1 then .[0] else empty end') || {
	echo "::error::The run does not have exactly one macOS job; nothing is published."
	exit 1
}
is() { printf '%s' "$1" | jq -e "$2" >/dev/null; }

if is "$job" '.conclusion == "success"'; then
	echo "The macOS test passed."
	exit 0
fi
if is "$job" '.conclusion == "cancelled" and (.runner_id // 0) == 0 and .steps == []'; then
	notes=$(gh api "repos/$1/check-runs/$(printf '%s' "$job" | jq .id)/annotations")
	if is "$notes" 'any(.[]; .message | startswith("The job was not acquired by Runner"))'; then
		echo "::warning title=macOS was not checked::GitHub had no macOS machine for the test; the release is published without it."
		exit 0
	fi
fi
echo "::error::The macOS job ended as $(printf '%s' "$job" | jq -r .conclusion); nothing is published."
exit 1
