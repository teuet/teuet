# Start work in a project space

In a Git checkout with at least one commit, with teuet and an authenticated agent CLI on your PATH, run

```sh
teuet do "show an error message on the login page"
```

The command finds the project space for the checkout and creates one if needed.
It follows the item through confirmation or until it stops.
An available background service can take the work in a local or joined project
space. If none can take it, this machine can serve while the command runs.
Closing the terminal lets the command finish its work. Ctrl-C stops runs
started by this command and saves their sessions and changes for
`teuet do --continue [ITEM]`. A second Ctrl-C exits immediately.

Use `--space NAME` to select an existing project space, and `teuet home` to list
local space names and repositories. Give several quoted goals to create several
items. Use `--check 'COMMAND'` to supply a check. When no check command is
configured, review decides acceptance. A Go module defaults to scoped tests.
For approval before landing, use a publisher that requires it. A `human` check
holds only confirmation. See [Let a person decide on a delivery](#let-a-person-decide-on-a-delivery).

Use `--detach` to create an item for a background service without following it.
Use `teuet do --continue ITEM` to follow it again. `teuet say ITEM "message"`
reaches a running worker whose adapter supports live messages, or waits for
the next worker brief. After delivery, it leaves a message with the item
while landing, checks and review continue. Use `teuet say --rework ITEM "message"`
to return the delivery to the worker, also after it landed. Once the item is confirmed, use
`teuet reopen ITEM --reason "…" --evidence FILE:LINE`, then `teuet do --continue ITEM`.
Without `--kr`, items go to **Unfiled**.
Use `teuet dossier move ITEM --kr KR` to file work or `--kr none` to unfile it.

## Join a team

Everyone on the team shares one server. Each person has their own supervisor and
does their own work on their own machine. Running items of teammates is optional
and off until you [turn it on](#run-items-of-teammates).

**Tell your supervisor “Invite alice to the team.”** Or run `teuet invite alice`
in a terminal on the server or from your joined profile. Use `teuet --text invite alice`
when redirecting output. If the server cannot verify your message to the supervisor,
run the command yourself.

**Send Alice the entire output privately.** It starts with
`Invitation for alice to join the team. It works once, until … UTC.`
It includes the link `https://fleet.example.com/join#member=<member>&token=<token>`
and one line each for Linux or macOS and Windows PowerShell. The link expires
within 24 hours. **Whoever uses it first joins as Alice.** Anyone who sees
either command also has the link.

**Alice gives that message to her own agent.** The agent runs the one line
for this machine in the team checkout or where it should clone the repository.

### 1. Install

Run the one-line install and join command from the invitation, or install
teuet first with the [standalone installer](../README.md#install) or the
[Windows installer](#windows-11-worker). If teuet is already installed, go
straight to joining.

### 2. Join

With teuet installed, the one line is `teuet join '<whole invitation link>'`.
Where the shell records commands, run `teuet join` and paste the full link at
the hidden `Invitation link:` prompt. An agent can save the whole link in a private file
(mode `0600`), run `teuet join --link-file invite.link` and remove the file.

For an unattended machine provisioned with a separate invitation token file,
use `teuet join SERVER --member NAME --token-file invite.token` with the
server URL, invited name and private file containing just the token.

Join checks for Git and a working agent before it uses the link. To register
a machine without an agent, run `teuet join --runtime none` and paste the link.
This skips the background service and trial. Install an agent and its adapter
later and run `teuet join` again in the same home.

### 3. Done

`You joined the shared space of the team at … as alice` confirms registration.
The report then says where your own supervisor runs and how to tell it a goal,
which CLIs run your items on this machine, and that running items of teammates
is off. The runtimes, repository and background service follow. While your
supervisor and the trial start, join shows progress on standard error for up to
five minutes. When a worker on this machine delivers
the trial item and its file check passes, join prints
`Trial item … passed its file check` and `this machine is ready to work`.
Review and confirmation can still be pending.

If the trial fails or is still running at the limit, the machine stays joined.
The report names the item and the reason. Run `teuet join` again in the same
home to follow a running trial, reuse a passing result or start a new trial
after a failed check, cancellation or parking without success.

- If the link is incomplete, revoked, expired or already used elsewhere, ask for a
  fresh invitation. If the connection dropped, retry in the same home with
  the same link.
- If the machine joined but needs attention, follow the printed action and
  run `teuet join` again in that home. It resumes without a new link.
  Install and sign in to a supported agent CLI and put its adapter on PATH
  if the runtime is missing. For service trouble, use `teuet node doctor`
  and `teuet node service install`.
- Outside a checkout, join clones the sole shared repository. For several,
  select one with `teuet join --repo ID`. If there is no shared address, ask the
  owner for the registered ID and run `teuet join --repo ID=/path/to/checkout`.

### Another machine or a withdrawn invitation

For another machine, invite yourself from your joined profile or ask your
supervisor to do it. Use the new link there. On the same computer, give the
second profile a separate home with `teuet --home second join` and keep using
that home. Each join creates its own credentials.

`teuet --text invite list` shows unused invitations from you and your supervisor.
`teuet --text invite revoke alice` withdraws all of those for Alice.

To retire a machine, find its node ID with `teuet --text team --all`.
The member can run `teuet --text node retire NODE_ID` from a trusted machine.
The team owner can also retire another member's lost or never-started node.
Retirement stops new work there. If the credentials were exposed, use
`teuet --text token list --member alice` and `teuet --text token revoke TOKEN_ID`
for each affected human and L3 credential as well.

### Repositories and artifacts

Items land on the local `main` of the machine that merges them until the server
registers a shared Git branch for the repository; see [Deployment](DEPLOY.md).

Join sets up your own supervisor: its credentials, its configuration and, on a
machine that is usually on, its hosted session. Hosting uses a signed-in Claude
Code, Codex, or Agy CLI and tmux. If one is missing, the report names it with the
command that repairs it. If the report says “First, open the session and answer
the vendor prompt with”, use the printed command to handle the prompt yourself.
Open your supervisor's window on the machine named in the report. Use the
printed attach command if available. Say the suggested sentence there. If the
space has no objective, replace the ellipsis in “I want to ...” with your goal.

At a terminal, join asks “Is this machine on most of the time?” and
“How much of each CLI's quota should teuet leave free for your own use?” Enter
uses the shown settings, initially yes and 20%. Without a terminal the command
uses those settings immediately and reports both answers. Run `teuet setup` in
the same space to change them, or pass `--host-l3=no --reserve 30` to either
command. If you answer no, open the supervisor in your own agent when needed.

#### Run items of teammates

A machine runs only items of its own member. `teuet setup --serve-team yes` also
lets it run items of teammates with your quota, and `--serve-team no` turns that
off again; runs that have started finish. `teuet join` takes the same option.
Only you can change it, not your supervisor.

Artifacts are stored on the team server, in the `cas` directory of its home, or
in an S3 store. The server's owner chooses with `teuet serve --cas-url`. Your
node uploads them over HTTP through short-lived signed URLs at the server's
address or the S3 endpoint, and reads them through the server's API. Your machine
must be able to reach that address; you set nothing for it yourself.

See [Deployment](DEPLOY.md#4-onboard-a-node-you-or-a-teammate) for operating
the background service and running multiple profiles.

### Windows 11 worker

Install [Git for Windows](https://gitforwindows.org/) and sign in to a
supported agent CLI such as Claude Code or Codex. Open Windows PowerShell
5.1 or PowerShell 7 with Git and the agent CLI on PATH, then run

```powershell
& ([scriptblock]::Create((Invoke-RestMethod -UseBasicParsing 'https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.ps1')))
```

The installer verifies the release ZIP and adds
`%LOCALAPPDATA%\Programs\teuet` to your user PATH. To choose a release or
directory, download the script and run `.\install.ps1 -Version v0.18.0 -Prefix 'C:\path\to\bin'`.

In your own Windows checkout, run these commands and paste the whole team
invitation when prompted.

```powershell
teuet join --no-service
teuet node service install
teuet node service status
```

Use `teuet do --capability windows` with your goal to send work to a Windows
worker. For an existing item, use the routing command shown by `teuet status`
when its repository is served only by Windows workers.

Run the server and hosted supervisor in WSL or on another machine. The native
worker requires Windows 11 and its own checkout. See [Deployment](DEPLOY.md#one-windows-11-machine-with-wsl).

#### When it does not install or is blocked

The Windows release programs are unsigned. Smart App Control can block them
if Microsoft cannot determine they are safe. It offers no exception for a single app.
SmartScreen or PowerShell's execution policy can block a browser-downloaded
installer script. The PowerShell command above runs it without saving a script file.
On a company-managed computer, ask your administrator to approve a blocked install
before proceeding.
Run the node as a standard user. The bundled agents can use your account's
permissions without asking at each step.

## Stay current

New machines follow the server automatically. Joining writes
`"upgrade_policy": "auto"` in a new `node.json` and keeps the policy in an
existing file. Older machines with `notify` or no entry keep raising an
attention item until their owner sets `auto`. Use `pinned <version>` to
get a notice only for that target. Both `notify` and `pinned` require a
manual upgrade.

Release builds of `teuet node run` learn the target from the server's
heartbeat reply. It defaults to the server's release unless the administrator
sets `--target-version`. Workers check for upgrades about every ten minutes.

Both automatic and manual upgrades download the release, verify its checksum,
run the candidate's `teuet node doctor`, and replace the installed binary
while keeping the previous one. Doctor uses the current ledger home and node
identity, including settings from a joined profile. A checksum or doctor
failure leaves the installed binary and running node untouched. Manual
upgrades print the failure, and automatic upgrades raise an owner attention
item.

To override policy and upgrade by hand:

```sh
teuet node upgrade --to v0.18.0
```

Restart the node after a manual upgrade. For an automatic upgrade, a probe
of the new release sends one heartbeat. The worker then takes no new work
and finishes its runs within the drain timeout. On Linux and macOS it
continues in the same process. On Windows the new process takes over.

A hosted supervisor waits for its tmux session to be idle before handing
it over. A host without tmux needs a manual upgrade and restart.

Run `teuet node upgrade --rollback` from any directory to restore the
previous binary, then restart the node. On Windows this also restores
the adapters replaced by the upgrade.
On Linux and macOS, reinstall the previous release with
`install.sh --version vX.Y.Z` to get its adapters back.

### Upgrade a project space

Read the [changelog](../CHANGELOG.md) for steps specific to your release.

Upgrade the server first and leave the machines running. A restart can
interrupt live work on either SQLite or Postgres. Workers retry heartbeats,
lease requests and receipts after connection failures. Local runs can
continue, but the clock keeps ticking during the restart and any migration.
Each run lease lasts 120 seconds from its grant or last renewal. Heartbeats
normally arrive every 30 seconds, so the remaining time can be shorter.
The server rejects late receipts for expired runs and can reassign the work.
If the outage could outlast a lease, let runs finish first. A hosted
supervisor can renew an expired lease if it still holds the same grant.

1. Record the commit ID at the tip of each target branch.
   **Before upgrading the server**, check for Linux systemd worker services
   running v0.17.0 or older. They need a
   [one-time manual upgrade](../CHANGELOG.md#upgrade-from-v0170).
   If a worker is on `auto`, set `"upgrade_policy": "notify"` in its
   `node.json` and restart the worker service now. The separate hosted
   supervisor service in v0.17.0 can upgrade in place with tmux.
2. Stop the server. For Postgres, stop every server using the ledger,
   dump the stopped primary with `pg_dump -Fc` and test the dump by
   restoring it into an empty database.
3. Install the new release on the server and start it with its usual home
   and options. Check any `--target-version` override.
4. Run `teuet status --all` with the new CLI and check the expected items.
   Standalone `teuet deadman` does not upgrade itself. Restart it with
   the new binary.
5. Run `teuet team` to check health and the last version reported by each
   node. Give automatic upgrades time to finish, then have owners run
   `teuet node upgrade --to <version>` and restart workers and hosted
   supervisors that still need the upgrade, including those on `notify`
   or `pinned`. For the Linux workers in step 1, use
   `teuet node upgrade --to v0.18.0`. After restarting the worker
   service, set `"upgrade_policy": "auto"` to enable future upgrades.

Both stores apply migrations before serving requests. Before a SQLite
schema change, `teuet serve` saves `ledger.sqlite.before-upgrade-v<N>`
beside the ledger, where N is the old migration count. It keeps the two
newest copies and prints the backup path and both counts after upgrading.
From v0.17.0 to v0.18.0 neither store changes schema.

Until the upgrade, a running worker can still renew and take leases if the
node API remains compatible. A change to the read contract blocks old
clients from reading views, including the supervisor's brief and inbox.
After a read contract change, a worker service running a release newer than
v0.17.0 with `upgrade_policy` set to `auto` starts, says it is waiting for
its automatic upgrade and gets the target in its first heartbeat reply.
Upgrade foreground workers, workers on `notify` or `pinned`, and workers
running v0.17.0 or older by hand.
Check hosted supervisors separately. A worker's version in `teuet team`
can change while its supervisor is still busy.

#### Roll back a project space

To go back, roll back the server first if the schema stayed the same and
the releases are compatible. Since `auto` installs only newer releases,
each machine stays on its current release until its owner runs
`teuet node upgrade --to <version>` and restarts it.

For a rollback across a schema change, stop all workers and hosted
supervisors while the server is running. Send one stop signal to each
foreground process. For services, run `teuet node service uninstall` and
`teuet node service uninstall --host-l3` as applicable. Wait for workers
to finish and report their runs. Stop any standalone `teuet deadman` and
all servers using the ledger.

Reinstall the previous release, including the CLI and adapters, everywhere.
Restore the backup.

- **SQLite.** Move `ledger.sqlite` and any `ledger.sqlite-wal` and
  `ledger.sqlite-shm` files aside first. Copy the backup named at startup
  into place as `ledger.sqlite` with mode `0600`.
- **Postgres.** Restore the dump into a new, empty database.
  Point every server at that database.

The restored ledger loses all changes since the backup. It has no record
of members, machines or credentials added since then. Invitations accepted
since the backup are no longer marked as used. Invitations issued after
the backup are gone.

Git commits and external publications remain. Compare the target branch tips
with those you noted before the upgrade. Settle later landings with the
owners before startup. The server scans the branches as soon as it starts.

Start the old server with the same home and artifacts. Check `teuet status --all`
and restart any standalone `teuet deadman`.
Have machines that joined after the backup join again. On each one, run
`teuet --home NEW_HOME join --no-service` and paste a valid invitation link.
Run `teuet node doctor` on each node, then restart workers and supervisors.
For services, use `teuet node service install` and
`teuet node service install --host-l3` as applicable. Check `teuet team`.

### Upgrade from v0.2.0

Follow the [v0.3.0 upgrade steps](../CHANGELOG.md#upgrade-from-v020).
The new server refuses a v0.2.0 Postgres ledger. Use a new, empty database.
The `repo_roots` list in `node.json` replaces the list from `--repo`.

Check each upgraded publisher. Repeat with `--publish` where test changes
are allowed.

```sh
teuet publisher check ./teuet-publisher-fake --target example.invalid/alice/project:main
```

### Share a local build resource

Add `"resources": {"compile": 3}` to the node's `node.json`. To reserve two
places just while a build runs, use `teuet use compile:2 -- go build ./...`.
If your node uses a custom home, pass the same `--home` or set `TEUET_HOME`.

### Move old flags to node.json

Do this once on a node that was started with flags for its settings. It is the
same for a service and for a node started by a script.

1. Stop the node, also one that upgrades automatically: end the script's
   process, or run `teuet node service uninstall`. Stop a hosted supervisor
   too: with the old binary, `teuet node service uninstall --host-l3 '<old JSON>'`.
2. Move `runtimes` and `repo_roots` from `remote.json` to `node.json` in the
   node's teuet home. Keep `runtimes` if `node.json` already has them. Both keys
   keep their form. Set the file mode to `0600`.
3. Move each setting flag of `teuet node run` in the script to the `node.json`
   key of the same name, with `_` for `-`. Each `--runtime` becomes an entry of
   `runtimes` in the JSON form in [Deployment](DEPLOY.md#node-configuration), and each `--repo ID=PATH` an entry of `repo_roots`. The JSON of
   `--host-l3` becomes the value of `host_l3`, and the flag stays without a
   value; that process needs no concurrency setting. Drop the drain
   and worktree flags: they are fixed now.
4. In the script, put `--server` and `--token-file` before `node run`, and use
   `--token-file` instead of the variable `TEUET_NODE_TOKEN`.
5. Install the new binary and run `teuet node doctor`. It checks the whole file
   and names an unknown key.
6. Start the script, or run `teuet node service install`, and
   `teuet node service install --host-l3` for a supervisor.

## Use teuet from your agent
See [Run an L3 supervisor](L3.md) for hosted and standalone supervision.
A hosted supervisor compacts only at a ready journal save when it pays on cache cost, or after a new ready save when context is nearly full.

A desktop or IDE agent (Claude Code, Codex, Antigravity, or any MCP client)
can act as this node directly, instead of `teuet node run` polling in the
background: `teuet mcp` serves the same node API over the stdio MCP
protocol, translating each tool call to one existing HTTP call with this
node's own token. Point your MCP client at it, for example in an MCP
client's config file:

```json
{
  "mcpServers": {
    "teuet": {
      "command": "teuet",
      "args": ["--server", "<server>", "--token-file", "<path to this node's token file>", "mcp"]
    }
  }
}
```

Omit `--server`/`--token-file` once joined: `teuet mcp` then resolves this
machine's joined profile the same way every other node command does. It
exposes three tools: `next_item` (lease one work item; returns the brief and
available repository IDs and base refs), `heartbeat` (renew the lease),
`submit` (submit the run receipt for node-side verification). A human token gets the operator tools instead
(`progress`, `dispatch`, `steer`, `answer`, `findings`, `node_health`, `attention`).

**Verify:** your MCP client lists `next_item`, `heartbeat`, and `submit` as
available tools once it connects.

## Optional settings of an item

`teuet do --detach` takes these besides the goal, checks and targets:

| Setting | Meaning | At the limit |
|---|---|---|
| `--complexity` | `S`, `M` or `L`. Without it teuet derives the size. For `S` workers start with low tier models, otherwise with mid tier ones. | No limit. |
| `--task-type` | One word for the kind of work, used like a tag. `deploy`, `migration`, `release`, `publish` and `purchase` get a high tier reviewer, and an L3 can never give the approval of a person for them. For `report`, name each report file in `paths_hint` so an L3 approval can replace its review. | No limit. |
| `--tag` | Prefers models with this tag and adds the policy pack's advice for it. Repeatable. | No limit: without such a model another one takes the work. |
| `--depends-on` | Repeatable item ID. Start waits for landing on all targets or confirmation. Prior confirmation counts after reopening. | Waits on `deps` even if the prerequisite is cancelled. |
| `--capability` | What the node or runtime must have, or `not:<runtime>` to keep every model run off it. Repeatable. | The item waits on `node` until one fits. |
| `--min-model-tier` | `low`, `mid`, `high` or `strong`: the weakest model a worker may use. | The item waits on `node` until one fits. |
| `--tokens-cap` | Tokens of all runs of the item together. | No new run with a model starts, and an item that needs one waits on `budget`. The same when a finished run did not report its tokens. A run in progress is not stopped. Command checks, the merge and the publication of a reviewed delivery still run. |
| `--wall-cap` | Time of all runs of the item together, for example `3h`. | As for tokens. A single run that takes the whole cap alone is stopped and fails. |
| `--cost-cap` | An amount in USD to compare with. | It stops nothing. |

**From when a wall cap counts.** Each run counts from the moment a node takes it
until it ends. Waiting for a free node does not count, and runs at the same time count
separately. Coordinator and audit runs do not count. The
limit of a single run counts from the start of its runtime; without a wall cap it is two
hours.

**Change a cap later.** The owner, a person, raises, lowers or removes a cap of an open
item with `teuet route <item> --tokens-cap 2000000 --wall-cap none`. The goal, the
delivery and running work stay, and what waited on `budget` starts by itself. A
supervisor or another agent is refused.

## Set goal dates, expected values and item due dates

Use `objective add|edit` or `kr add|edit` with `--owner MEMBER` and
`--due YYYY-MM-DD`. `--starts YYYY-MM-DD` says when the work starts, and
`--expected 2030-01-01=0,2030-03-01=10` what should be reached by when, in the
measure of the goal (for an objective, key results met). Key Results also take
`--target TEXT`, `--current TEXT` and `--recheck PERCENT` (closing items checked again by another vendor).
Use `do --due` or `dossier retitle <id> --due` to give an item its own
date. Pass `none` to clear a field and `--reason` when changing or clearing a set
date, owner or expected values. Without its own date, an item follows
its Key Result. Overdue alerts go to the owner, with `operator` as the fallback.
In Work, goal headers show the fields you set, the share of the time that has
passed and, when you gave expected values, today's value and the difference.
A missing start or expectation is shown as unknown and never guessed.
Item rows and pages show the effective date, its source when inherited, and any due status.

## Require a reviewer of another vendor

By default a review waits 30 minutes for a vendor other than the author's, then
the author's vendor may take it. To let it wait without end, first declare a
`vendor` for every runtime in the `node.json` of every node (for example
`"vendor": "example"`), with the same word for runtimes of one vendor. A runtime
without one takes no review while the wait has no end. Then the owner sets it on the
team server:

```sh
teuet autonomy set --other-vendor-wait -1
teuet autonomy show
```

The change applies at once, also to queued reviews. A number sets the wait in
minutes, and `0` returns to the default.

This is one setting for the whole ledger, not for a repository or a kind of work.
Work that needs another rule belongs in a ledger of its own.

**`teuet do` always adds a required `review` check**, so items created from the CLI
are reviewed regardless of size or complexity. When an item is created through the API
without a required `review` check, a delivery is not reviewed when all of this is true:
the item has complexity `S` and one repository, at most 200 lines changed, and a required
`probe` check with `fail_on_base` failed before the change and passed with it. To get a review for every API-created
item as well, create it with `complexity: "M"` or `"L"` (or include a required `review`
check).

Content that somebody changed on an external system has no author known to teuet, so a
reviewer of any vendor may take it.

## Let a person decide on a delivery

To require a person before landing, use a [publisher](EXTENSIONS.md#publisher)
whose external system requires their approval. Irreversible items need checks,
review and policy authorization before landing. The policy can authorize landing
without a person, including for `--task-type release`.

To require a person's check before confirmation, add a required check of kind `human`:

```sh
teuet do --detach --kr <KR_ID> --check '{"id":"read","kind":"human","spec":"alice has read the notes","required":true}' "Write the notes"
```

The check holds only confirmation. After the delivery lands or is published,
read messages in Confirm or `teuet show ITEM`, then use `teuet approve <item>`
or `teuet reject <item> --reason "..."`. A rejection leaves the delivery in place.
While a hosted L3 is on duty, you can record your verdict on the web page or from your own CLI without a supervisor session.

`--check` replaces the default checks, so name the command check of code beside the
`human` one. Your supervisor can settle the check after reading the delivery: with
`teuet verdict` and your relayed message, or without asking you under a grant
(`teuet grant add --grantee <member> --scope acceptance`). For an item that has
already closed, use `teuet reopen`.

## Configure notification and message checks

A notifier can map the optional `recipient` member ID to a private account,
including for deputy copies. A `--verify-message` command verifies relayed
verdicts and supervisor goal changes (`--on-behalf-of`, `--source-msg-id`,
`--quote`), and can explain a refused relayed write with `mismatch` or
`unsupported`. Existing commands can keep their current behavior. A person can
take back any supervisor-entered goal change from Activity or with
`teuet okr revert <id>`. See the [extension contracts](EXTENSIONS.md#commands-and-data).

## Publish to an external system

When the publisher reports comments, teuet reviews unresolved comments together
after two quiet queries. It sends adopted feedback as one correction to the
same open change. If a decision needs you or your L3, answer the Ask before
rework begins. The item page and `teuet show ITEM` display the author,
decision, reason and delivery for each comment.

### Working and release branches

Local merges can land on a **working branch** before confirmation. A failed
check or rejection brings the item back for repair, and the failed commit stays
in the history when the repair lands. If you have one branch, create `integration`
from it for items and keep the original as your **release branch**.

For example, to advance `release` from `integration`, run `teuet show ITEM` for
the candidate item. Under **Side effects**, copy the `ref=` SHA from the
`state=committed` entry for `integration`. Substitute that SHA in these commands.
Review `git log release..SHA` and verify that every item in the range is confirmed.
Use `git switch --detach SHA` to run the full checks on that exact commit.
Once they pass, run `git switch release` and `git merge --ff-only SHA`.

When several people or machines share one repository, register the integration
branch so every node fetches before work and fast-forward pushes to the same
line:

```sh
teuet repo add --path /path/to/checkout --target "integration:git=ssh://git@example.invalid/alice/project.git#integration"
```

Only a person can set or change targets (L0 refuses a supervisor). The URL must
not embed a password or token; each machine uses its own Git configuration and
credentials (including `url.<base>.insteadOf`), non-interactively. Without a
target list everything merges locally and nothing is pushed; when two or more
nodes serve such a repository, `teuet join`, `teuet node register`, and
`teuet status` warn once until a target (including `--target "integration:local"`) is
registered.

When deliveries are reviewed and merged elsewhere, or a release needs approval first, bind the repository to a
[publisher](EXTENSIONS.md#publisher) on the machine that holds the
ledger:

```sh
teuet repo add --path /path/to/checkout --target "refs/heads/integration:fake=example.invalid/alice/project:integration"
```

Put `teuet-publisher-<name>` (here `teuet-publisher-fake`) on the `PATH` of
every node that serves the repository. The publisher keeps its own credentials.
Deliveries then go to the external target only after their checks and review, and the local branch follows
only after the landed content was compared.

Repeat `--target` for every branch items may land on. The list replaces the
previous one and restricts item landings. Git still accepts direct writes under
its own rules. A branch marked `local` merges locally:

```sh
teuet repo add --path /path/to/checkout --target "refs/heads/review:fake=example.invalid/alice/project:review" --target "refs/heads/integration:local"
```

An item lands on `refs/heads/main` unless it names another branch when it is created:

```sh
teuet do --detach --kr <KR_ID> --repo-target '{"repo_id":"<REPO_ID>","branch":"integration"}' "Fix the login page"
```

A supervisor or an extension sets the same `branch` in `repo_targets`. Several items can name
one branch, and an item keeps its branch. `--target none` returns every branch to local merges.
A target stays as it is while an external change made under it is open.

`teuet repo bind` is for commits you make by hand on a branch without a publisher.
On a branch with one, a commit made by hand belongs to no item: let an item deliver the change.

An item can change several repositories, which land in the order you name them:

```sh
teuet do --detach --kr <KR_ID> \
  --repo-target '{"repo_id":"<ALICE_REPO_ID>","branch":"integration"}' --repo-target '{"repo_id":"<BOB_REPO_ID>","branch":"integration"}' \
  "Rename the field in both services"
```

Each goes to the target of its own branch, and the next starts only when the one
before has landed. `teuet show ITEM` has one line for each. Outside systems
give no transaction over several repositories, so the first may have landed while
the second is still open, was closed, or never starts because you cancelled the
item. What landed stays, and a rejected item goes on from it. If the parts must not depend on each other this way,
create one item for each repository and tie them with `--depends-on`.

The checks of such an item run in a directory that holds one clone for each
repository, detached at its delivered or landed commit. Each clone is named by its
repository ID, the one `teuet repo add` prints, not by the name of the repository. A
check starts above the clones, so it has to enter them:

```sh
--check '(cd <ALICE_REPO_ID> && go test ./...) && (cd <BOB_REPO_ID> && go test ./...)'
```

A place without a checkout is registered by name:

```sh
teuet repo add --external notes --target "fake=example.invalid/alice/notes"
```

A node serves it with an empty path in `repo_roots`: `{"<REPO_ID>": ""}`. Put
`teuet-publisher-<name>` on the `PATH` of that node; its handshake has to list
`files`. The node needs no Git repository for the place.

With a target, the place takes published files. Without one, an item for it is
an operation ([SPEC §4.10](SPEC.md)).

Create an item with the place as its only target,
`--repo-target '{"repo_id":"<REPO_ID>"}'`. The answer ends with
`Outside target: notes`. The worker delivers files, and after their review and
checks the node publishes them. The item is confirmed when the node has read the
files back from the place and they are the reviewed ones.
Otherwise a worker gets the item again.

A file with a key, a token, a password or an address with a login refuses the delivery.
Links, email addresses, IP addresses and paths are allowed. Before publication the reviewer
has to judge each email address, IP address, internal host name and local path. If you say yourself that a publication
with an unknown outcome landed, the node still reads the files back first.

Content that somebody changed at the target is always reviewed as it is. There is
no switch to send it back to a worker instead. You see one more review, and the item
carries the note "Changed on the external system". When that review is rejected, the
item goes to a worker. Files that teuet cannot store, for example with a secret in
them, get no review and go to a worker directly.


## Inspect token use

Open **Insights → Efficiency** or run `teuet efficiency --text` for the same
stage totals, first writing and rework, costs per confirmed item, wasted usage,
and ten highest-token runs. Use `--json` to read the underlying values.
Working time starts at lease, and queue wait is shown separately. Model use
shows each row's share within its runtime. The supervisor row covers sessions
hosted by teuet. The daily digest begins with your tokens per closed item and
the share of repeated rounds.
