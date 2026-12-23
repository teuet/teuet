# Joining a team: a runbook for an agent

This is the same runbook the [`/join`](../README.md#team-mode-quickstart) page
hands to a coding agent (Claude Code, Codex, Antigravity, or any agent that
can run shell commands), written so the agent — or a person — can follow it
unattended. Each step names the command to run and the command to verify it
worked, plus the output that means success. Stop and ask the person who sent
the link if a verify step does not match.

You will need:

- The team server's URL (for example `https://fleet.example.com`).
- An invite token and member ID. If you reached this document from a
  `/join#member=<member>&token=<token>` link, both are in the fragment after
  `#` — copy them now, since the fragment is never sent to any server and
  this page cannot read it for you.

## 1. Install the CLI

```sh
curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh
```

Use this command on Linux or Windows under WSL. For the status of macOS
binaries, see [Install in the README](../README.md#install).

If you'd rather build from source (requires Go 1.27.5
or newer; `go env GOPATH`/bin must be on `PATH`), `go install
github.com/teuet/teuet/cmd/teuet@latest` works as a fallback.

**Verify:**

```sh
teuet version
```

Expected output: a version string (for example `v0.3.0` for an installed
release, or `dev` for a source build), not an error such as
`command not found`.

## 2. Save the invite token to a file

Writing it to a private file, instead of passing it on the command line,
keeps it out of your shell history and any process list.

```sh
(umask 077; cat > teuet-invite.token)
```

Paste the token, press Enter, then Ctrl-D.

**Verify:**

```sh
test -s teuet-invite.token && echo ok
```

Expected output: `ok`.

## 3. Join the team

Replace `<server>` with the team server's URL and `<member>` with your
member ID.

```sh
teuet join <server> --member <member> --token-file teuet-invite.token
```

On the machine of the server, the server already uses the default home, and join
there ends with `a writer already owns this ledger`. Give the node a home of its own:

```sh
teuet --home <dir> join <server> --member <member> --token-file teuet-invite.token
```

Use the same `--home <dir>` with every later `teuet node` command for this node.

Join registers you as a team member and registers one pull-only node for
this machine in the same step, checking this machine's environment (PATH
tools, a short-enough `TMPDIR`, every declared repository checkout, and
that the server is reachable) along the way. Add
`--repo <REPO_ID>=/path/to/checkout` for each repository you already have
checked out locally. Include `--install-hooks` to verify their branch protection
before starting the node. Add `--runtime <name>=<command>` for each coding-agent
adapter built or installed on this machine (for example
`--runtime claude=teuet-runtime-claude`; the adapter execs the vendor CLI
itself, so point `--runtime` at the adapter binary, never the vendor CLI
directly). Join gives each runtime a pool of its own. The node takes work once
`models` in `node.json` names at least one model for the runtime.

A node gets a capability that items ask for with `--capability` when it is registered; a further node joins from its own home:
`teuet --home <dir> join <server> --member <member> --token-file <token file> --capability browser`.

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
| `deadman_notifier` | local command that is alerted when the server goes quiet | restart |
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

`cost` is optional and is your own relative scale for that model — a
subscription drain multiplier, an API price, whatever you want to compare
by — never a price the harness looks up on its own. When every model a role
could route to declares one, routing picks the cheapest model that still
meets the role's tier floor; declare it on none and routing prefers the nearest
tier. Declaring it on only some of a pool's models leaves that pool's
routing unchanged too, but adds a
reminder to the attention view until the declaration is finished.

**Verify:** the join command's text output (`--text` when piped). Expected output starts with:

```
joined <server> as <member> (node <NODE_ID>)
```

followed by a `doctor:` line for each environment check it reports, every
one showing `ok`. A check marked `fail` names what to fix before
step 4. Note the `<NODE_ID>` for step 7.

Start a worker in the foreground with `teuet --home <dir> node run` after
setting its models and repository mappings. Use the same home as the join.

### Join another node

On the server, mint a new single-use invite for the same member with
`teuet token mint --invite --member alice`. Save it to a new private file as
in [step 2](#2-save-the-invite-token-to-a-file), then repeat the join from a
fresh home. For a supervisor host, leave off the worker's repository and
runtime flags. For two nodes on one machine, use a different `--home` on
each join and its matching node commands.

### Joined credentials

Each join saves a profile in `remote.json` in the selected home. Its
`token_dir` names the private subdirectory containing `human.token`,
`l3.token`, and `node.token`. Use `human.token` in the owner terminal
and give the supervisor the absolute path to `l3.token`. Its default
principal is `<member>-l3`. The node selects `node.token` from the profile.
Use explicit token paths for the supervisor's CLI calls. Keep the human
credential and access to the server's local socket private to the operator.
For isolated operation, run automation under a separate OS account and
keep the join's human token outside that account.

## 4. Run as a background service

On Linux or WSL with systemd enabled, keep this node running after the
terminal closes:

```sh
teuet node service install
teuet node service status
```

**Verify:** `service install` exits `0`; `service status` reports the
service active.

Nobody on the project has run the macOS launchd service yet.

If you would rather not install a system service, run `teuet node run`
instead, in a terminal or process supervisor of your own choosing, and keep
it running.

For a shared pool, set `"isolate_user_config": true` in `node.json`
to use project-only settings on supported adapters while keeping credentials
and tools available. `teuet node doctor` lists adapter-reported personal config
files that shared runs would load. Use `--viewer-token-file` if doctor has no
joined viewer credentials.

## 5. Stay current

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
teuet node upgrade --to <version>
```

Restart the node after a manual upgrade. Auto drains in-flight work after
installing the binary, then replaces its process with the same arguments and
environment. On systems without process replacement, configure the service
manager to restart the node after a clean exit.

If the new binary fails after installation, use
`teuet node upgrade --rollback` to restore the previous binary, then restart
the node.

### Upgrade from v0.2.0

The [changelog](../CHANGELOG.md) lists what breaks.

1. Back up the ledger on the team server, for Postgres with `pg_dump`:

   ```sh
   teuet ledger backup --to /path/to/backups
   ```

   The new server migrates the ledger at startup, and an older binary refuses it then.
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
   `runtimes` in the JSON form shown in step 3 of this page, and each `--repo ID=PATH` an entry of `repo_roots`. The JSON of
   `--host-l3` becomes the value of `host_l3`, and the flag stays without a
   value; that process needs no concurrency setting. Drop the drain
   and worktree flags: they are fixed now.
4. In the script, put `--server` and `--token-file` before `node run`, and use
   `--token-file` instead of the variable `TEUET_NODE_TOKEN`.
5. Install the new binary and run `teuet node doctor`. It checks the whole file
   and names an unknown key.
6. Start the script, or run `teuet node service install`, and
   `teuet node service install --host-l3` for a supervisor.

## 6. Use teuet from your agent
See [Run an L3 supervisor](L3.md) for hosted and standalone supervision.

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
exposes four tools: `next_item` (lease one work item; returns the brief and
available repository IDs and base refs), `heartbeat` (renew the lease),
`submit` (submit the run receipt for node-side verification), and `ask` (open an Ask). A human token gets the operator tools instead
(`progress`, `dispatch`, `steer`, `answer`, `findings`, `node_health`, `attention`).

**Verify:** your MCP client lists `next_item`, `heartbeat`, `submit`, and
`ask` as available tools once it connects.

## 7. Report back

Tell the person who invited you: the `<NODE_ID>` from step 3, and the full
output of every verify command above. They can confirm you joined with
`teuet team --member <member>` from the server.

## Optional settings of an item

`teuet dossier add` takes these besides the goal, checks and targets:

| Setting | Meaning | At the limit |
|---|---|---|
| `--complexity` | `S`, `M` or `L`. Without it teuet derives the size. For `S` workers start with low tier models, otherwise with mid tier ones. | A small delivery of an `S` item gets [no review](#require-a-reviewer-of-another-vendor). |
| `--task-type` | One word for the kind of work, used like a tag. `deploy`, `migration`, `release`, `publish` and `purchase` get a high tier reviewer, and an L3 can never give the approval of a person for them. | No limit. |
| `--tag` | Prefers models with this tag and adds the policy pack's advice for it. Repeatable. | No limit: without such a model another one takes the work. |
| `--depends-on` | ID of an item that has to be confirmed first. Repeatable. | The item waits on `deps`, also when the other item was cancelled. |
| `--capability` | What the node or runtime must have, or `not:<runtime>` to keep every model run off it. Repeatable. | The item waits on `node` until one fits. |
| `--min-model-tier` | `low`, `mid`, `high` or `strong`: the weakest model a worker may use. | The item waits on `node` until one fits. |
| `--tokens-cap` | Tokens of all runs of the item together. | No new run starts, nothing is published and the item waits on `budget`. The same when a finished run did not report its tokens. A run in progress is not stopped. |
| `--wall-cap` | Time of all runs of the item together, for example `3h`. | As for tokens. A single run that takes the whole cap alone is stopped and fails. |
| `--cost-cap` | An amount in USD to compare with. | It stops nothing. |

**From when a wall cap counts.** For the sum, each run counts from the moment it is
queued, not from its start, until it ends. Waiting for a free node uses up the cap, and
runs at the same time count separately. Coordinator and audit runs do not count. The
limit of a single run counts from the start of its runtime; without a wall cap it is two
hours. No command changes a cap later.

## Set goal and item due dates

Use `objective add|edit` or `kr add|edit` with `--owner MEMBER` and
`--due YYYY-MM-DD`. Key Results also take `--target TEXT` and `--current TEXT`.
Use `dossier add --due` or `dossier retitle <id> --due` to give an item its own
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

**The setting does not bring a review where none takes place.** A delivery is not
reviewed when all of this is true: the item has complexity `S`, it has a required check
of kind `probe` or `mutation`, it delivers commits, and at most 200 lines changed.
teuet derives `S` for most small items. To get a review for every item, create each one
with `--complexity M` or `L`.

Content that somebody changed on an external system has no author known to teuet, so a
reviewer of any vendor may take it.

## Let a person decide on a delivery

`teuet autonomy set` does not make reviewed files or commits wait for a person before
they are published. To have a person decide, add a required check of kind `human`:

```sh
teuet dossier add --kr <KR_ID> --goal "Write the notes" --check '{"id":"read","kind":"human","spec":"alice has read the notes","required":true}'
```

**The person is asked after the publication, not before.** The check holds only the
confirmation: the reviewed delivery is merged or published first, then the item waits on
`human` until `teuet approve <item>` or `teuet reject <item> --reason "..."`. A rejection
does not take back what was published. When a person has to agree before anything is
visible, use a [publisher](EXTENSIONS.md#publisher) whose external system asks for that
approval itself. While a hosted L3 is on duty, approve or reject on the web page.

## Configure notification and message checks

A notifier can map the optional `recipient` member ID to a private account,
including for deputy copies. A `--verify-message` command can explain a refused
relayed write with `mismatch` or `unsupported`. Existing commands can keep their
current behavior. See the [extension contracts](EXTENSIONS.md#commands-and-data).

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
global and system settings. If Husky resets the repository setting, teuet
restores protection on the next check and remembers Husky's path.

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
rework begins. The item page and `teuet dossier show` display the author,
decision, reason and delivery for each comment.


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
teuet dossier add --kr <KR_ID> --goal "Fix the release" --repo-target '{"repo_id":"<REPO_ID>","branch":"release/1"}'
```

A supervisor or an extension sets the same `branch` in `repo_targets`. Several items can name
one branch, and an item keeps its branch. `--target none` returns every branch to local merges.
A target stays as it is while an external change made under it is open.

`teuet repo bind` is for commits you make by hand on a branch without a publisher.
On a branch with one, claim them with `teuet claim --ref refs/heads/<branch>`.

An item can change several repositories, which land in the order you name them:

```sh
teuet dossier add --kr <KR_ID> --goal "Rename the field in both services" \
  --repo-target '{"repo_id":"<ALICE_REPO_ID>"}' --repo-target '{"repo_id":"<BOB_REPO_ID>"}'
```

Each goes to the target of its own branch, and the next starts only when the one
before has landed. `teuet dossier show` has one line for each. Outside systems
give no transaction over several repositories, so the first may have landed while
the second is still open, was closed, or never starts because you cancelled the
item. What landed stays. If the parts must not depend on each other this way,
create one item for each repository and tie them with `--depends-on`.

The checks of such an item run in a directory that holds one clone for each
repository, detached at its delivered or landed commit. Each clone is named by its
repository ID, the one `teuet repo add` prints, not by the name of the repository. A
check starts above the clones, so it has to enter them:

```sh
--check '{"id":"tests","kind":"probe","spec":"(cd <ALICE_REPO_ID> && go test ./...) && (cd <BOB_REPO_ID> && go test ./...)","required":true}'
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
hosted by teuet. The daily digest compares tokens per confirmed item with
the previous seven days when both weeks have enough measured items.
