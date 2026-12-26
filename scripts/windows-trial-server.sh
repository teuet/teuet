#!/bin/sh
# Run from a source checkout on Linux or WSL with Go, Git and Python 3.
# Pass the hostname or IP that Windows uses to reach this machine.
set -eu
host=${1:-localhost}
case "$host" in ''|*[!a-zA-Z0-9.-]*) echo "Use a hostname or an IPv4 address." >&2; exit 2 ;; esac
cd "$(dirname "$0")/.."
root=$(mktemp -d)
pid=
cleanup() {
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || :; wait "$pid" 2>/dev/null || :; fi
    rm -rf "$root"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

CGO_ENABLED=0 go build -o "$root/teuet" ./cmd/teuet
export GIT_CONFIG_GLOBAL="$root/gitconfig" GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_DATE=2000-01-01T00:00:00Z GIT_COMMITTER_DATE=2000-01-01T00:00:00Z
git init -q --object-format=sha1 -b main "$root/repo"
git -C "$root/repo" config user.name "Trial Worker"
git -C "$root/repo" config user.email trial@example.invalid
git -C "$root/repo" commit -q --allow-empty -m "Trial base"
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("", 0)); print(s.getsockname()[1])')
server="http://$host:$port"
git -C "$root/repo" remote add origin "https://example.invalid/windows-trial/$port"

teuet() { "$root/teuet" --home "$root/home" "$@"; }
field() { python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"; }
teuet init --owner trial >/dev/null
teuet serve --listen "0.0.0.0:$port" --cas-url "$server" --interval 250ms >"$root/server.log" 2>&1 &
pid=$!
tries=0
until [ -S "$root/home/watch.sock" ]; do
    tries=$((tries + 1))
    if ! kill -0 "$pid" 2>/dev/null || [ "$tries" -ge 100 ]; then cat "$root/server.log" >&2; exit 1; fi
    sleep 0.1
done
repo=$(teuet --json repo add --path "$root/repo" | field id)
objective=$(teuet --json objective add --title "Windows trial" | field id)
kr=$(teuet --json kr add --objective "$objective" --title "Complete one item" | field id)
invite=$(teuet --json token mint --invite --member trial | field token)
printf '%s\n' "Run from the Windows source checkout (add -Codex for the second round):"
printf "  powershell -NoProfile -ExecutionPolicy Bypass -File scripts/windows-trial.ps1 -Server '%s' -Invitation '%s' -Repository '%s' -KeyResult '%s'\n" "$server" "$invite" "$repo" "$kr"
printf '%s\n' 'Keep this server running until the trial ends. Ctrl+C removes its temporary project.'
wait "$pid"
