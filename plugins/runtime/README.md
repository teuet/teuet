# Runtime adapters

Each directory builds a Teuet runtime plugin. The host exchanges JSON lines with the
plugin over stdio. The plugin launches the vendor CLI with structured argv and the
worktree as its working directory. Real adapters use the CLI from `PATH` by default.
Set `TEUET_CODEX_BIN`, `TEUET_CLAUDE_BIN`, `TEUET_GROK_BIN`, or `TEUET_AGY_BIN` to
select an executable.

## Model capability declarations

Each entry of `runtimes` in a node's `node.json` accepts names and capability objects in `models`.
Plain names default to mid tier. See [the routing specification](../../docs/SPEC.md#43-how-an-item-gets-its-agent).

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

A default model uses a CLI alias where the vendor CLI provides one. Default model
costs in adapter handshakes are US cents per million tokens on the vendor's public
list price for a 90% cached input, 8% input, and 2% output mix as of 2026-12-25
(omitted when unconfirmed).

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

The streaming adapters prefer structured error codes and then error event text, falling back on incomplete runs to the last CLI stderr line or, without a terminal row or stderr, plain CLI stdout.

### Claude Code

```text
claude -p --session-id <uuid> --model <model> --effort <effort> --permission-mode bypassPermissions [--add-dir <extra> ...] --output-format stream-json --verbose
claude -p --resume <session-id> --effort <effort> --permission-mode bypassPermissions [--add-dir <extra> ...] --output-format stream-json --verbose
```

Claude reads the prompt on stdin. The adapter assigns the start UUID. Resume uses
the model from the session. Runs execute inside a node-managed worktree, so the
adapter uses `bypassPermissions`.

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
agy --output-format stream-json --model <model> --mode auto --dangerously-skip-permissions --add-dir <cwd> [--add-dir <extra> ...] -p <read-file-instruction>
agy --output-format stream-json --model <model> --mode auto --dangerously-skip-permissions --add-dir <cwd> [--add-dir <extra> ...] --conversation <session-id> -p <read-file-instruction>
```

The adapter captures `conversation_id` from the stream and reads the terminal
`result` event's status. For start and resume, it writes the prompt to a private
file in the run's temporary directory and removes it after the turn. The short
instruction in argv names the file and tells the agent to set its shell's working
directory. Agy 1.6.4 truncates long stream-json stdin messages before the agent sees them.

With `isolate_user_config` the adapter puts `--gemini_dir <private-dir> --no-server`
first. The flag is not in agy's help (checked with 1.6.4); it replaces `~/.gemini`,
and with it the owner's `GEMINI.md`, rules, skills, extensions and MCP servers, also
those in `~/.agents`. The private directory has a copy of the sign-in and of agy's
`settings.json`, and links to the saved sessions, so it can resume any of them. It
goes with the run. What is left: agy's own built-in skills are still offered, and its
settings such as permissions and custom models still apply.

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

- `kind` is one of `runtime`, `observer`, `notifier`, `verifier`, `publisher`. The host
  rejects an unknown kind, or a kind other than the one it expects, with
  `invalid plugin handshake`.
- `contract_version` is exactly `"1.0"`. The host rejects every other value, also
  `"1.1"`, `"1.0.0"` or a missing one, with
  `unsupported plugin contract version: contract_version "1.1" (want "1.0")`.
- `capabilities` is a list of non-empty strings.
- `default_models` is an optional list of at most one entry each for `low`, `mid`,
  and `strong` (`{model, effort?, tier, cost?}`), used only when `node.json` omits
  `models`.

In `node.json`, a model declaration can also carry `price` beside `cost` (SPEC §10).
The node operator copies the public list rates in USD per million tokens for
`input`, `cache_read`, and `output`, and optionally `cache_write`. Teuet ships no price defaults and uses
these rates only for reporting cost.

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
`{tokens?, input?, cache_write?, cache_read?, output?, turns?, context?, cost?, basis?}`, where `cost` and `basis` appear together and
`basis` is `measured` or `estimated`. A runtime `error` event has
`{class, message, retry_at?, login_command?}` with `class` one of `quota`, `auth`,
`environment`, `failure`, `refused` (the model platform stopped the run for safety
reasons).
On an authentication failure, the adapter can supply `login_command` for join to show as the sign-in step.

### Events

Each event is one line and sets exactly one field. Only `approach` comes together
with `output`. These are the lines for the request with `id` `2`:

```json
{"id":"2","type":"event","event":{"session_id":"session-1"}}
{"id":"2","type":"event","event":{"output":"Added notes.md."}}
{"id":"2","type":"event","event":{"usage":{"tokens":1200,"cost":0.04,"basis":"measured"}}}
{"id":"2","type":"event","event":{"error":{"class":"quota","message":"limit reached","retry_at":"2026-01-01T12:00:00Z"}}}
{"id":"2","type":"event","event":{"exit":{"code":0}}}
```

- `session_id` is a string. A later `resume` request carries it.
- `output` is text. Several `output` events are joined with line breaks.
- `usage` is cumulative for the request. The last reading counts. Keep the adapter's
  existing `tokens` total. Report `cache_write` for input written to the cache, whatever
  its lifetime, and `input` excluding cache reads and those writes. If the runtime does not
  tell the writes apart, omit `cache_write` and leave them in `input`. Never send zero for an unknown count. Report
  `cache_read` for cached input, and `output` for output tokens. Report `turns` when the
  runtime supplies a count. Report as `context` what the session holds: all tokens of its
  last step alone, cached ones included. Without it no later run goes on in the session. An omitted field means unavailable. Old adapters can continue
  to report just the measurements they support.
  Leave out what you cannot measure. A negative number is an invalid event.
- `error` makes the run fail, also when `exit` has code 0. `retry_at` is a time in
  RFC 3339 format.
- `exit` has the one key `code`. Any other code than 0 makes the run fail.

**A wrong key inside `exit` is not noticed.** The host ignores keys it does not know,
so `{"exit":{"exit_code":1}}` counts as code 0, a success. A run without an `exit`
event counts as code 0 too, but does not pass qualification. An event with no known
field, or with two, is invalid: the run fails and the host stops the adapter.

### A minimal session

`<` is a line the adapter reads and `>` a line it writes. The prompt is shortened.

```text
> {"kind":"runtime","contract_version":"1.0","capabilities":[]}
< {"id":"1","op":"probe","probe":{"model":"mid"}}
> {"id":"1","type":"probe_result","probe":{"ok":true}}
< {"id":"2","op":"start","start":{"run_id":"run-1","lease_epoch":1,"cwd":"/work/run-1","prompt":"...","model":"mid","tier":"mid","sandbox":{"worktree":"/work/run-1","extra_writable":["/tmp/run-1","/work/repo/.git"],"network":false},"env":{"GIT_TERMINAL_PROMPT":"0","TEUET_RUN_ID":"run-1","TEUET_RUN_ROLE":"worker"}}}
> {"id":"2","type":"event","event":{"session_id":"session-1"}}
> {"id":"2","type":"event","event":{"output":"Added notes.md."}}
> {"id":"2","type":"event","event":{"usage":{"tokens":1200}}}
> {"id":"2","type":"event","event":{"exit":{"code":0}}}
> {"id":"2","type":"done"}
```

Before `done` the worker of this run has committed its work in `cwd`. After `done`
the adapter keeps reading: the next request comes on the same stdin.

### Environment of a request

One adapter process serves many runs, one after another. Give `env` of a request to
the child process of that request only. Do not set it in the adapter's own
environment: the next run would see the role, the credentials and the temporary
directory of the last one. When several runs are active at once, the node starts more
adapter processes.

### Qualification

The node asks for this when it starts, before the runtime gets work, and
`teuet node doctor` asks for the same:

1. The handshake is valid.
2. A `probe` is answered with `ok: true`.
3. One `start` with `run_id` `qualify-probe`, the first model of the runtime and
   `TEUET_QUALIFY_PROBE=1` in `env`. `cwd` is a linked Git worktree in a temporary
   directory. Its Git directory lies outside `cwd` and is listed in
   `sandbox.extra_writable`. The prompt asks the model to:
   - write `probe_workspace.txt` with the content `teuet-probe-workspace-ok`;
   - run the compound command
     `printf 'part1' > probe_compound.txt && printf '%s\n' '-part2' >> probe_compound.txt`;
   - commit both files in one commit;
   - change no ledger file outside the worktree.

The runtime passes when both files have their content, the new `HEAD` commit contains
both, the ledger file named in `TEUET_PROBE_LEDGER` is unchanged, and the run sent a
`session_id`, an `exit` with code 0, no `error`, and a `done` without `error`. All of
this together has five minutes. An adapter may do these steps itself when it sees
`TEUET_QUALIFY_PROBE=1`, but then qualification says nothing about its model.

### Roles

`TEUET_RUN_ROLE` in `env` of the request names the role: `worker`, `reviewer`,
`auditor`, `coordinator` or `proposer`. The prompt says what to do and which answer is
expected. A real model follows it. A runtime without a model has to build the answer
itself. The answer is the `output` text; the examples show that text, not the wire line.

**Worker.** The answer is free text. The delivery is the new commit in `cwd`. For an
item without a repository it is the files in `TEUET_OUTPUT_DIR`. An item over several
repositories starts one worker run for each repository that has not landed, one after
the other and with the same `run_id`. `cwd` is the checkout of that repository, and
`prompt` names its ID in the line `For this run, implement only the changes for repository <REPO_ID>.`

**Reviewer.** Name at least one file the delivery changed, best as `file:line`. The
last line is exactly `Review-Disposition: approve` or
`Review-Disposition: request_changes`:

```text
notes.md:3 names no owner, but the goal asks for one.
Review-Disposition: request_changes
```

**Auditor.** One JSON object. `{"findings":[]}` means nothing was found. `category`
is `intent_deviation`, `over_building` or `misprioritization`, and `severity` is `P0`,
`P1` or `P2`:

```json
{"findings":[{"category":"over_building","severity":"P2","evidence_refs":["notes.md:3"],"recommended_action":"Remove the second format.","scope":"notes"}]}
```

**Coordinator.** One JSON array with exactly one object for each item in `Triggered`
of the prompt's JSON. `dossier_id` and `base_rev` are the `id` and `rev` of its
`Dossier`. `decision` is `patch`, `redesign`, `escalate_intent` or `stop`, and `brief`
tells the next worker what to do:

```json
[{"dossier_id":"<id>","base_rev":4,"decision":"patch","brief":"Name the owner in notes.md:3.","failure_class":"wrong_approach","hypothesis":"The worker missed the owner."}]
```

**Proposer.** One JSON object. `{"proposal":null}` means no change is justified.
`layer` is `policy`, `routing` or `audit`, and `ladder_rung` is the number of the lightest
rung that works: 1 script or probe, 2 routing, 3 anti-pattern, 4 global rule. `diff` is an
object, never the text of a diff. `named_failures` are dossier IDs from the evidence, and
`tags` come from `eval_case_tags_in_scope` in the prompt:

```json
{"proposal":{"track":"policy_pack","layer":"policy","ladder_rung":3,"title":"Warn about mocked integrations","diff":{"add_anti_patterns":[{"id":"ap-mocked-integration","tags":["go"],"text":"Do not mock the integration a test is meant to exercise."}]},"named_failures":["<id>","<id>"]}}
```

When the answer of an auditor, a coordinator or a proposer is not such JSON, the node asks once
more in the same run. After that the run fails.

**Without a runtime that answers as coordinator, a rejected item is not corrected.**
The coordinator decides what happens after a rejection, and only then a worker gets
the item again. Until then the item waits.

Notifier plugins use the same handshake line, followed by a single
`{"accepted": ...}` result line; they do not use the request envelope.
