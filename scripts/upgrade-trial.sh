#!/bin/bash
# upgrade-trial.sh <commit> <ledger file>... : serve one copy of each ledger with <commit> and print before/after summary.
set -eu
[ "$#" -ge 2 ] || { echo "usage: $0 <commit> <ledger file>..." >&2; exit 2; }
S=$(git -C "$(dirname "$0")/.." rev-parse --show-toplevel)
C=$(git -C "$S" rev-parse "$1^{commit}") || exit 1
shift
for L in "$@"; do
  [ -r "$L" ] || { echo "unreadable ledger: $L" >&2; exit 1; }
done
R=$(mktemp -d "${TMPDIR:-/tmp}/upgrade-trial.XXXXXX")
cleanup() {
  trap - EXIT INT TERM HUP
  for f in "$R"/*/pid; do [ -f "$f" ] && kill "$(cat "$f")" 2>/dev/null || true; done
  for p in $(jobs -p); do kill "$p" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$R"
}
trap cleanup EXIT INT TERM HUP
mkdir -m 700 "$R/src"
git -C "$S" archive "$C" | tar -x -C "$R/src"
(cd "$R/src" && CGO_ENABLED=0 "${GO:-go}" build -trimpath -buildvcs=false -o "$R/teuet" ./cmd/teuet) || exit 1
snap() {
  python3 - "$1" "$2" <<'PY'
import json, sqlite3, sys
c = sqlite3.connect(f'file:{sys.argv[1]}?mode=ro', uri=True)
q = lambda s: c.execute(s).fetchall()
t = [r[0] for r in q("select name from sqlite_master where type='table' and name not like 'sqlite_%'")]
d = dict(
    integrity=q('pragma quick_check')[0][0],
    fk=len(q('pragma foreign_key_check')),
    version=q('select max(version) from schema_migrations')[0][0],
    states=dict(q('select state,count(*) from dossiers group by 1')),
    rows={x: q(f'select count(*) from "{x}"')[0][0] for x in t},
)
with open(sys.argv[2], 'w') as f: json.dump(d, f)
PY
}
one() {
  D="$R/$1" L="$2"
  mkdir -m 700 "$D" "$D/h"
  E="env -i PATH=/usr/bin:/bin HOME=$D/h TMPDIR=$R"
  N="$E $R/teuet --home $D/home"
  $N init --owner alice >/dev/null 2>&1
  rm -f "$D/home"/ledger.sqlite*
  (umask 077; python3 - "$L" "$D/home/ledger.sqlite" <<'PY'
from contextlib import closing
from pathlib import Path
import sqlite3, sys

source = Path(sys.argv[1]).absolute().as_uri() + '?mode=ro'
with closing(sqlite3.connect(source, uri=True)) as original:
    with closing(sqlite3.connect(sys.argv[2])) as copy:
        original.backup(copy)
PY
  )
  snap "$D/home/ledger.sqlite" "$D/before.json"
  $N serve --listen 127.0.0.1:0 >"$D/log" 2>&1 &
  p=$!
  echo "$p" >"$D/pid"
  for _ in $(seq 100); do
    grep -q 'listening on ' "$D/log" 2>/dev/null && break
    kill -0 "$p" 2>/dev/null || break
    sleep 0.3
  done
  sleep "${HOLD:-2}"
  kill "$p" 2>/dev/null || true
  wait "$p" 2>/dev/null || true
  rm -f "$D/pid"
  snap "$D/home/ledger.sqlite" "$D/after.json"
  python3 - "$D" "$(basename "$L")" <<'PY'
import json, sys
D, name = sys.argv[1:]
b, a = (json.load(open(f'{D}/{x}.json')) for x in ('before', 'after'))
print(f"== {name}: {b['integrity']} -> {a['integrity']}, foreign keys {b['fk']} -> {a['fk']}, schema {b['version']} -> {a['version']}")
print('  items', b['states'], '->', a['states'])
less = [(t, v, a['rows'].get(t)) for t, v in b['rows'].items() if a['rows'].get(t, -1) < v]
print('  tables with fewer rows:', less or 'none')
print('  rows in all', sum(b['rows'].values()), '->', sum(a['rows'].values()))
PY
  grep -iE 'panic|error' "$D/log" | head -3 | cut -c1-250 || true
}
i=0
for L in "$@"; do
  i=$((i + 1))
  one "$i" "$L"
done
echo "commit $C"
