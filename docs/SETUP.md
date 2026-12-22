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

This is the same command on macOS, Linux, and Windows under WSL — `teuet` is
one static Go binary. If you'd rather build from source (requires Go 1.27.5
or newer; `go env GOPATH`/bin must be on `PATH`), `go install
github.com/teuet/teuet/cmd/teuet@latest` works as a fallback.

**Verify:**

```sh
teuet version
```

Expected output: a version string (for example `v0.1.0` for an installed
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

This registers you as a team member and registers one pull-only node for
this machine in the same step, checking this machine's environment (PATH
tools, a short-enough `TMPDIR`, every declared repository checkout, and
that the server is reachable) along the way. Add
`--repo <REPO_ID>=/path/to/checkout` for each repository you already have
checked out locally, and `--runtime <name>=<command>` for each coding-agent
adapter built or installed on this machine (for example
`--runtime claude=teuet-runtime-claude`; the adapter execs the vendor CLI
itself, so point `--runtime` at the adapter binary, never the vendor CLI
directly), so the node can take work right away.

For per-model routing control, save a `node.json` file in this node's
teuet home (the directory selected by `--home`). For example, a node
joined as `alice` at `https://example.invalid` could use these declarations.
Set the file mode to `0600` and use the pool IDs for this node.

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
  ]
}
```

`teuet node run` reads `node.json` at startup and checks it on every heartbeat,
applying changes without a restart. The file may also set `concurrency` and
`verifier_concurrency` with the same rules as `--concurrency` and
`--verifier-concurrency`; unknown fields are refused. A flag given on the
command line (`--runtime`, `--concurrency`, or `--verifier-concurrency`) wins
over the file and stays fixed until the next start, as do repositories, the
node ID, credentials, and `--host-l3`. Changes apply as a whole: new or changed
runtimes qualify before taking work, updated models, tiers, costs, tags, and
`reserve` apply from the next heartbeat and lease, removed runtimes stop taking
new runs and retire their pools, lower concurrency stops new leases until enough
runs end while higher concurrency applies at once, and runs in progress finish
with the configuration and adapter they started with. An invalid file or failed
qualification leaves the running configuration untouched, logs the reason to
stderr once per change, and reports it on the heartbeat until repaired.
Set `reserve` in a runtime declaration (for example, `"reserve": 10`) to leave that percentage of the account quota available for use outside the fleet.
Each model can be a name or an object with routing attributes. Repeat
`--runtime` to override the file's entire runtime list for one invocation.
If the file is absent, the runtime list saved by `teuet join` supplies the
defaults.

Model `tags` express preferences. Within the selected tier band, dispatch
prefers a model whose tags match the work's tags or task type. When no model
matches, any otherwise eligible model can take the work. A model tagged only
`rebase` is reserved for mechanical rebase work.

`teuet node doctor` checks `node.json` (including `concurrency` and
`verifier_concurrency`) and qualification using locally available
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

## 4. Run as a background service

To keep this node running after the terminal closes:

```sh
teuet node service install
teuet node service status
```

**Verify:** `service install` exits `0`; `service status` reports the
service active.

If you would rather not install a system service, run `teuet node run`
instead, in a terminal or process supervisor of your own choosing, and keep
it running.

For a shared pool, start the node with `teuet node run --isolate-user-config`
to use project-only settings on supported adapters while keeping credentials
and tools available. `teuet node doctor` lists adapter-reported personal config
files that shared runs would load. Use `--viewer-token-file` if doctor has no
joined viewer credentials, and pass `--isolate-user-config` to doctor to check
with isolation enabled.

## 5. Stay current

A release build of `teuet node run` checks the target version L0 advertises.
The default `--upgrade-policy notify` raises an attention item when an upgrade
is available. Use `--upgrade-policy auto` to install it automatically, or
`--upgrade-policy 'pinned <version>'` to report only the pinned target.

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

## Publish to an external system

When deliveries are reviewed and merged elsewhere, bind the repository to a
[publisher](EXTENSIONS.md#publisher-experimental) on the machine that holds the
ledger:

```sh
teuet repo add --path /path/to/checkout --publish-to "fake=example.invalid/alice/project:main"
```

Put `teuet-publisher-<name>` (here `teuet-publisher-fake`) on the `PATH` of
every node that serves the repository. The publisher keeps its own credentials.
Reviewed deliveries then go to the external target, and the local branch follows
only after the landed content was compared. `--publish-to ""` returns to local
merges once no external change is open.
