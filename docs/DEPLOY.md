# Deployment

teuet is one static Go binary. The same binary is the L0 server, the node
agent, and the CLI. This guide covers three deployments, smallest first, and
the security model for exposing a shared server to remote collaborators.

Placeholders below — `L0_HOST`, `fleet.example.com`, `REPO_ID`, `NODE_ID` —
are yours to fill in.

## Build

```sh
CGO_ENABLED=0 go build -o teuet ./cmd/teuet
# runtime adapters (one per CLI agent you use): claude, codex, grok, agy, fake
CGO_ENABLED=0 go build -o teuet-runtime-claude ./plugins/runtime/claude
```

The binary is static (pure-Go SQLite, no cgo), so it cross-compiles cleanly
(`GOOS=linux GOARCH=arm64 …`) and drops into a `scratch`/distroless/alpine
container with nothing else.

## 1. Solo, local

One machine, one ledger, no server to expose.

```sh
teuet init --owner me
teuet watch &                      # L0 + git observer on a local SQLite ledger
teuet repo add --path .
teuet objective add --title "…"; teuet kr add --objective <OBJ_ID> --title "…"
teuet do --detach --kr <KR_ID> --goal "…"
```

A node with a real runtime runs on the same machine; see the README quickstart
and "Try it without a real model".

## 2. Team, single-host

One L0 server, several nodes dialing in over HTTP. Still one process with a
SQLite ledger: no other service has to run. Postgres (`--pg DSN` or `TEUET_PG`)
is optional; it adds a standby server and read replicas. Add it when you want
a standby, not before, and give it an empty database, or move your ledger there
([§2.1](#21-moving-a-sqlite-ledger-to-postgres)). A Postgres ledger of an older
version is not converted. What several servers must share is in
[SPEC §11.1](SPEC.md#111-topologies).

```sh
teuet init --owner bob
teuet serve --listen 0.0.0.0:8080 --interval 5s --cas-url https://fleet.example.com
# In another terminal:
teuet --json repo add --path /path/to/a/checkout   # save the full id for repo_roots
teuet token mint --invite --member alice           # single-use join invite
```

Each contributor joins and runs a node (see §4).

### 2.1 Moving a SQLite ledger to Postgres

1. Start the server of this version once on the SQLite ledger, so that its schema
   is the present one, and stop it. Create an empty Postgres database.
2. Set `TEUET_PG` to its DSN and run `teuet --home DIR ledger move`, where
   DIR is the home of the server.
   It only reads the SQLite ledger, compares every table at the end and fails if one
   differs (`--json` lists them all). If it breaks off, drop the database and start
   again in a new one. `teuet --home DIR ledger compare` repeats the comparison; run it before
   the server starts, since the two ledgers differ from then on.
3. Start the server with the same home and `--pg` or `TEUET_PG`. Nodes, tokens and
   artifacts stay as they are.

**The way back.** Stop the server and start it without `--pg` and `TEUET_PG`: the
SQLite ledger is as it was before the move. What happened on Postgres since then is
not in it, and nothing brings it back. Never run a server on both.

## 3. Team, distributed (a shared server + remote collaborators)

The shared L0 belongs on a **neutral host**, never on a contributor's personal
machine: a teammate's node must reach the server, and you do not want outsiders
reaching into your home or workstation. Everyone — including you — runs a
pull-only node that dials **out** to the neutral server.

### 3.1 The L0 container

Run the server as a single container, bound to localhost, with a volume for the
ledger:

```sh
# Dockerfile: FROM alpine
#   RUN adduser -D -h /data -u 10001 teuet   # alpine ships no "nonroot" user; create one
#   RUN apk add --no-cache git               # only if the L0 registers/observes a local repo
#   COPY teuet /usr/local/bin/teuet
#   USER teuet
#   ENV TEUET_HOME=/data
#   ENTRYPOINT ["/bin/sh", "-c", "teuet init --owner me && exec teuet \"$@\"", "--"]
#
# `teuet init` is idempotent for the same owner, so running it on every container
# start is safe and is what turns an empty volume into an initialized ledger — without
# it `serve` exits with "ledger is not initialized" and the container restart-loops.
# A fresh named volume is root-owned; chown it to the "teuet" user above once before
# the first run: `docker run --rm -v teuet-data:/data alpine chown -R 10001:10001 /data`.
docker run -d --name teuet-l0 --restart unless-stopped \
  -v teuet-data:/data -p 127.0.0.1:8080:8080 \
  teuet-l0 serve --listen 0.0.0.0:8080 --interval 5s \
  --cas-url https://fleet.example.com
```

Nothing else shares its volume, so a compromise of the container cannot reach
anything else on the host.

**Set `--cas-url` for remote nodes.** By default artifacts live in the `cas`
directory of the L0 home (here on the `teuet-data` volume). A node uploads its run artifacts
to the server through a short-lived signed URL that the L0 mints. Without
`--cas-url`, that URL defaults to the `--listen` address, which a remote node
cannot reach, so every run fails at receipt upload with `presigned CAS PUT request failed`. Set
it to the **public** base URL the nodes dial (the same host as below); the CAS
path lives under `/api`, so it rides the same bypass and is authenticated by the
URL's own signature, not an edge session.

#### Artifacts in S3

When artifacts outgrow one disk, keep them in a bucket of an S3-compatible store.
Give the bucket in `--cas-url` in place of the server's address:

```sh
export AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=…
teuet serve --listen 0.0.0.0:8080 --cas-url s3://team-artifacts/teuet \
  --s3-endpoint https://s3.eu-west-1.amazonaws.com --s3-region eu-west-1
```

- `--s3-endpoint` is required. `--s3-region` defaults to `us-east-1`. Add
  `--s3-path-style` for a store that does not serve buckets as host names.
- The credentials need to read, write and delete objects under the prefix. They
  stay on the server; `--s3-access-key-id` and `--s3-secret-access-key` override
  the environment, but other users of the host can see them in the process list.
- Nodes upload straight to the store through short-lived signed URLs, so every
  node must reach the endpoint. They read through the server's API.
- Invitation links minted on the server name its `--listen` address. Mint them
  with `teuet --server https://fleet.example.com --token-file FILE token mint --invite …`
  to name the public address.
- Existing artifacts are not moved. Before switching a server that has some,
  copy the files of its `cas` directory to the prefix under the same names.

### 3.2 Exposing it without a bypassable origin

Put a reverse proxy or an outbound tunnel in front; do **not** open the L0 port
to the internet directly (a public origin can be hit directly, bypassing any
edge auth). An outbound tunnel (e.g. cloudflared) is ideal: the host opens no
inbound port at all.

```
contributor node ─┐
                  ├─ https://fleet.example.com ─ (edge) ─ tunnel ─ 127.0.0.1:8080 (teuet-l0)
your node ────────┘
```

### 3.3 Two auth layers, two jobs

Keep the perimeter and the identity separate:

- **Edge identity gate = the door.** Front the **human UI** (`/`) with an
  identity-aware proxy (OAuth / email OTP / SSO) whose allow-list is a
  **dedicated policy for this server only**, so a contributor you add here
  cannot reach your other internal apps.
- **teuet token = the identity.** The **machine paths** (`/api`, `/node`,
  `/healthz`) cannot do an interactive login, so put them on an edge **bypass**
  and let teuet's own tokens authenticate them. teuet decides *who* each caller
  is and *what* they may do from the member/node token minted at `join` — not
  from the edge identity. This keeps one identity system across the UI, the
  CLI, and nodes, and keeps teuet working identically on a LAN with no edge gate
  at all.

The human UI therefore asks for a teuet human token *after* the edge login
(`teuet token mint --kind human --member me`); that token becomes a session
cookie.

## 4. Onboard a node (you or a teammate)

On the server, mint an invitation with `teuet token mint --invite --member alice`.
Use [the setup guide](SETUP.md) on the contributor's machine. To run a node in
the foreground for maintenance or under your own supervisor, use
`teuet join --no-service` followed by `teuet node run`.

The explicit form supports a token file, runtime adapters and repository mappings.

```sh
teuet join https://fleet.example.com --token-file invite.token --member alice --no-service \
  --repo REPO_ID=/path/to/checkout --runtime claude=teuet-runtime-claude
```

For a second profile of an existing member, join with a separate `--home` using
that member's own `human.token` from the first join (see
[Joined credentials](#joined-credentials)); invitations are only for new members.
Use that same `--home` with `teuet node run`, `teuet node doctor` and
`teuet node service install|status|uninstall`.

```sh
teuet --home /path/to/second-home join https://fleet.example.com \
  --token-file /path/to/human.token --member alice --no-service
```

Before (or instead of) `node run`, `teuet node doctor --node NODE_ID` checks
this machine's own environment — `node.json`, PATH tools, a short-enough
TMPDIR, each checkout in `repo_roots`, and server reachability — and reports what will break
without taking any work; `node run` logs the same checks as warnings on
startup but never blocks on them.

`node run` qualifies every adapter in `node.json` before taking work, and starts
as long as at least one qualifies; each runtime that fails (a wedged CLI, a
vendor quota exhaustion, a failed live credential probe) is logged with its
reason and reported as a failed probe for its pool, opening that pool's
circuit for quota or credential failures just as a later live probe failure
would, and leaving it out of the runtimes the node heartbeats and can lease
work for. If runtimes are declared and none qualify, the node exits non-zero. Failed runtimes are retried in the background — at the pool's circuit
retry time when one is known, otherwise every ten minutes with backoff, and
never more than two hours apart — and
rejoin the live set on their next successful qualification, which the
following heartbeat then reports.

Vendor API keys stay on the node, available through the vendor CLI or
brokered into the worker's environment; they are **never** sent to or stored on the server (K5). A node is
pull-only: it reaches out, leases work, and never accepts inbound connections.

To add a repository to a node that already exists, register it with
`teuet repo add` and add its ID to `repo_roots` in `node.json`. The running node
applies the change on its next heartbeat.

### Windows 11 worker

Install [Git for Windows](https://gitforwindows.org/) and an authenticated
agent CLI such as Codex. From Windows PowerShell 5.1 or PowerShell 7, run

```powershell
& ([scriptblock]::Create((Invoke-RestMethod -UseBasicParsing 'https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.ps1')))
```

In your Windows checkout, run `teuet join --no-service`, paste the server's
invitation, then run `teuet node service install` and
`teuet node service status`.
The server and the tmux-hosted supervisor do not run on Windows, and the
native worker does not run on Windows 10.

### One Windows 11 machine with WSL

Run the server and [hosted supervisor](L3.md#hosted) in WSL 2 with localhost
forwarding enabled. The native worker uses its own checkout on the Windows
disk. Use a drive path such as `C:\…` in Windows. Never use `\\wsl$` as
a working directory. Install the Windows worker as above.

Without a public remote, put a bare repository on the Windows disk and
register its `main` as the shared target. In WSL, substitute your existing
Linux checkout for `~/src/project`. Its `main` must already have a commit.

```sh
cd ~/src/project
windows_profile=$(cd /mnt/c && cmd.exe /d /c 'echo %USERPROFILE%' | tr -d '\r')
shared="$(wslpath -u "$windows_profile")/teuet-local/project.git"
git init --bare --initial-branch=main "$shared"
git config --local "url.$shared.insteadOf" file:///teuet-shared/project.git
git push file:///teuet-shared/project.git main
server_home="$HOME/.teuet-wsl-server"
teuet --home "$server_home" init --owner owner
teuet --home "$server_home" serve --listen 127.0.0.1:8080 --interval 5s
```

In another WSL terminal, register the checkout and mint the worker invite.
Copy the full repository ID from the JSON and the entire invitation link.

```sh
cd ~/src/project
server_home="$HOME/.teuet-wsl-server"
teuet --home "$server_home" --json repo add --path "$PWD" --target 'main:git=file:///teuet-shared/project.git#main'
teuet --home "$server_home" token mint --invite --member alice
```

In native PowerShell, clone the bare repository and map the same target URL
to its Windows path. Replace `REPO_ID` with the ID printed above and paste
the invitation when prompted. Its loopback address reaches the WSL server
through Windows localhost forwarding.

```powershell
$Shared = (Join-Path $env:USERPROFILE 'teuet-local\project.git').Replace('\', '/')
$Checkout = Join-Path $env:USERPROFILE 'teuet-local\project'
$NodeHome = Join-Path $env:USERPROFILE '.teuet-windows-node'
git clone $Shared $Checkout
Set-Location -LiteralPath $Checkout
git config --local "url.$Shared.insteadOf" 'file:///teuet-shared/project.git'
git ls-remote 'file:///teuet-shared/project.git' refs/heads/main
teuet --home $NodeHome join --no-service --repo "REPO_ID=$Checkout"
teuet --home $NodeHome node service install
teuet --home $NodeHome node service status
```

The repository-local Git rewrites let both checkouts fetch and push the
same registered branch from their own worktrees.

For the supervisor, install tmux and Python 3 and sign in to its agent CLI
inside WSL. Join a separate WSL home as the same member using the human token
from the directory recorded in the Windows profile's `remote.json`.

```sh
windows_profile=$(cd /mnt/c && cmd.exe /d /c 'echo %USERPROFILE%' | tr -d '\r')
node_home="$(wslpath -u "$windows_profile")/.teuet-windows-node"
token_dir=$(python3 -c 'import json, sys; print(json.load(sys.stdin)["token_dir"])' < "$node_home/remote.json")
host_home="$HOME/.teuet-wsl-supervisor"
install -d -m 700 "$host_home"
human_token="$host_home/from-windows.token"
install -m 600 "$node_home/$token_dir/human.token" "$human_token"
server=http://127.0.0.1:8080
teuet --home "$host_home" join http://127.0.0.1:8080 --token-file "$human_token" --member alice --no-service
```

Use these `server`, `human_token`, and `host_home` values to
[switch to hosted mode and start the supervisor](L3.md#hosted), with
`~/src/project` as its trusted checkout.

### Upgrade a node

Use `teuet node upgrade --to <version>` and restart the node, or set
`"upgrade_policy": "auto"` in its `node.json` to follow the target advertised
by the watcher. Both
paths verify the release checksum, run the candidate's `node doctor` against
the node's ledger home and identity, and keep the previous binary when they
swap in the new one. A checksum or doctor failure leaves the installation and
running node untouched. Auto sends the failure to the node owner's attention
inbox.

After installing, auto drains active runs and replaces the node process using
the same arguments and environment. Where process replacement is unavailable,
the node exits after draining and the service manager must restart it on a
clean exit. The service manager or operator handles failures after the swap.
Use `teuet node upgrade --rollback` to restore the previous binary and restart
the node.

### Restart a node service

Use `teuet node service status` in the profile to find its service name.
When upgrading from a release with a shared service name, use the previous
binary to uninstall that service before installing the profile's service.

A plain restart or stop of the service drains the node first: it takes no new
work and finishes the runs and checks it has started. A drain waits up to the
run wall limit (2 hours by default, or the longest per-run wall cap in flight
when higher) plus 5 minutes to end, deliver, and report, and no new process
takes work in the meantime. Checks not yet started stay queued for other nodes.
`systemctl --user restart` and a repeated `teuet node service install` on Linux
wait until the drain is over.

A second signal ends the node at once and cancels its runs:

```sh
systemctl --user kill <unit>                      # Linux
launchctl kill SIGTERM gui/$(id -u)/<label>      # macOS
```

The service definition sets its stop limit to the default drain limit plus
5 minutes (130 minutes under the 2-hour default run limit) before the service
manager kills the node. If a service was installed earlier with the old
80-minute limit (or none, from 0.3.0 or earlier), run `teuet node service install`
once after upgrading to rewrite the service definition with the new stop limit.

### How a node lands a merge

L0 authorizes a merge from ledger state alone, resolving the target
repository by identity (the repository whose canonical publication target is
the requested ref). The node that ran the merge then applies the ref update on
its own checkout with a compare-and-swap update and reports the outcome, so a node on
a different machine than L0 can complete merges while L0 does no Git or
filesystem work.

Publishing is a linear fast-forward that keeps the delivery's authorship. If
the delivery commit already descends from the target tip, the ref moves to
that exact commit. If the tip has advanced, the node replays the delivery's
commits onto it, keeping each commit's author and message (including
`Co-Authored-By` trailers), and moves the ref to the replayed head. No merge or
wrapper commit is created. A replay that conflicts fails the merge run without
moving the ref, like any other failed merge.

### Joined credentials

Each join saves a profile in `remote.json` in the selected home. Its
`token_dir` names the private subdirectory containing `human.token`,
`l3.token`, and `node.token`. Use `human.token` in the owner terminal
and give the supervisor the absolute path to `l3.token`. Its principal
is the member with the kind `l3`. The node selects `node.token` from the profile.
Use explicit token paths for the supervisor's CLI calls. Keep the human
credential and access to the server's local socket private to the operator.
For isolated operation, run automation under a separate OS account and
keep the join's human token outside that account.

### Node configuration

Join saves the runtimes and checkouts in `node.json` in this node's teuet home
(the directory selected by `--home`), and keeps runtimes the file already
declares. That file is the only place for the settings of a node: edit it for
per-model routing control. For example, a node joined as `alice` at
`https://example.invalid` could use these declarations. Keep the file mode
`0600` and use the pool IDs for this node.

```json
{
  "runtimes": [
    {
      "name": "claude",
      "command":"teuet-runtime-claude",
      "pool_id": "alice-claude",
      "models": [
        {"name":"claude-haiku","tier":"low","cost":0.2},
        {"name":"claude-sonnet","tier":"mid","cost":1},
        {"name":"claude-opus","tier":"strong","cost":6}
      ]
    },
    {
      "name": "codex",
      "command": "teuet-runtime-codex",
      "pool_id": "alice-codex",
      "models": [
        {"name":"gpt-5","efforts":[{"name":"medium","tier":"mid"},{"name":"high","tier":"strong"}],"tags":["review"],"cost":2}
      ]
    }
  ],
  "repo_roots": {"<REPO_ID>": "/path/to/checkout"}
}
```

| Key | Meaning | Applies |
|---|---|---|
| `runtimes` | adapters, models, tiers, costs, tags and `reserve` | next heartbeat |
| `concurrency` | optional upper limit on runs at once; omitted or `0` is automatic | next heartbeat |
| `verifier_concurrency` | dedicated verifier runs at once on top of model runs; `0` or omitted follows usable CPU cores | next heartbeat |
| `upgrade_policy` | `notify` (default), `auto` or `pinned <version>` | next upgrade check |
| `isolate_user_config` | `true` runs agents with project-only settings | next run |
| `repo_roots` | absolute path of the checkout for each repository ID, `""` for an external place | next heartbeat |
| `deadman_notifier` | local command, without arguments, that reports an outage of the server; see below | restart |
| `host_l3` | the [supervisor session](L3.md#hosted) that `teuet node run --host-l3` keeps alive | see there |

`teuet node run` reads `node.json` at startup and checks it on every heartbeat.
A changed `concurrency` or `verifier_concurrency` applies at that heartbeat, and
lowering it lets running work finish. The other changes apply as a whole once new
or changed runtimes have qualified, while the node keeps working: removed runtimes
stop taking new runs and retire their pools, and runs in progress finish with the
configuration, checkout paths and adapter they started with. An applied change logs
one line to stderr. An invalid file, an unknown key or a change that needs a restart
changes nothing, and a runtime program that does not start refuses all but the two
limits. The reason goes to stderr once per change and to the heartbeat until repaired.

Adding a repository or an external place to a running setup takes two steps:
register it with `teuet repo add`, then add the printed ID to `repo_roots`. The
node reports its repositories to the server at startup and after each change.
This list replaces the one given by `--repo` when the node was registered. An ID
the server does not know is refused by name and tried again on every heartbeat.
Whose work the node takes does not change.

**Hear that the server is gone.** A stopped server cannot tell anybody. Pick one
machine other than the server's, set `"deadman_notifier": "/path/to/command"` in its
`node.json` and restart the node, or run `teuet node join --bind-im /path/to/command`.
The command follows the [notifier contract](EXTENSIONS.md#notifier); teuet ships
none. When the server has not answered for 15 minutes, the node runs it once for that
outage. It does the same when the server runs but cannot send messages or has
delivered no daily digest for 25 hours. Without a node, `teuet deadman --interval 1m
--notifier /path/to/command` does the same. To try the command, run `teuet deadman
--max-unreachable 0` with `--server` set to an address where nothing answers and
`--token-file` to a file with any token, from a `--home` of its own.

Set `reserve` in a runtime declaration (for example, `"reserve": 10`) to leave that percentage of the account quota available for use outside the fleet; `100` keeps the fleet off the account completely: the node starts, qualifies and probes nothing for this runtime until you lower the value.
Each model can be a name or an object with routing attributes. Nodes that share
one home share the file; a node with other settings joins from its own home.

Model `tags` express preferences. Within the selected tier band, dispatch
prefers a model whose tags match the work's tags or task type. When no model
matches, any otherwise eligible model can take the work. A model tagged only
`rebase` is reserved for mechanical rebase work.

`teuet node doctor` checks `node.json` and qualification using locally available
credentials. Qualification can run a model turn. If one runtime fails,
`teuet node run` skips its pool until it qualifies and keeps serving work
through healthy pools.

Point the node's `TMPDIR` to a short path on a memory disk (for example
`/dev/shm/t` on Linux), because a compiler first writes its whole output to the
temporary directory and then again to the build cache (measured on one Go build:
804 MB written to disk before, 374 MB after).

`cost` is optional and is your own relative scale for that model — a
subscription drain multiplier, an API price, whatever you want to compare
by — never a price the harness looks up on its own. When every model a role
could route to declares one, routing picks the cheapest model that still
meets the role's tier floor; declare it on none and routing prefers the nearest
tier. Declaring it on only some of a pool's models leaves that pool's
routing unchanged too, but adds a
reminder to the attention view until the declaration is finished.


## 5. Landing confirmed work upstream

Without a registered target, a reviewed branch merges into the node checkout's
**local** `main` and nothing is pushed. When several machines share one
repository, register a shared Git branch (`--target "main:git=<URL>#main"`):
nodes fetch before work, rebase checked and reviewed deliveries onto the newest tip, and
fast-forward push with the node user's Git configuration and credentials (never
`--force`). To land work in a review system or another external place, give the
repository a publisher target instead (`--target "main:<publisher>=<target>"`).
[Setup](SETUP.md#publish-to-an-external-system) shows both, and
`teuet publisher check` [checks a publisher](EXTENSIONS.md#check-a-publisher)
before you use it.

## 6. Security checklist

- Dedicated host, or at least a dedicated container with no shared volume
  (blast-radius isolation).
- No public origin port; reach the server only through the edge/tunnel.
- A dedicated edge allow-list for this server, never a shared one.
- Machine paths on token-gated bypass; the human UI behind the edge identity
  gate.
- Vendor and repository secrets never enter the ledger (K5); back up the ledger
  volume, which contains OKRs, dossiers, events, and hashed tokens only.
- Put TLS in front of anything beyond a trusted LAN.

### 6.1 Backing up a SQLite ledger

`teuet ledger backup` takes an online snapshot with SQLite's own `VACUUM INTO`,
so it never blocks (or is blocked by) a running `teuet watch`/`serve`. Run it
on a timer and keep a bounded number of generations with `--keep`:

```ini
# /etc/systemd/system/teuet-backup.timer
[Timer]
OnCalendar=hourly
[Install]
WantedBy=timers.target
```

```ini
# /etc/systemd/system/teuet-backup.service
[Service]
Type=oneshot
ExecStart=/usr/local/bin/teuet --home /var/lib/teuet ledger backup --to /var/backups/teuet --keep 48
```

`teuet ledger verify /var/backups/teuet` checks the newest backup's integrity,
its manifest digest against the actual snapshot bytes, and its audit-chain
invariants, and reports its age — run it after the backup job, or on its own
timer, as a health check. A Postgres ledger (`TEUET_PG` set) prints that
backup and verification are the database's own job and exits 0; back it up
with your usual Postgres tooling instead.

## 7. Public read-only demo

`teuet serve --demo` lets outsiders watch the real web UI against near-live
data with no credential and no way to change anything (SPEC §14.4): it opens
its ledger file strictly read-only (SQLite `mode=ro`), never acquires the
writer lock, and never registers a node, run, or write route — the whole
process cannot mutate the file underneath it even if something upstream of it
went wrong.

Keep a periodically refreshed copy of your real ledger next to it, and point
`--home` at the copy's directory, never at the live one. Refresh it by writing
a consistent copy under a temporary name and renaming it into place — never
by rewriting the live path in place (`sqlite3 .backup` targeting it directly,
for instance): a rename is atomic, so the demo server never sees a half-written
file, and `teuet serve --demo` notices the replacement itself (by the file's
inode or modification time, checked at most every 30 seconds or when the next
request arrives) and swaps to it on the fly. There is no restart step: the
running process keeps its listener, finishes any request already in flight
against the old copy, and serves the new one from then on; its snapshot clock
(`DemoAsOf`, the web UI's displayed "as of" time) moves to match.

```sh
# cron, every few minutes: snapshot the live ledger, then rename it into place
sqlite3 /var/lib/teuet/ledger.sqlite ".backup /var/lib/teuet-demo/ledger.sqlite.next"
mv -f /var/lib/teuet-demo/ledger.sqlite.next /var/lib/teuet-demo/ledger.sqlite

# the demo server itself, on its own hostname — started once; refreshes above
# never need it restarted
teuet --home /var/lib/teuet-demo serve --demo --listen 127.0.0.1:8081 \
  --turnstile-site-key "$TURNSTILE_SITE_KEY" \
  --turnstile-secret-file /etc/teuet-demo/turnstile-secret
```

Put this behind its own hostname (`demo.example.com`), separate from the real
server's, with TLS in front as usual. `--turnstile-site-key` and
`--turnstile-secret-file` are optional together; when set, anonymous entry
(`POST /api/v1/auth/demo`, which the web UI's "View the live demo" button
calls) requires a verified [Cloudflare
Turnstile](https://developers.cloudflare.com/turnstile/) token first. Entry is
also rate-limited per client IP (`CF-Connecting-IP` behind a Cloudflare
tunnel, otherwise the TCP peer). A visitor who clicks through gets a
short-lived (12h) viewer session cookie; every response they see has every
string value redacted (§14.3), and every write they could attempt is refused.
