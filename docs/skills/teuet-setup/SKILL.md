---
name: teuet-setup
description: Install teuet, join a team from an invite link, install the node service, wire up `teuet mcp` for an operator MCP client, and run node doctor.
---

# teuet setup

A runbook an agent (or a person) can follow unattended to bring one machine
onto a teuet team as a node, then use it as an operator through MCP. Each
step names the command to run and how to tell it worked. See
[`docs/SETUP.md`](../../SETUP.md) for the longer joining runbook this one
summarizes; this file exists so an MCP-capable agent has the short path from
nothing to a working `teuet mcp` operator connection.

## 1. Install teuet

```sh
curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh
```

**Verify:**

```sh
teuet version
```

Expected: a version string, not `command not found`.

## 2. Join a team from an invite link

Replace `<server>` with the team server's URL and `<member>` with your
member ID; save the invite token to a private file first (for example
`(umask 077; cat > teuet-invite.token)`, then paste, Enter, Ctrl-D) so it never lands in shell
history.

```sh
teuet join <server> --member <member> --token-file teuet-invite.token --text
```

This registers you as a team member and registers one pull-only node for
this machine in the same step, running the same checks `node doctor` runs
(PATH tools, repositories, server reachability) along the way.

**Verify:** the command's text output starts with `joined <server> as <member>
(node <NODE_ID>)`, every check showing `ok`.

## 3. Install the node service

To keep this node running after the terminal closes:

```sh
teuet node service install
```

**Verify:**

```sh
teuet node service status
```

Expected: the service reports active.

## 4. Wire up `teuet mcp`

`teuet mcp` serves the stdio MCP protocol, scoped to whichever credential
it authenticates as: a node token gets the node tools (`next_item`,
`heartbeat`, `submit`, `ask` — see
[`docs/SETUP.md`](../../SETUP.md#6-use-teuet-from-your-agent)), and a human
token gets the operator tools instead (`progress`, `dispatch`, `steer`,
`answer`, `findings`, `node_health`). With no flags:

```sh
teuet mcp
```

it resolves this machine's joined **node** token, the same default
`teuet node doctor` and `teuet node run` use. For the operator tools,
point it at a human token explicitly instead — mint one with `teuet token
mint`:

```sh
teuet token mint --kind human --member <member> --text
```

Save its output (the raw token, on its own line) to a private file, then
put the server URL and that file ahead of `mcp`, the same place every
global flag goes: `` teuet --server <server> --token-file operator.token
mcp ``. In an MCP client's config file, global flags are plain args before
`"mcp"`:

```json
{
  "mcpServers": {
    "teuet-operator": {
      "command": "teuet",
      "args": ["--server", "<server>", "--token-file", "operator.token", "mcp"]
    }
  }
}
```

**Verify:** your MCP client lists `progress`, `dispatch`, `steer`,
`answer`, `findings`, and `node_health` as available tools once it
connects.

## 5. Run node doctor

Before this node takes work, or any time its environment changes:

```sh
teuet node doctor --text
```

**Verify:** every check shows `ok`. A check marked `fail` names what to
fix, with a hint.
