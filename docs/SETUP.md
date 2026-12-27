# Start work in a project space

In a Git checkout with at least one commit, with teuet and an authenticated agent CLI on your PATH, run

```sh
teuet do "show an error message on the login page"
```

The command finds the project space for the checkout and creates one if needed.
It follows the item through the normal work, review, checks, and protected merge.
An available background service can take the work in a local or joined project
space. If none can take it, this machine can serve while the command runs.
Closing the terminal lets the command finish its work. Ctrl-C stops runs
started by this command and saves their sessions and changes for
`teuet do --continue [ITEM]`. A second Ctrl-C exits immediately.

Use `--space NAME` to select an existing project space, and `teuet home` to list
local space names and repositories. Give several quoted goals to create several
items. Use `--check 'COMMAND'` to supply a check. When no check command is
configured, review decides acceptance. A Go module defaults to scoped tests.
An item closes by itself once its checks pass. When you or your supervisor want
to read the delivery first, add a check of kind `human`; see
[Let a person decide on a delivery](#let-a-person-decide-on-a-delivery).

Use `--detach` to create an item for a background service without following it.
Use `teuet do --continue ITEM` to follow it again. `teuet say ITEM "message"`
reaches a running worker whose adapter supports live messages, or waits for
the next worker brief. After delivery, it leaves a message with the item
while review, checks and merge continue. Use `teuet say --rework ITEM "message"`
to return the delivery to the worker. To request changes after landing, use
`teuet reopen ITEM --reason "…" --evidence FILE:LINE`, then `teuet do --continue ITEM`.
Without `--kr`, items go to **Unfiled**.
Use `teuet dossier move ITEM --kr KR` to file work or `--kr none` to unfile it.

## Join a team

## 1. Install

```sh
curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh
```

For a native Windows node, follow [Windows 11 worker](#windows-11-worker).
See the [README](../README.md#install) for platform support and source builds.

## 2. Join

The server's owner makes an invitation with
`teuet token mint --invite --member NAME`. From your team's checkout, run
`teuet join` and paste the entire invitation link at the hidden prompt. It has the form
`https://fleet.example.com/join#member=<member>&token=<token>`.
For unattended setup, save the whole link in a private file (mode `0600`)
and run `teuet join --link-file invite.link`. Keep the invitation link private.

## 3. Done

When the command prints `this machine is ready`, it has configured the
available agent CLIs, protected the registered checkout, and started the
background service. If it gives a fix, apply it and run `teuet join` again. Read
the line about the repository too: outside a checkout, or without a matching
`origin`, the machine is ready but serves no repository until you join with
`--repo ID=/path/to/checkout`. With `--no-service`, start `teuet node run` yourself.
Items land on the local `main` of the machine that merges them until the server
registers a shared Git branch for the repository; see [Deployment](DEPLOY.md).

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
directory, download the script and run `.\install.ps1 -Version v0.8.0 -Prefix 'C:\path\to\bin'`.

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

A release build of `teuet node run` checks the target version L0 advertises.
The default `upgrade_policy` of `notify` in `node.json` raises an attention
item when an upgrade is available. Set `auto` to install it automatically, or
`pinned <version>` to report only the pinned target.

Both automatic and manual upgrades download the release, verify its checksum,
run the candidate's `teuet node doctor`, and replace the installed binary
while keeping the previous one. Doctor uses the current ledger home and node
identity, including settings from a joined profile. A checksum or doctor
failure leaves the installed binary and running node untouched. Manual
upgrades print the failure, and automatic upgrades raise an owner attention
item.

To override policy and upgrade by hand:

```sh
teuet node upgrade --to v0.8.0
```

Restart the node after a manual upgrade. An automatic upgrade starts a
replacement process and waits for its heartbeat before draining the old
process. If the replacement fails to report in time, the old process keeps
running and the installation is restored.

If the new binary fails after a manual upgrade, use
`teuet node upgrade --rollback` to restore the previous binary, then restart
the node. On Windows this also restores the adapters replaced by the upgrade.
On Linux and macOS, reinstall the previous release with
`install.sh --version vX.Y.Z` to get its adapters back.

### Upgrade from v0.7.0

Follow the steps in the [changelog](../CHANGELOG.md#upgrade-from-v070).

### Upgrade from v0.6.0

Follow the steps in the [changelog](../CHANGELOG.md#upgrade-from-v060).

### Upgrade from v0.5.0

Follow the steps in the [changelog](../CHANGELOG.md#upgrade-from-v050).

### Upgrade from v0.4.0

Follow the steps in the [changelog](../CHANGELOG.md#upgrade-from-v040).

### Upgrade from v0.3.0

Follow the steps in the [changelog](../CHANGELOG.md#upgrade-from-v030).

### Upgrade from v0.2.0

The [changelog](../CHANGELOG.md) lists what breaks.

1. Back up the ledger on the team server:

   ```sh
   teuet ledger backup --to /path/to/backups
   ```

   The new server migrates the ledger at startup, and an older binary refuses it then.
   It refuses a Postgres ledger of an older version, which needs a new, empty database.
2. Remove `weight` and `spot_check` from your own scripts and item drafts. Use the
   check kind `human` where a person decides.
3. List every repository a node serves in `repo_roots` of its `node.json`. The list
   replaces the one from `--repo` at registration.
4. Replace the server and every command line together. An older command line on
   another machine sends `weight` with each new item and is refused.
5. Upgrade the nodes right after the server. Until then an older node serves nothing new.
6. Upgrade your publishers and check each one, and again with `--publish` where test
   changes are allowed:

   ```sh
   teuet publisher check ./teuet-publisher-fake --target example.invalid/alice/project:main
   ```

   An existing `publish_to` became the target of `refs/heads/main`. For each other
   branch items are bound to, set the [whole list](#publish-to-an-external-system)
   again, main included, because `--target` replaces it.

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
| `--depends-on` | ID of an item that has to land first. Repeatable. An item that a person accepts or that is published outside has to be confirmed. | The item waits on `deps`, also when the other item was cancelled. |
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

## Set goal and item due dates

Use `objective add|edit` or `kr add|edit` with `--owner MEMBER` and
`--due YYYY-MM-DD`. Key Results also take `--target TEXT`, `--current TEXT` and
`--recheck PERCENT` (closing items checked again by another vendor).
Use `do --due` or `dossier retitle <id> --due` to give an item its own
date. Pass `none` to clear a field and `--reason` when moving or clearing a set
date or changing or clearing a set owner. Without its own date, an item follows
its Key Result. Overdue alerts go to the owner, with `operator` as the fallback.
In Work, goal headers show the fields you set. Item rows and pages show the
effective date, its source when inherited, and any due status.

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

`teuet autonomy set` does not make reviewed files or commits wait for a person before
they are published. To have a person decide, add a required check of kind `human`:

```sh
teuet do --detach --kr <KR_ID> --check '{"id":"read","kind":"human","spec":"alice has read the notes","required":true}' "Write the notes"
```

**The person is asked after the publication, not before.** The check holds only the
confirmation: the reviewed delivery is merged or published first, then the item waits on
`human`. Read messages sent after delivery in Confirm or `teuet dossier show <item>`,
then use `teuet approve <item>` or `teuet reject <item> --reason "..."`. A rejection
does not take back what was published. When a person has to agree before anything is
visible, use a [publisher](EXTENSIONS.md#publisher) whose external system asks for that
approval itself. While a hosted L3 is on duty, approve or reject on the web page.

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

## Protected branches in your checkout

Teuet installs a Git `reference-transaction` hook on `teuet repo add`,
`teuet join --install-hooks`, and when a node starts or changes its
`repo_roots`. It checks again before each protected merge. The hook
refuses direct changes to branches outside `fleet/`, including local commits
on those branches.

With Git's default hook path, the hook lives in the common Git directory's
`hooks` directory. The previous reference hook is kept as
`reference-transaction.teuet-original` and still runs after teuet accepts
the transaction. With a custom `core.hooksPath` (such as Husky's), teuet
sets a repository-local path to `teuet-hooks` in the common Git directory.
It forwards Git's other hooks to your own directory with their arguments,
input and exit status preserved. The reference hook there runs after teuet's
check. Relative paths use Git's hook working directory, normally the current
worktree's top level. A path from repository config is saved as
`teuet.originalHooksPath`. Without a saved path, forwarding reads the current
global and system settings. If a tool such as Husky resets the repository
setting, the running node notices on the next heartbeat and restores protection
while remembering the tool's path.

Teuet verifies protection from the checkout and from the common Git directory
using a temporary branch. If Git accepts the update, teuet removes the branch
and reports the checkout as unprotected. `teuet node doctor` runs the same
check. A node leaves an unprotected repository out of its served repositories.

To remove protection, first remove the checkout from the node's `repo_roots`.
For a custom path, restore the saved value or unset the local override to
inherit your global or system configuration. Then remove `teuet.originalHooksPath`
if present. You can remove the unused `teuet-hooks` directory afterwards.

```sh
if original=$(git config --local --get teuet.originalHooksPath); then
  git config --local core.hooksPath "$original" &&
    git config --local --unset teuet.originalHooksPath
else
  git config --local --unset core.hooksPath
fi
```

With the default hook path, remove teuet's `reference-transaction` from the
common Git directory's `hooks` directory. If there is a
`reference-transaction.teuet-original` backup, rename it to `reference-transaction`.
A subsequent registration or node check installs protection again.

For an intentional one-off branch update, Git can skip hooks for a single
command. This also skips your other hooks for that command.

```sh
git -c core.hooksPath=/dev/null commit -m "Fix the notes"
```

## Publish to an external system

When the publisher reports comments, teuet reviews unresolved comments together
after two quiet queries. It sends adopted feedback as one correction to the
same open change. If a decision needs you or your L3, answer the Ask before
rework begins. The item page and `teuet show` display the author,
decision, reason and delivery for each comment.


When several people or machines share one repository, register the shared Git
branch so every node fetches before work and fast-forward pushes to the same
line:

```sh
teuet repo add --path /path/to/checkout --target "main:git=ssh://git@example.invalid/alice/project.git#main"
```

Only a person can set or change targets (L0 refuses a supervisor). The URL must
not embed a password or token; each machine uses its own Git configuration and
credentials (including `url.<base>.insteadOf`), non-interactively. Without a
target list everything merges locally and nothing is pushed; when two or more
nodes serve such a repository, `teuet join`, `teuet node register`, and
`teuet status` warn once until a target (including `--target "main:local"`) is
registered.

When deliveries are reviewed and merged elsewhere, bind the repository to a
[publisher](EXTENSIONS.md#publisher) on the machine that holds the
ledger:

```sh
teuet repo add --path /path/to/checkout --target "refs/heads/main:fake=example.invalid/alice/project:main"
```

Put `teuet-publisher-<name>` (here `teuet-publisher-fake`) on the `PATH` of
every node that serves the repository. The publisher keeps its own credentials.
Reviewed deliveries then go to the external target, and the local branch follows
only after the landed content was compared.

Repeat `--target` for every branch items may land on. The list replaces the
previous one and is complete: a branch that is not in it is refused. A branch
marked `local` merges locally:

```sh
teuet repo add --path /path/to/checkout --target "refs/heads/main:fake=example.invalid/alice/project:main" --target "refs/heads/release/1:local"
```

An item lands on `refs/heads/main` unless it names another branch when it is created:

```sh
teuet do --detach --kr <KR_ID> --repo-target '{"repo_id":"<REPO_ID>","branch":"release/1"}' "Fix the release"
```

A supervisor or an extension sets the same `branch` in `repo_targets`. Several items can name
one branch, and an item keeps its branch. `--target none` returns every branch to local merges.
A target stays as it is while an external change made under it is open.

`teuet repo bind` is for commits you make by hand on a branch without a publisher.
On a branch with one, a commit made by hand belongs to no item: let an item deliver the change.

An item can change several repositories, which land in the order you name them:

```sh
teuet do --detach --kr <KR_ID> \
  --repo-target '{"repo_id":"<ALICE_REPO_ID>"}' --repo-target '{"repo_id":"<BOB_REPO_ID>"}' \
  "Rename the field in both services"
```

Each goes to the target of its own branch, and the next starts only when the one
before has landed. `teuet show` has one line for each. Outside systems
give no transaction over several repositories, so the first may have landed while
the second is still open, was closed, or never starts because you cancelled the
item. What landed stays. If the parts must not depend on each other this way,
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
