<p align="center"><img src="docs/assets/logo.png" alt="teuet" width="360"></p>

# teuet — a white-box superagent for long-running, self-supervised work

`teuet` turns a fleet of coding agents — Claude, Codex, Grok, Agy, or any CLI agent — into one superagent: give it a goal, and it plans, dispatches, verifies, merges, and confirms the work on its own, shows every step as it happens, and improves its own harness from evidence. It ships as one static Go binary, from a solo developer's laptop to a team's shared server.

**Live demo (read-only):** https://teuet-demo.binacs.space — the real ledger of the fleet that builds teuet, refreshed every 10 minutes.

## What it is

- **Superagent:** Humans set OKRs and priorities, L3 supervisors break KRs into dossiers, stateless L2 coordinators handle exceptions, and L1 workers and reviewers of any vendor are routed by declared capability (tier, reasoning effort, and node capabilities). Each L1 run uses one sandbox. Workers produce artifacts and reviewers critique them.
- **Long-running, self-supervised:** A deterministic L0 kernel is the sole state writer and never calls a model; deliveries are probed, cross-vendor reviewed when required, audited, and merged by exact commit SHA; failures retry, re-route, or stop with a stated reason, asking humans only for real decisions.
- **White-box:** Every goal, item, decision, piece of evidence, and code change is visible live across Work, Activity, Fleet, and Insights — plus a read-only public demo mode.
- **Recursive self-improvement:** Audits and human corrections turn recurring failures into harness proposals that must prove improvement through replay → shadow → canary before promotion, with single-command rollback.

> **Status:** Current release: v0.3.0. The CLI implements the local ledger, fleet execution, audit, evolution, and team mode. Real-use proof is still maturing, so expect rough edges and breaking changes before 1.0; see [docs/ROADMAP.md](docs/ROADMAP.md). To run a shared server for remote collaborators, see [docs/DEPLOY.md](docs/DEPLOY.md).

## Requirements

- Go 1.27.5 (`go.mod`)
- git 2.30 or newer
- Postgres, optional, for team mode

## Engineering principle

Simple, elegant, clear — above everything else. Few concepts, one writer, one code path per behavior, and observed weight (`make size` reports it; it is not a quota): every review asks first what can be deleted. See `AGENTS.md`.

## Install

The project runs teuet on Linux (amd64 and arm64). Releases include macOS
binaries for amd64 and arm64 that are built and format-checked, but nobody on
the project has run them on a Mac yet, and reports are welcome through
[GitHub issues](https://github.com/teuet/teuet/issues).

Download and verify a prebuilt binary, no Go toolchain or sudo required:

```sh
curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh
```

This detects your OS/arch, downloads the matching tarball from the latest
[release](https://github.com/teuet/teuet/releases), verifies it against the
release's `SHA256SUMS`, and installs `teuet` plus every runtime adapter into
`~/.local/bin`. Pass `--version vX.Y.Z` for a specific release or
`--prefix DIR` for another install directory (run it from a clone as
`scripts/install.sh [flags]` to pass these). See
[docs/RELEASE.md](docs/RELEASE.md) for how releases are built.

To install from local files, for example on a machine without internet access, put the
tarball for your platform, `SHA256SUMS` of the same release and `scripts/install.sh`
from the source repository on that machine. `--version` is required then:

```sh
TEUET_INSTALL_SOURCE_DIR=/path/to/files sh install.sh --version vX.Y.Z
```

The checksum is verified as for a download.

Building from source instead (to track an unreleased change):

```sh
git clone https://github.com/teuet/teuet && cd teuet
go install ./cmd/teuet   # installs to $(go env GOPATH)/bin; put it on PATH
```

## Quickstart

The local quickstart uses the local SQLite L0 ledger, automatic Git observation, unclaimed-work claiming, Now view, and baseline metrics. Joining an existing team instead of starting your own ledger? Open the `/join` link someone sent you, or follow [docs/SETUP.md](docs/SETUP.md).

```sh
# 1. Initialize a local ledger (defaults to ~/.teuet; override with TEUET_HOME or the global
#    --home flag, which goes before the command: teuet --home DIR init ...)
teuet init --owner dev

# 2. Start the local watcher/L0 server in another terminal (or background)
teuet watch
```

In another local Git repository (with `teuet watch` running):

```sh
# 3. From inside that repository, register the repository (default retro-registration window is 7d; pass --since DUR|DATE or --all to change)
teuet repo add --path .

# 4. Create an Objective, Key Result, and Dossier (each command prints the new ID)
teuet objective add --title "Ship the first tracked change"
teuet kr add --objective <OBJ_ID> --title "Observe and accept local work"
teuet dossier add --kr <KR_ID> --goal "Deliver first tracked change"

# 5. Bind the current branch to the dossier (infers repo, current branch, and dossier revision)
teuet repo bind --dossier <DOSSIER_ID>

# 6. Commit on the bound branch. teuet watch and teuet serve scan every 30 seconds (--interval).
#    The dossier moves to delivered within 30 seconds. teuet dossier show may need a moment.
git commit --allow-empty -m "Implement change"
teuet dossier show <DOSSIER_ID>

# 7. Approve the delivery -> dossier moves to confirmed
teuet approve <DOSSIER_ID> --reason "Verified locally"

# 8. Inspect the Now view and baseline metrics
teuet now
teuet metrics
```

A fresh dossier shows `waiting_on: none` (or `node`, once dispatch looks for an eligible worker and finds none): with token and wall-time headroom, there is nothing to wait on for budget — cost never gates dispatch (see `budget_remaining_usd` below).

Operator commands print concise human-readable summaries on a TTY and JSON when piped; pass `--text` or `--json` to force either mode. Short IDs (the last 8 characters) work wherever an ID is expected. Unbound commits appear in `teuet unclaimed` and can be claimed atomically by branch with `teuet claim --ref refs/heads/<branch> --dossier <DOSSIER_ID>` (or `--kr <KR_ID> --goal "..."`).

## Try it without a real model

`plugins/runtime/fake` is a runtime with no model. It writes `delivery.txt` and commits in the leased worktree, so you can see a run, a merge, and a probe. Real adapters (claude, codex, grok, agy) are documented in [plugins/runtime/README.md](plugins/runtime/README.md).

The release archive does not contain the fake runtime. Build it from the source of your
release (`teuet version` prints it). This needs Go:

```sh
git clone --branch vX.Y.Z https://github.com/teuet/teuet && cd teuet
go build -o bin/teuet-runtime-fake ./plugins/runtime/fake
FAKE=$(pwd)/bin/teuet-runtime-fake
```

In the registered checkout, with `teuet watch` still running:

```sh
teuet dossier add --kr <KR_ID> --goal "Write a file and merge it" \
  --check '{"id":"probe-1","kind":"probe","spec":"true","required":true}' \
  --repo-target '{"repo_id":"<REPO_ID>","paths_hint":["delivery.txt"]}'
teuet node register --id local --runtime fake --repo <REPO_ID>
(umask 077; cat > "${TEUET_HOME:-$HOME/.teuet}/node.json") <<EOF
{"repo_roots": {"<REPO_ID>": "$(pwd)"},
 "runtimes": [{"name": "fake", "command": "$FAKE", "pool_id": "local", "models": ["low", "mid", "high"]}]}
EOF
teuet node run --node local
```

`node.json` in the ledger home holds the node's settings ([docs/SETUP.md](docs/SETUP.md#3-join-the-team)). `command` is the absolute path from the build above, and this shell's working directory is the checkout. `teuet dossier show <DOSSIER_ID>` lists the worker run (it is also under Running in `teuet now` while the lease is held), then the probe — no review round here: this dossier is complexity-S and `delivery.txt` is a small enough delivery (≤200 changed lines) that the reviewer is skipped ([SPEC §4.4](docs/SPEC.md)). A protected merge is undone by a revert, so the autonomy policy lets the node fast-forward `main` to that commit without asking; the published commit is verified (the same tree and command can reuse the probe result), and `teuet dossier show <DOSSIER_ID>` reaches `confirmed` with `confirm_basis` `probe`. When the policy does hold a merge, it opens an authorization Ask (see [Operating a dossier](#operating-a-dossier)).

Leave `TEUET_FAKE_MODE` unset for that path. Set it in the environment of `teuet node run` to see a run end another way: `noop` (exit without writing files); `quota`, `auth`, `environment`, and `failure` (report that error class on the run); `hang` (block until the run is cancelled); `growing_usage` (report increasing usage for up to 1,000 steps by default). The node still qualifies the runtime at startup with these. `no_session`, `write_ledger`, and `approval_prompt` instead make that startup qualification fail, which is how a misbehaving runtime is refused.

## Run a real runtime

Real adapters launch a vendor CLI (claude, codex, grok, agy) instead of the
fake runtime above. Build the adapter you want from this repository, or
download a prebuilt one from a release, and put the vendor CLI itself on
`PATH` with its credentials already configured — the adapter execs the CLI,
it does not sign you in. Full argv, wire protocol, and per-adapter notes are
in [plugins/runtime/README.md](plugins/runtime/README.md).

```sh
go build -o bin/teuet-runtime-claude ./plugins/runtime/claude
go build -o bin/teuet-runtime-codex ./plugins/runtime/codex
```

Register a node with the runtime and run it, naming models the vendor CLI
itself accepts — the adapter passes `models` straight through as a CLI flag
(`claude --model <model>`, `codex -m <model>`), so a placeholder tier like
`"mid"` fails rather than being translated. For claude, real model names:

```sh
teuet node register --id local --runtime claude --repo <REPO_ID>
(umask 077; cat > "${TEUET_HOME:-$HOME/.teuet}/node.json") <<EOF
{"repo_roots": {"<REPO_ID>": "$(pwd)"},
 "runtimes": [{"name": "claude", "command": "$(pwd)/bin/teuet-runtime-claude", "pool_id": "local", "models": ["sonnet", "opus"]}]}
EOF
teuet node run --node local
```

For codex, use a model name your installed `codex` CLI accepts in place of
`<codex-model>` (for example a specific Codex model id):

```sh
(umask 077; cat > "${TEUET_HOME:-$HOME/.teuet}/node.json") <<EOF
{"repo_roots": {"<REPO_ID>": "$(pwd)"},
 "runtimes": [{"name": "codex", "command": "$(pwd)/bin/teuet-runtime-codex", "pool_id": "local", "models": ["<codex-model>"]}]}
EOF
teuet node run --node local
```

Unless you declare a tier, teuet infers one from tokens
like `sonnet`/`opus`/`mini`/`pro` inside the name you give it (see
`internal/dispatch/routing.go`) only to apply tier floors and fallbacks. The
name still has to be one the vendor CLI accepts.

## Team mode quickstart

Team mode runs one L0 server with an authenticated HTTP listener; other machines join over HTTP as pull-only nodes. A single server runs on SQLite — `--pg` adds Postgres for leader election and read replicas (high availability), not required otherwise. For a containerized server exposed to remote collaborators (tunnel, edge auth, the two push models), see [docs/DEPLOY.md](docs/DEPLOY.md). Flags below match `teuet <cmd> --help`.

On the server machine:

```sh
# 1. Install the CLI (as above) and initialize the local home (the owner is the server's local operator)
teuet init --owner lead

# 2. Start L0 with an HTTP listener (SQLite is enough; --pg DSN, or TEUET_PG, only adds
#    Postgres for leader election and read replicas, for high availability)
#    The same address serves the API and the web UI. Put TLS in front of it for anything beyond a trusted network.
teuet serve --listen 0.0.0.0:8080 --cas-url http://server.example.com:8080

# 3. In another terminal on the server, mint a single-use join invite for a member
#    (local commands talk to the Unix socket; the raw token and a one-link join URL,
#    <server>/join#member=<member>&token=<token>, are printed once — hand that whole link to the teammate)
teuet token mint --invite --member guest --label "guest laptop"

# 4. Mint a human token for yourself to sign in to the web UI
teuet token mint --member lead --label "lead web"
```

On the second machine (needs network access to the server), or by opening
the join URL from step 3 in a browser, which walks through the same
commands per platform and has a block to hand straight to a coding agent —
see [docs/SETUP.md](docs/SETUP.md) for the same runbook written out:

```sh
# 5. Join with the invite. This registers the member and a pull-only node and saves a joined profile in the local home.
#    Add --repo REPO_ID=/path/to/checkout and --runtime NAME=COMMAND to declare repositories and runtimes.
(umask 077; cat > invite.token)  # paste the token, press Enter, then Ctrl-D
teuet join http://server.example.com:8080 --member guest --token-file invite.token

# 6. Run the node agent (--node defaults to the joined node)
teuet node run
```

`teuet join` already registers a node. To register another node from the server instead, run `teuet node register [--id ID] [--repo REPO_ID] [--runtime NAME] [--token-file PATH]` there (at least one `--repo` or `--runtime`). It writes a private node token file (default `<home>/nodes/<node>.token`) and prints the node. Start the agent with `teuet --server http://server.example.com:8080 --token-file <PATH> node run --node <NODE_ID>`.

Open `http://server.example.com:8080/` in a browser and paste the human token from step 4 into the sign-in dialog. It becomes an HttpOnly session cookie. `teuet team` shows the same Team projection from the CLI.

## Operating a dossier

See what needs you with `teuet now`; inspect one dossier, including its runs, with `teuet dossier show <dossier>`. Short IDs (last 8 characters) work everywhere.

**Authorizing a merge.** A protected merge proceeds when the autonomy policy allows it ([SPEC §9.10](docs/SPEC.md)). When the policy holds it (an unaccepted key-decision assumption, or the circuit breaker after an escaped defect), L0 opens an `authorization` Ask ("Authorize the protected merge to <target>?") with options `approve` and `deny`. Answer it:

```sh
teuet ask answer --ask <ASK_ID> --option approve   # or --option deny
```

Approving a delivery directly with `teuet approve <dossier>` (or `teuet reject <dossier> --reason ...`) also records your authorization. An Ask left unanswered keeps waiting.

**"L2 unavailable".** L2 is the coordinator tier, which plans and decides for a dossier. "L2 unavailable: no mid-tier pool" means no node is registered with a mid-tier pool, so nothing can coordinate the dossier. L2 is woken only by exceptions, such as a required probe that fails twice before the merge, a blocking review, or an inconclusive probe; a check with spec `false` is the quickest way to see it. L0 then escalates to you with a `product_tradeoff` Ask ("Retry the dossier?"). Fix the cause first: make a mid-tier pool available on a registered node (`teuet node register --runtime NAME`, or `--runtime NAME=COMMAND` on `teuet join`) and keep `teuet node run` going. Then answer `teuet ask answer --ask <ASK_ID> --option retry`.

**Why a run failed.** Each run records an outcome, `error_class`, and `error_message`. Read them from the dossier's `runs`:

```sh
teuet dossier show <dossier> --json
```

`teuet events` pages through the ledger events if you need the surrounding sequence.

## Beyond the quickstart

| Group | Commands |
|---|---|
| Audit | `finding ack\|act\|dismiss` decides a finding; `blind-sample review` records the weekly sample; `defect report` records a post-confirmation defect; `eval add` adds an evaluation case; `eval cold-start` scores a candidate lens against held-out cases and gates it onto the live brief; `efficiency` reads audit and cost health. [SPEC §5](docs/SPEC.md), [§13](docs/SPEC.md), [§14.1](docs/SPEC.md). |
| Self-improvement | `proposal show\|replay\|canary\|approve\|reject` advances a harness change; `genome export\|import` shares a `policy_pack` and `genome rollback` rolls back `router_state` or `policy_pack`; `evolution` reads that history; `calibrate` reports whether a default is binding. [SPEC §6](docs/SPEC.md), [Appendix A](docs/SPEC.md). |
| Team | `steer` directs a dossier; `say` sends an informational note to a dossier's active or next run; `verdict` and `verdict deny` record or deny a judgement; `grant add\|revoke` manages L3 pre-authorization; `l3 brief` is the continuity summary; `l3 journal set\|show` writes or reads the rotation journal; `l3 attention` records a hosted L3's pending-attention signal; `member set\|list` edits profiles; `goals` reads the objective tree and who waits on whom. [SPEC §2.4](docs/SPEC.md), [§2.7](docs/SPEC.md), [§7](docs/SPEC.md), [§9.2](docs/SPEC.md), [§9.7](docs/SPEC.md), [§14.1](docs/SPEC.md). |
| Recovery | `budget set` records the team's daily spend reference shown in `now` (cost never gates dispatch); `dossier fold` folds a cancelled or superseded dossier into its parent; `objective renumber` compacts Objective handles; `okr prune` lists or removes orphaned Objective/KR records; `alias set` sets or clears a short alias; `deadman` checks the daily digest; `snapshot export` writes an allowlisted snapshot; `side-effect resolve` records an irreversible outcome; `node retire` removes a node. [SPEC §2.6](docs/SPEC.md), [§4.10](docs/SPEC.md), [§8](docs/SPEC.md), [§10.1](docs/SPEC.md), [§14.3](docs/SPEC.md). |

Fields that show up on `teuet dossier show`, `teuet now`, and `teuet metrics`:

- `waiting_on` is derived visibility, not a state: `none`, `deps`, `node`, `quota`, `budget`, `l2`, `l3`, `human`, `time`, or `external` ([SPEC §2.1](docs/SPEC.md), [§3.2](docs/SPEC.md)).
- `complexity_tier` is `S`, `M`, or `L`, declared or derived at creation ([SPEC §4.3](docs/SPEC.md), [§4.4](docs/SPEC.md), [Appendix A](docs/SPEC.md)).
- The genome is `router_state` (chosen per run) plus `policy_pack` (pinned on the dossier as `policy_pack_ver`). A new ledger seeds `router-v1` and `policy-v1` ([SPEC §6.1](docs/SPEC.md)).
- An L3 token is what a supervisor session uses to steer and to relay verdicts. `teuet l3 brief` is the deterministic summary for resuming that session ([SPEC §1.2](docs/SPEC.md), [§9.2](docs/SPEC.md)).
- Cold start is the period before automatic change: auditor lenses are scored on held-out history first, and evolution stays in shadow before auto-promotion. Until a complexity tier has 10 measured samples, run cost estimates use fixed tier defaults ([SPEC §5.7](docs/SPEC.md), [§6.11](docs/SPEC.md), [§10.1](docs/SPEC.md)).
- `quota_sharing` is a node declaration, `own_only` (the default) or `team_pool` ([SPEC §9.3](docs/SPEC.md)).
- A pull-only node pulls leases from L0 and does not accept pushed work. `teuet join` registers one ([SPEC §7.7](docs/SPEC.md), [§11.1](docs/SPEC.md)).
- Metric names from `teuet metrics`: `active_corrections_per_confirmed`, `human_interventions_per_confirmed`, `post_confirmation_defect_rate`, `ask_response_median_seconds`, `ask_response_p95_seconds`, `linkage_rate`, `backfill_rate`, `expired_unclaimed_rate`, `cost_per_confirmed_dossier`, `meta_overhead_share`, and `core_object_count` ([SPEC §13](docs/SPEC.md)).
- `teuet efficiency` reports audit and cost health instead, under its own names: `ai_decision_overturn_rate` and `active_global_rule_count` by the same names, plus audit health rows labeled `precision`, `catch_rate`, `findings_per_100`, and `wrong_share` (the share of reviewed confirmed items that a reviewer of another vendor judges wrong, with its 95 percent interval).

## Documents

| Document | What it is |
|---|---|
| [docs/DESIGN.md](docs/DESIGN.md) | The architecture, figure first: motivation, concepts, the three loops, collaboration, visibility, design decisions, roadmap. |
| [docs/SPEC.md](docs/SPEC.md) | The normative specification: objects and fields, state transitions, protocols, algorithms, metrics, and every default (Appendix A). |
| [docs/SETUP.md](docs/SETUP.md) | Joining a team as a numbered runbook, each step with a verify command and the expected output — written for an agent to follow unattended. The `/join` page a teammate opens from an invite link walks through the same steps interactively. |
| [docs/ROADMAP.md](docs/ROADMAP.md) | What is built, what is next, and the exit criteria for each remaining milestone. |
| [docs/notes/](docs/notes/) | Design rationale for individual features. Figures for DESIGN.md live in `docs/figures/` (HTML source with a PNG render). |

## Troubleshooting

- **"L2 unavailable".** No registered node has a mid-tier pool, so nothing can coordinate the dossier. Add one (`teuet node register --runtime NAME`), keep `teuet node run` going, then `teuet ask answer --ask <ASK_ID> --option retry`.
- **Merge authorization Ask.** The autonomy policy held a protected merge. Answer with `teuet ask answer --ask <ASK_ID> --option approve` (or `--option deny`); `teuet approve <dossier>` also records it.
- **Stale node.** A node with no heartbeat for one lease TTL (120 s) is marked lost and leases no work. Restart `teuet node run` on it; a fresh heartbeat clears the mark. Check the result with `teuet team`.
- **"several repositories are registered" when adding a dossier.** Name the target with `--repo-target`, or pass `--no-repo` for an item without an outside target: it delivers files and ends with its review and checks.
- **Ask with root cause `merge_scope_rejected:`.** The broker rejected the credential scope of the merge. Fix the repository, action or branch grant, then revise the goal to try again.
- **`budget_remaining_usd`.** Cost is observe-only: this is the remaining dollars of the team's rolling 24 h spend reference, shown for visibility only, and it never gates dispatch or holds a dossier. Meta and shadow runs are excluded from the total.

## License

[Apache-2.0](LICENSE)
