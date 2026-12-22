# Runtime adapters

Each directory builds a Teuet runtime plugin. The host exchanges JSON lines with the
plugin over stdio. The plugin launches the vendor CLI with structured argv and the
worktree as its working directory. Real adapters use the CLI from `PATH` by default.
Set `TEUET_CODEX_BIN`, `TEUET_CLAUDE_BIN`, `TEUET_GROK_BIN`, or `TEUET_AGY_BIN` to
select an executable.

## Model capability declarations

Each entry of `runtimes` in a node's `node.json` accepts names and capability objects in `models`.
Plain names default to mid tier. See [the routing specification](../../docs/SPEC.md#43-routing).

```json
{
  "name": "codex",
  "command": "teuet-runtime-codex",
  "pool_id": "alice-codex",
  "tier_lines": {"low": 10, "mid": 20, "high": 30, "strong": 40},
  "source": "Owner benchmark",
  "date": "2026-05-01",
  "models": [
    {"name": "alice", "efforts": [{"name": "medium", "score": 24, "cost": 1}], "tags": ["code"]},
    {"name": "bob", "efforts": [{"name": "high", "tier": "high", "cost": 2}], "tags": ["review"]}
  ]
}
```

The node resolves effort tiers from the supplied scores. An effort can instead
declare a tier directly. An effort with neither field defaults to low. Scores below
the low line are excluded from registration. A model with only below-line efforts
registers as low and serves mechanical rebases. Use `teuet node doctor` to inspect
the resolved tiers.

Adapters receive the selected effort in `start.effort` and use the tier when
the effort is empty. Codex maps it to `model_reasoning_effort`. Claude and Grok
use `--effort`. Antigravity selects the `<model>-<effort>` variant.

## CLI arguments

In these templates, `[--add-dir <extra> ...]` means one `--add-dir` per extra writable
root. Model flags are omitted when Teuet supplies no model.

### Codex CLI

```text
codex exec --json -C <cwd> --sandbox danger-full-access -m <model> -c 'model_reasoning_effort="<effort>"' --skip-git-repo-check -
codex exec --json -C <cwd> --sandbox danger-full-access -m <model> -c 'model_reasoning_effort="<effort>"' --skip-git-repo-check resume <session-id> -
```

Codex reads the prompt on stdin. The adapter captures `thread_id` from the JSON stream.

`--skip-git-repo-check` is required on both argv forms, and the probe, because
node-managed worktrees are not always a directory codex-cli (0.177) considers
trusted; without it, both a real run and the live probe fail with "Not inside
a trusted directory and --skip-git-repo-check was not specified".

Both argv forms use `--sandbox danger-full-access`, not `workspace-write`:
codex-cli (0.177) keeps every `.git` directory read-only under
`workspace-write`, even one passed via `--add-dir`, so `git commit` in a
linked worktree fails with "Unable to create .../index.lock: Read-only file
system". Runs already execute inside a node-managed worktree, so isolation is
the node/container boundary, the same reasoning that gives claude
`bypassPermissions` and grok `--always-approve`. `--add-dir` only widens
`workspace-write`'s own writable roots, so it is dropped as meaningless under
`danger-full-access`.

All exec-level options (`-C`, `--sandbox`, `-m`, `-c`,
`--skip-git-repo-check`) are placed **before** the `resume` subcommand, not
after it: `codex exec resume` (0.177) only accepts options documented under
`codex exec resume --help` (`-c`, `-m`, `--skip-git-repo-check`, `--json`,
session id and prompt positionals, …) and rejects `-C`/`--sandbox`
with "unexpected argument" when they appear after `resume`, because those are
parsed as `codex exec [OPTIONS] <COMMAND> [ARGS]` top-level exec options. The
capability probe builds and runs this exact resume argv (with `--help`
substituted for the stdin prompt marker) rather than only checking
`codex exec resume --help` text, so a CLI update that moves a flag between
subcommands is caught at probe time.

Codex streams `item.completed` rows for `agent_message`/`message` items as the
turn progresses; some are commentary, and only the one item marked
`"phase": "final_answer"` (or, if none carries that phase, the last message
seen) becomes the run's `output` — earlier commentary is never concatenated in
front of it. A transient `{"type": "error", ...}` row mid-stream is cleared
(treated as superseded, not a failure) once a `turn.completed` row follows it
for the same turn and the process exits `0`; only an error still standing at
the end of the stream is reported.

### Claude Code

```text
claude -p --session-id <uuid> --model <model> --effort <effort> --permission-mode bypassPermissions [--add-dir <extra> ...] --output-format stream-json --verbose
claude -p --resume <session-id> --effort <effort> --permission-mode bypassPermissions [--add-dir <extra> ...] --output-format stream-json --verbose
```

Claude reads the prompt on stdin. The adapter assigns the start UUID. Resume uses
the model from the session. Runs execute inside a node-managed worktree, so the
adapter uses `bypassPermissions` rather than `acceptEdits`: edits alone are not
enough, and a worker that cannot run `git commit` through Bash can never deliver.

### Grok CLI

```text
grok --prompt-file <file> --output-format streaming-json --session-id <uuid> --model <model> --effort <effort> --always-approve --cwd <cwd>
grok --prompt-file <file> --output-format streaming-json -r <session-id> --model <model> --effort <effort> --always-approve --cwd <cwd>
```

The adapter assigns the start UUID and writes the prompt to a private temporary
file. It removes the file when the command returns. Grok can finish with a
`result` row or a streaming `end` row.

Unlike the other adapters, grok never passes `--add-dir`: the installed grok
CLI (v1.0.104) rejects it non-interactively ("additionalDirectories is not
supported: a session works only in its cwd"). It does not need one. `--add-dir`
only widens the directories grok's own file-editing tools may touch; `git
commit` runs through grok's unrestricted shell tool, which can already reach
the shared `.git` directory of a linked worktree outside `cwd`. Verified
directly against the installed CLI: `grok --cwd <worktree> --always-approve`
with no `--add-dir` wrote a file and ran `git commit` successfully from inside
a `git worktree add` checkout, landing the commit in the shared repository.

### Agy CLI

```text
agy --output-format stream-json --model <model> --mode auto --dangerously-skip-permissions --add-dir <cwd> [--add-dir <extra> ...] -p <prompt>
agy --output-format stream-json --model <model> --mode auto --dangerously-skip-permissions --add-dir <cwd> [--add-dir <extra> ...] --conversation <session-id> -p <prompt>
```

The adapter captures `conversation_id` from the stream and reads the terminal
`result` event's status. The prompt is one argv value and can be visible in the
process list. It starts with “Your shell may start outside your working directory:
run `cd <cwd>` before any command.” This applies to start and resume.

Agy 1.5 nests the terminal row's status, response text, and usage under a
`"result"` object instead of reporting them at the top level, e.g.:

```json
{"event":"result","result":{"conversation_id":"...","status":"SUCCESS","response":"ok\n","usage":{"input_tokens":11870,"output_tokens":21,"thinking_tokens":19,"cache_read_tokens":0,"total_tokens":11891}}}
```

The adapter checks `result.status` case-insensitively (`success`/`ok` is a
success; anything else, e.g. `ERROR`/`FAILED`, is a failure carrying
`result.response` or the status itself) and reads `result.usage` for the
terminal token/cost usage. The older flat format (`status`/`usage` at the top
level of the `result`-event row) is still recognized for CLI versions that
report it that way.

### Fake

The host launches the `fake` adapter with no CLI arguments. It implements start and
resume directly and uses `TEUET_FAKE_MODE` and related environment variables for
deterministic tests. Its qualification mode writes and commits fixture files in
a temporary linked worktree.

## Headless operation and worktrees

- Supply valid credentials before launch. The CLI runs without a supplied terminal
  and with `GIT_TERMINAL_PROMPT=0`. Interactive sign-in and approval prompts can
  stall a run. Keep the headless flags on start and resume. Grok's `--always-approve`
  and Agy's `--dangerously-skip-permissions` grant broad approvals, so enforce
  filesystem and network limits in the worker environment.
- Include the linked worktree **and** the shared Git directory in the writable
  roots. Resolve the shared directory with
  `git rev-parse --path-format=absolute --git-common-dir` from the worktree and
  pass it in `sandbox.extra_writable`. A file edit can succeed while `git add`
  or `git commit` fails with `Unable to create .../index.lock`,
  `Read-only file system`, or `Permission denied`. Check both the CLI's writable
  roots and the underlying mount permissions. The host always sets
  `sandbox.extra_writable` this way; the grok adapter ignores it rather than
  turning it into `--add-dir` (see the Grok CLI section above).
- Resume requires a session ID. A worker may also resume a prior run on the
  same node when its worktree is still available.
  A deadline or cancellation stops the child process group on Unix.
- A probe is a read-only health/quota read and never starts a model turn (SPEC
  §8.1, §12.2). Every adapter's probe re-checks the installed CLI's `--help`
  flags (codex also replays the exact resume argv with `--help` substituted
  for the stdin marker, above). Beyond that, claude reads the CLI's own
  `auth status --json` and the OAuth usage endpoint; codex reads `login
  status`; agy reads its own `usage` command. Neither grok nor agy's CLI has
  a confirmed read-only status command, so their probe proves only that the
  binary is installed and up to date, not that the stored credential is
  valid; agy's `usage` read additionally fails closed to quota-unavailable,
  not an auth error, since a bad credential and an unreachable usage report
  look the same from that command alone.
- Run host qualification before routing a real runtime. The suite checks
  workspace writes, compound commands, a commit in a linked worktree, session
  IDs, and receipt delivery. The Go tests use local substitutes for vendor CLIs.
- `teuet node run` qualifies every declared runtime independently and starts
  if at least one qualifies (or none were declared):
  a runtime that fails qualification — a vendor quota exhaustion, a wedged
  CLI, a failed live credential probe — is logged with its reason, reported
  as a failed probe for its pool so quota-class failures still open that
  pool's circuit with the vendor's retry time, and left out of the runtimes
  the node heartbeats and can lease work for. It is retried in the
  background (at the pool's circuit retry time when known, else every ten
  minutes with backoff) and rejoins the live set, reported by the next
  heartbeat, once it qualifies. Before the vendor's reset, a successful probe must
  measure positive remaining quota to clear the circuit.
- Probe and run checks inherit `teuet node run`'s own process environment; there is
  no separate, sandboxed environment for them. In particular `PATH` must already
  include every vendor CLI (and `git`) before you start the node, or qualification
  fails even though the binaries are installed. Set `TEUET_CODEX_BIN` etc. (above)
  if a CLI is not on `PATH`, or export `PATH` in the shell/service that launches
  `teuet node run`, not in a later per-run override.

## Wire protocol v1

Each stdio line carries one JSON object, at most 16 MiB. Before teuet 1.0
any release may break this protocol. Check the release notes and test against
the target release ([SPEC §12](../../docs/SPEC.md)).

### Handshake

A plugin writes exactly one handshake line on stdout when it starts:

```json
{"kind": "runtime", "contract_version": "1.0", "capabilities": []}
```

- `kind` is one of `runtime`, `observer`, `notifier`, `verifier`. The host
  rejects an unknown kind, or a kind other than the one it expects, with
  `invalid plugin handshake`.
- `contract_version` is `"<major>.<minor>"` or `"<major>.<minor>.<patch>"`,
  numeric parts only. The host accepts any `1.x[.y]` and rejects every other
  major with `unsupported plugin contract version: major N (want 1)`. A missing
  or malformed version is `invalid plugin handshake`.
- `capabilities` is a list of non-empty strings.

The host validates the handshake as soon as the process starts, before
qualification or routing. This checks the declared kind and version.
A runtime that exits or sends non-JSON before the handshake is also
`invalid plugin handshake`.

### Request and response envelope (runtime plugins)

The host writes requests to the plugin's stdin and reads responses from stdout.
`cancel` and `inject` can arrive during an active operation. Other requests run sequentially.

Request: `{"id": "...", "op": "...", ...payload}`

| `op` | Payload field | Response |
|---|---|---|
| `probe` | `probe`: `{model?, env?}` | one `probe_result` |
| `login` | `login`: `{env?}` | one `login_result` |
| `inject` | `inject`: `{run_id, lease_epoch, text}` | one `inject_result` |
| `start` | `start`: `{run_id, lease_epoch, session_id?, cwd, prompt, model, tier, effort?, sandbox, env?}` | zero or more `event`, then `done` |
| `resume` | `start`, with a non-empty `session_id` | zero or more `event`, then `done` |
| `cancel` | none; `id` names the active request (empty `id` cancels the active one) | none |

Response: `{"id": "...", "type": "...", ...payload, "error": "..."}`

| `type` | Payload field | Meaning |
|---|---|---|
| `probe_result` | `probe`: `{ok, remaining_units?, capacity_units?, remaining_percent?, window?, resets_at?, quota_unavailable?, error?}` | answer to `probe`; `error` set on failure |
| `login_result` | `login`: `{ok, device_url?, expires_at?, error?}` | answer to `login` |
| `inject_result` | none | acknowledgement of `inject` |
| `event` | `event`: one of `session_id`, `output`, `progress`, `approach`, `usage`, `exit`, `error`, `attention` | streamed event |
| `done` | none | terminal for `start`/`resume`; `error` set on failure |

`id` echoes the request `id` and is omitted when empty. `error` is omitted on
success. An unknown `op` yields `done` with an `error`. `progress` is optional
and carries non-final status or streamed text fragments (such as init lines or
tool updates): the node shows it in the live stream and counts it as activity
for silent-run detection, but does not add it to the final `output` or parsed
answer. The codex, claude, grok and agy adapters send one short line per row that shows work (never command output, never error or retry rows); the first three also send one line a minute while a command or tool call is open. An adapter that does not send `progress` stays valid. `output` carries
the final answer once (with optional `approach` alongside it). `usage` is
`{tokens?, cost?, basis?}`, where `cost` and `basis` appear together and
`basis` is `measured` or `estimated`. A runtime `error` event has
`{class, message, retry_at?}` with `class` one of `quota`, `auth`,
`environment`, `failure`.

Notifier plugins use the same handshake line, followed by a single
`{"accepted": ...}` result line; they do not use the request envelope.
