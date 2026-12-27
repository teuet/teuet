<p align="center"><img src="docs/assets/logo.png" alt="teuet" width="360"></p>

# teuet — a white-box superagent for long-running, self-supervised work

`teuet` turns a fleet of coding agents — Claude, Codex, Grok, Agy, or any CLI agent — into one superagent: give it a goal, and it plans, dispatches, verifies, merges, and confirms the work on its own, shows every step as it happens, and improves its own harness from evidence. It ships as one static Go binary, from a solo developer's laptop to a team's shared server.

**Live demo (read-only):** https://teuet-demo.binacs.space — the real ledger of the fleet that builds teuet, refreshed every 10 minutes.

## What it is

- **Superagent:** Humans set OKRs and priorities, L3 supervisors break KRs into dossiers, stateless L2 coordinators handle exceptions, and L1 workers and reviewers of any vendor are routed by declared capability (tier, reasoning effort, and node capabilities). Each L1 run uses one sandbox. Workers produce artifacts and reviewers critique them.
- **Long-running, self-supervised:** A deterministic L0 kernel is the sole state writer and never calls a model; deliveries are probed, cross-vendor reviewed when required, audited, and merged by exact commit SHA; failures retry, re-route, or stop with a stated reason, asking humans only for real decisions.
- **White-box:** Every goal, item, decision, piece of evidence, and code change is visible live across Work, Activity, Fleet, and Insights — plus a read-only public demo mode.
- **Recursive self-improvement:** Audits and human corrections turn recurring failures into harness proposals. A proposed rule is compared on half of the new items before it stays, other changes wait for approval, and one command rolls back.

> **Status:** Current release: v0.8.0. The CLI implements the local ledger, fleet execution, audit, evolution, and team mode. Real-use proof is still maturing, so expect rough edges and breaking changes before 1.0; see [docs/ROADMAP.md](docs/ROADMAP.md). To run a shared server for remote collaborators, see [docs/DEPLOY.md](docs/DEPLOY.md).

## Requirements

- Go 1.27.5 (`go.mod`)
- git 2.30 or newer
- Postgres 16 or newer, optional, for a standby server

## Engineering principle

Simple, elegant, clear — above everything else. Few concepts, one writer, one code path per behavior, and observed weight (`make size` reports it; it is not a quota): every review asks first what can be deleted. See `AGENTS.md`.

## Install

The project runs teuet on Linux (amd64 and arm64). Releases include macOS
binaries for amd64 and arm64 that are built and format-checked, but nobody on
the project has run them on a Mac yet, and reports are welcome through
[GitHub issues](https://github.com/teuet/teuet/issues).

**New:** Windows 11 (amd64 and arm64) can run a native worker node.
Follow the [Windows 11 setup](docs/SETUP.md#windows-11-worker).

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

From a Git checkout with at least one commit, with teuet and an authenticated agent CLI installed, run

```sh
teuet do "show an error message on the login page"
```

Teuet selects the project space, creates an item, and follows it through review
and merge. Add `--check 'COMMAND'` to verify the delivery, or `--detach` to leave
it queued for a background service. The command prints how to inspect the result.
From then on teuet protects the branches of the checkout and refuses your own
direct commits there; see
[Protected branches](docs/SETUP.md#protected-branches-in-your-checkout).
For team invitations and configuration, see [Setup](docs/SETUP.md).

A fresh dossier shows `waiting_on: none` (or `node`, once dispatch finds no
eligible machine). An exhausted token or wall-time cap can hold new runs.

## Try it without a real model

`plugins/runtime/fake` is a runtime with no model. It writes `delivery.txt` and commits in the leased worktree, so you can see a run, a review, a merge, and a probe. Real adapters (claude, codex, grok, agy) are documented in [plugins/runtime/README.md](plugins/runtime/README.md).

The release archive does not contain the fake runtime. Build it from the source of your
release (`teuet version` prints it). This needs Go:

```sh
git clone --branch vX.Y.Z https://github.com/teuet/teuet && cd teuet
go build -o bin/teuet-runtime-fake ./plugins/runtime/fake
FAKE=$(pwd)/bin/teuet-runtime-fake
```

In a scratch Git checkout with a first commit on `main`, with a ledger of its own:

```sh
export TEUET_HOME=$(mktemp -d)
(umask 077; cat > "$TEUET_HOME/node.json") <<EOF
{"runtimes": [{"name": "fake", "command": "$FAKE", "models": ["low", "mid", "high"]}]}
EOF
export TEUET_FAKE_OUTPUT="$(printf 'Reviewed delivery.txt:1.\nReview-Disposition: approve')"
teuet do --check 'test -s delivery.txt' "Write a file and merge it"
```

`node.json` in the ledger home holds the node's settings ([Node configuration](docs/DEPLOY.md#node-configuration)). The command follows the item until it is merged and prints how to inspect it with `teuet show`, which lists the runs, the review and the probe. `teuet do` always adds a required `review` check, and `TEUET_FAKE_OUTPUT` supplies the answer of the fake reviewer. A protected merge is undone by a revert, so the autonomy policy lets the node fast-forward `main` without asking. When the policy does hold a merge, it opens an authorization Ask (see [Operating a dossier](#operating-a-dossier)). Run `unset TEUET_HOME` to return to your own ledger.

Leave `TEUET_FAKE_MODE` unset for that path. Set it in the environment of `teuet do` to see a run end another way: `noop` (exit without writing files); `quota`, `auth`, `environment`, and `failure` (report that error class on the run); `hang` (block until the run is cancelled); `growing_usage` (report increasing usage for up to 1,000 steps by default). The node still qualifies the runtime at startup with these. `no_session`, `write_ledger`, and `approval_prompt` instead make that startup qualification fail, which is how a misbehaving runtime is refused.

## Run a real runtime

Real adapters launch a vendor CLI (claude, codex, grok, agy) instead of the
fake runtime above. Put the vendor CLI on `PATH` with its credentials already
configured: the adapter execs the CLI, it does not sign you in. A release
installs the adapters. From source, build the ones you want and put `bin` on
`PATH`:

```sh
go build -o bin/teuet-runtime-claude ./plugins/runtime/claude
go build -o bin/teuet-runtime-codex ./plugins/runtime/codex
```

`teuet do` finds them and writes them to `node.json` beside the ledger whose
path it prints. To choose the models, set `models` there:

```json
{"name": "claude", "command": "teuet-runtime-claude", "models": ["sonnet", "opus"]}
```

Name models the vendor CLI itself accepts. The adapter passes them straight
through (`claude --model <model>`, `codex -m <model>`), so a placeholder tier
like `"mid"` fails. Full argv, wire protocol, and per-adapter notes are in
[plugins/runtime/README.md](plugins/runtime/README.md).

Unless you declare a tier, teuet infers one from tokens
like `sonnet`/`opus`/`mini`/`pro` inside the name you give it (see
`internal/dispatch/routing.go`) only to apply tier floors and fallbacks. The
name still has to be one the vendor CLI accepts.

## Team mode quickstart

Team mode runs one L0 server with an authenticated HTTP listener; other machines join over HTTP as pull-only nodes. The ledger is a SQLite file in the home of the server, so nothing else has to run; `--pg` keeps it in Postgres instead, for a standby server and read replicas. For a containerized server exposed to remote collaborators (tunnel, edge auth, the two push models), see [docs/DEPLOY.md](docs/DEPLOY.md). Flags below match `teuet <cmd> --help`.

On the server machine:

```sh
# 1. Install the CLI (as above) and initialize the local home (the owner is the server's local operator).
#    After the quickstart on this machine, set TEUET_HOME to a new directory first
teuet init --owner lead

# 2. Start L0 with an HTTP listener (--pg DSN, or TEUET_PG, only for Postgres).
#    The same address serves the API and the web UI. Put TLS in front of it for anything beyond a trusted network.
teuet serve --listen 0.0.0.0:8080 --cas-url http://server.example.com:8080

# 3. In another terminal on the server, register the server's checkout of the repository.
#    A teammate's checkout is recognized by the same `origin` URL. When it has none, or a local path,
#    the teammate joins with --repo ID=/path/to/checkout and the ID printed here
teuet repo add --path /path/to/checkout

# 4. Mint a single-use join invite for a member
#    (local commands talk to the Unix socket; the raw token and a one-link join URL,
#    <server>/join#member=<member>&token=<token>, are printed once — hand that whole link to the teammate)
teuet token mint --invite --member guest --label "guest laptop"

# 5. Mint a human token for yourself to sign in to the web UI
teuet token mint --member lead --label "lead web"
```

On the second machine, run `teuet join` from the team's checkout and paste
the invitation link at the hidden prompt. The command configures the agent
CLIs, protects the registered checkout, starts the background service, and
checks that the machine is ready. See [Setup](docs/SETUP.md).

The server stores all artifacts in the `cas` directory of its own home.
`--cas-url` in step 2 is the address of that L0 server as the other machines
reach it: their nodes upload artifacts there over HTTP. To keep artifacts in an
S3-compatible store instead, give `--cas-url s3://BUCKET[/PREFIX]`; see
[Deployment](docs/DEPLOY.md#artifacts-in-s3).

Open `http://server.example.com:8080/` in a browser and paste the human token from step 5 into the sign-in dialog. It becomes an HttpOnly session cookie. `teuet team` shows the same Team projection from the CLI.

## Operating a dossier

See what needs you, what stopped and why with `teuet status`; inspect one or more dossiers, including their runs timeline and check results, with `teuet show <dossier> ...` (`--all` for the full goal and history). Short IDs (last 8 characters) work everywhere. Without a server, `teuet status` and every answer need a running `teuet do` or `teuet watch` in another terminal.

**Authorizing a merge.** A protected merge proceeds when the autonomy policy allows it ([SPEC §9.10](docs/SPEC.md)). When the policy holds it (an unaccepted key-decision assumption, or the circuit breaker after an escaped defect), L0 opens an `authorization` Ask ("Authorize the protected merge to <target>?") with options `approve` and `deny`. Answer it:

```sh
teuet ask answer --ask <ASK_ID> --option approve   # or --option deny
```

Approving a delivery directly with `teuet approve <dossier>` (or `teuet reject <dossier> --reason ...`) also records your authorization. An Ask left unanswered keeps waiting. Reopening a landed item counts as an escaped defect: for 24 hours, merges that change one of the same files ask you first, unless every command check they require has passed. Where the changed files are not recorded, the paths named for the item count.

**"L2 unavailable".** L2 is the coordinator tier, which plans and decides for a dossier. "L2 unavailable: no mid-tier pool" means no node is registered with a mid-tier pool, so nothing can coordinate the dossier. L2 is woken only by exceptions, such as a required probe that fails twice before the merge, a blocking review, or an inconclusive probe; a check with spec `false` is the quickest way to see it. L0 then escalates to you with a `product_tradeoff` Ask ("Retry the dossier?"). Fix the cause first: make a mid-tier pool available on a registered node (`teuet node register --runtime NAME`, or `--runtime NAME=COMMAND` on `teuet join`) and keep `teuet node run` going. Then answer `teuet ask answer --ask <ASK_ID> --option retry`.

**Why a run failed.** Each run records an outcome, `error_class`, and `error_message`. Read them under Runs:

```sh
teuet show <dossier>
```

`teuet events` pages through the ledger events if you need the surrounding sequence.

## Beyond the quickstart

| Group | Commands |
|---|---|
| Audit | `finding ack\|act\|dismiss` decides a finding; `blind-sample review` records the weekly sample; `defect report` records a post-confirmation defect; `eval add` adds an evaluation case for `proposal replay`; `efficiency` reads audit and cost health. [SPEC §5](docs/SPEC.md), [§13](docs/SPEC.md), [§14.1](docs/SPEC.md). |
| Self-improvement | `rules` lists the rules and their comparisons; `rule add\|again\|keep\|drop\|rollback` manages them; `proposal show\|replay\|approve\|reject` advances a harness change; `genome export\|import` shares a `policy_pack` and `genome rollback` rolls back `router_state` or `policy_pack`; `evolution` reads that history; `calibrate` reports whether a default is binding. [SPEC §6](docs/SPEC.md), [Appendix A](docs/SPEC.md). |
| Team | `steer` directs a dossier; `say` sends an informational note to a dossier's active or next run; `verdict` and `verdict deny` record or deny a judgement; `grant add\|revoke` manages L3 pre-authorization; `l3 brief` is the continuity summary; `l3 journal set\|show` writes or reads the rotation journal; `l3 attention` records a hosted L3's pending-attention signal; `member set\|list` edits profiles; `goals` reads the objective tree and who waits on whom. [SPEC §2.4](docs/SPEC.md), [§2.7](docs/SPEC.md), [§7](docs/SPEC.md), [§9.2](docs/SPEC.md), [§9.7](docs/SPEC.md), [§14.1](docs/SPEC.md). |
| Recovery | `budget set` records the team's daily spend reference in the JSON of `teuet status` (cost never gates dispatch); `dossier fold` folds a cancelled or superseded dossier into its parent; `objective renumber` compacts Objective handles; `okr prune` lists or removes orphaned Objective/KR records; `deadman` watches the server from another machine and reports an outage; `side-effect resolve` records an irreversible outcome; `node retire` removes a node. [SPEC §2.6](docs/SPEC.md), [§4.10](docs/SPEC.md), [§8](docs/SPEC.md), [§10.1](docs/SPEC.md). |

Fields that show up on `teuet show`, `teuet status`, and `teuet metrics`:

- `waiting_on` is derived visibility, not a state: `none`, `deps`, `node`, `quota`, `budget`, `l2`, `l3`, `human`, `time`, or `external` ([SPEC §2.1](docs/SPEC.md), [§3.2](docs/SPEC.md)).
- `complexity_tier` is `S`, `M`, or `L`, declared or derived at creation ([SPEC §4.3](docs/SPEC.md), [§4.4](docs/SPEC.md), [Appendix A](docs/SPEC.md)).
- The genome is `router_state` (chosen per run) plus `policy_pack` (pinned on the dossier as `policy_pack_ver`). A new ledger seeds `router-v1` and `policy-v1` ([SPEC §6.1](docs/SPEC.md)).
- An L3 token is what a supervisor session uses to steer and to relay verdicts. `teuet l3 brief` is the deterministic summary for resuming that session ([SPEC §1.2](docs/SPEC.md), [§9.2](docs/SPEC.md)).
- Cold start is the period before automatic change. Learned routing only records until `teuet autonomy set --learned-routing on`. Until a complexity tier has 10 measured samples, run cost estimates use fixed tier defaults ([SPEC §6.11](docs/SPEC.md), [§10.1](docs/SPEC.md)).
- `quota_sharing` is a node declaration, `own_only` (the default) or `team_pool` ([SPEC §9.3](docs/SPEC.md)).
- A pull-only node pulls leases from L0 and does not accept pushed work. `teuet join` registers one ([SPEC §7.7](docs/SPEC.md), [§11.1](docs/SPEC.md)).
- Metric names from `teuet metrics`: `active_corrections_per_confirmed`, `human_interventions_per_confirmed`, `post_confirmation_defect_rate`, `ask_response_median_seconds`, `ask_response_p95_seconds`, `linkage_rate`, `cost_per_confirmed_dossier`, `meta_overhead_share`, and `core_object_count` ([SPEC §13](docs/SPEC.md)).
- `teuet efficiency` reports audit and cost health instead, under its own names: `ai_decision_overturn_rate` and `active_global_rule_count` by the same names, plus audit health rows labeled `precision`, `catch_rate`, `findings_per_100`, and `wrong_share` (the share of reviewed confirmed items that a reviewer of another vendor judges wrong, with its 95 percent interval).

## Documents

| Document | What it is |
|---|---|
| [docs/DESIGN.md](docs/DESIGN.md) | The architecture, figure first: motivation, concepts, the three loops, collaboration, visibility, design decisions, roadmap. |
| [docs/SPEC.md](docs/SPEC.md) | The normative specification: objects and fields, state transitions, protocols, algorithms, metrics, and every default (Appendix A). |
| [docs/SETUP.md](docs/SETUP.md) | Starting work, joining a team, upgrades, and the settings of items, goals, branches and publication. |
| [docs/ROADMAP.md](docs/ROADMAP.md) | What is built, what is next, and the exit criteria for each remaining milestone. |
| [docs/notes/](docs/notes/) | Design rationale for individual features. Figures for DESIGN.md live in `docs/figures/` (HTML source with a PNG render). |

## Troubleshooting

- **"L2 unavailable".** No registered node has a mid-tier pool, so nothing can coordinate the dossier. Add one (`teuet node register --runtime NAME`), keep `teuet node run` going, then `teuet ask answer --ask <ASK_ID> --option retry`.
- **Merge authorization Ask.** The autonomy policy held a protected merge. Answer with `teuet ask answer --ask <ASK_ID> --option approve` (or `--option deny`); `teuet approve <dossier>` also records it.
- **Stale node.** A node with no heartbeat for one lease TTL (120 s) is marked lost and leases no work. Restart `teuet node run` on it; a fresh heartbeat clears the mark. Check the result with `teuet team`.
- **"several repositories are registered" when adding a dossier.** Name the target with `--repo-target`, or pass `--no-repo` for an item without an outside target: it delivers files and ends with its review and checks.
- **Ask with root cause `merge_scope_rejected:`.** A node of an earlier version refused the merge. Update the node, then revise the goal to try again.
- **`budget_remaining_usd`.** Cost is observe-only: this is the remaining dollars of the team's rolling 24 h spend reference, shown for visibility only, and it never gates dispatch or holds a dossier. Meta and shadow runs are excluded from the total.

## License

[Apache-2.0](LICENSE)
