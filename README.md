<p align="center"><img src="docs/assets/logo.png" alt="teuet" width="360"></p>

# teuet — a white-box superagent for long-running, self-supervised work

`teuet` turns Claude, Codex, Grok, Agy or other CLI agents into one superagent. Give it a goal and it plans, assigns and confirms the work, shows each step live and learns from the results. One static Go binary runs on a laptop or a team server.

**Live demo (read-only):** https://teuet-demo.binacs.space — the real ledger of the fleet that builds teuet, refreshed every 10 minutes.

## What it is

- **Superagent:** People set goals and priorities. L3 supervisors split key results into work items. Stateless L2 coordinators handle exceptions. L1 workers and reviewers run in sandboxes, chosen by model tier, reasoning effort and node capabilities.
- **Long-running, self-supervised:** The deterministic L0 kernel alone writes state and never calls a model. Ordinary Git deliveries land on the working branch as checks and review begin. These decide whether to confirm the item. Audits can finish later. See [SPEC §4.9](docs/SPEC.md#49-merge-coordination-and-multi-repo).
- **White-box:** Every goal, item, decision, piece of evidence, and code change is visible live across Work, Activity, Fleet, and Insights — plus a read-only public demo mode.
- **Recursive self-improvement:** Audits and human corrections turn recurring failures into harness proposals. A proposed rule is compared on half of the new items before it stays, other changes wait for approval, and one command rolls back.

> **Status:** Current release: v0.13.0. The CLI implements the local ledger, fleet execution, audit, evolution, and team mode. Real-use proof is still maturing, so expect rough edges and breaking changes before 1.0; see [docs/ROADMAP.md](docs/ROADMAP.md). To run a shared server for remote collaborators, see [docs/DEPLOY.md](docs/DEPLOY.md).

| Role | claude | codex | grok | agy | Other CLI |
| --- | --- | --- | --- | --- | --- |
| L1 worker and reviewer | Included adapter | Included adapter | Included adapter | Included adapter | Supply an adapter |
| L2 coordinator | Included adapter | Included adapter | Included adapter | Included adapter | Supply an adapter |
| Hosted L3 | Automatic setup, direct launch | Automatic setup, direct launch | Manual `host_l3`, direct launch | Manual `host_l3`, direct launch | Manual `host_l3`, compatible interactive launch |
| Standalone L3 | Terminal | Terminal | Terminal | Terminal | Terminal |

Register L1 and L2 adapters in the node's `runtimes`. L0 routes L2 to an
eligible pool with a mid-tier or stronger model. To select a CLI for L2,
offer models at those tiers only in that CLI's pools. Item `not:` rules also
exclude pools from the coordinator run that reads those items. See the
[adapter contract](plugins/runtime/README.md) and [routing rules](docs/SPEC.md#43-how-an-item-gets-its-agent).
A supervisor works from a terminal with the `teuet` command. See the
[supervisor guide](docs/L3.md) for hosting and standalone setup.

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

Teuet creates an item in the project space and follows it through confirmation or until it stops.
Add `--check 'COMMAND'` to test the delivery or `--detach` to queue it for a background service.
Registered targets restrict where items can land. People can still write to branches directly with Git.
See [Working and release branches](docs/SETUP.md#working-and-release-branches).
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

`node.json` in the ledger home holds the node's settings ([Node configuration](docs/DEPLOY.md#node-configuration)). Inspect runs, review and checks with `teuet show ITEM`, using the item ID. `teuet do` always adds a required `review` check, and `TEUET_FAKE_OUTPUT` supplies the answer of the fake reviewer. Run `unset TEUET_HOME` to return to your own ledger.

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

One L0 server serves pull-only nodes over authenticated HTTP. It keeps the ledger in SQLite or, with `--pg`, in Postgres for standby and read replicas. See [Deployment](docs/DEPLOY.md) for containers and remote access.

On the server machine:

```sh
# 1. Install the CLI and set TEUET_HOME to a fresh directory if you ran the quickstart here.
teuet init --owner lead

# 2. Start L0. Use TLS outside a trusted network. For Postgres use --pg or TEUET_PG.
teuet serve --listen 0.0.0.0:8080 --cas-url http://server.example.com:8080

# 3. Create and push integration, then register it in another terminal.
teuet repo add --path /path/to/checkout --target "integration:git=ssh://git@example.invalid/team/project.git#integration"
```

Use the printed ID in each Git item with `--repo-target '{"repo_id":"<REPO_ID>","branch":"integration"}'`.
Keep release branches out of the target list. Use the committed ref from `teuet show ITEM` to pick a release candidate.
Confirm every item in the range and run the full checks on that exact commit before you fast-forward the release branch. See the [worked example](docs/SETUP.md#working-and-release-branches).

[Ask your supervisor to invite a teammate](docs/SETUP.md#join-a-team). The member joins this shared server and has their
own supervisor for their own work. [Running items of teammates](docs/SETUP.md#run-items-of-teammates) is an option, off by default. Check that the invitation
`<server>/join#member=<member>&token=<token>` uses an address the member can reach.

The server stores all artifacts in the `cas` directory of its own home.
`--cas-url` in step 2 is the address of that L0 server as the other machines
reach it: their nodes upload artifacts there over HTTP. To keep artifacts in an
S3-compatible store instead, give `--cas-url s3://BUCKET[/PREFIX]`; see
[Deployment](docs/DEPLOY.md#artifacts-in-s3).

Open `http://server.example.com:8080/` and sign in with your own joined profile's
[human credential](docs/DEPLOY.md#joined-credentials). The browser gets an
HttpOnly session cookie. `teuet team` shows the same Team projection from the CLI.

## Operating a dossier

See what needs you, what your supervisor settles, and why work stopped with `teuet status`; inspect one or more dossiers, including their runs timeline and check results, with `teuet show <dossier> ...` (`--all` for the full goal and history). Short IDs (last 8 characters) work everywhere. Without a server, `teuet status` and every answer need a running `teuet do` or `teuet watch` in another terminal.


## Beyond the quickstart

| Group | Commands |
|---|---|
| Audit | `finding ack\|act\|dismiss` decides a finding; `blind-sample review` records the weekly sample; `defect report` records a post-confirmation defect; `branch checks` reports the result of an outside CI for a landed commit; `eval add` adds an evaluation case for `proposal replay`; `efficiency` reads audit and cost health. [SPEC §5](docs/SPEC.md), [§13](docs/SPEC.md), [§14.1](docs/SPEC.md). |
| Self-improvement | `rules` lists the rules and their comparisons; `rule add\|again\|keep\|drop\|rollback` manages them; `proposal show\|replay\|approve\|reject` advances a harness change; `genome export\|import` shares a `policy_pack` and `genome rollback` rolls back `router_state` or `policy_pack`; `evolution` reads that history; `calibrate` reports whether a default is binding. [SPEC §6](docs/SPEC.md), [Appendix A](docs/SPEC.md). |
| Team | `steer` directs a dossier; `say` sends an informational note to a dossier's active or next run; `verdict` and `verdict deny` record or deny a judgement; `grant add\|revoke` manages L3 pre-authorization; `l3 brief` is the continuity summary; `l3 journal set\|show` writes or reads the rotation journal; `l3 attention` records a hosted L3's pending-attention signal; `member set\|list` edits profiles; `goals` reads the objective tree and who waits on whom. [SPEC §2.4](docs/SPEC.md), [§2.7](docs/SPEC.md), [§7](docs/SPEC.md), [§9.2](docs/SPEC.md), [§9.7](docs/SPEC.md), [§14.1](docs/SPEC.md). |
| Recovery | `budget set` records the team's daily spend reference in the JSON of `teuet status` (cost never gates dispatch); `dossier fold` folds a cancelled or superseded dossier into its parent; `objective renumber` compacts Objective handles; `okr prune` lists or removes orphaned Objective/KR records; `deadman` watches the server from another machine and reports an outage; `side-effect resolve` records an irreversible outcome; `node retire` removes a node. [SPEC §2.6](docs/SPEC.md), [§4.10](docs/SPEC.md), [§8](docs/SPEC.md), [§10.1](docs/SPEC.md). |

Fields that show up on `teuet show ITEM`, `teuet status`, and `teuet metrics`:

- `waiting_on` is derived visibility, not a state: `none`, `deps`, `node`, `quota`, `budget`, `l2`, `l3`, `human`, `time`, or `external` ([SPEC §2.1](docs/SPEC.md), [§3.2](docs/SPEC.md)).
- `complexity_tier` is `S`, `M`, or `L`, declared or derived at creation ([SPEC §4.3](docs/SPEC.md), [§4.4](docs/SPEC.md), [Appendix A](docs/SPEC.md)).
- The genome is `router_state` (chosen per run) plus `policy_pack` (pinned on the dossier as `policy_pack_ver`). A new ledger seeds `router-v1` and `policy-v1` ([SPEC §6.1](docs/SPEC.md)).
- An L3 token is what a supervisor session uses to steer and to relay verdicts. `teuet l3 brief` is the deterministic summary for resuming that session ([SPEC §1.2](docs/SPEC.md), [§9.2](docs/SPEC.md)).
- Cold start is the period before automatic change. Learned routing only records until `teuet autonomy set --learned-routing on`. Until a complexity tier has 10 measured samples, run cost estimates use fixed tier defaults ([SPEC §6.11](docs/SPEC.md), [§10.1](docs/SPEC.md)).
- A machine runs only items of its own member (`quota_sharing` is `own_only`). `teuet setup --serve-team yes|no` switches running items of teammates with its quota (`team_pool`) ([SPEC §9.3](docs/SPEC.md)).
- A pull-only node pulls leases from L0 and does not accept pushed work. `teuet join` registers one ([SPEC §7.7](docs/SPEC.md), [§11.1](docs/SPEC.md)).
- Metric names from `teuet metrics`: `active_corrections_per_confirmed`, `human_interventions_per_confirmed`, `post_confirmation_defect_rate`, `ask_response_median_seconds`, `ask_response_p95_seconds`, `linkage_rate`, `cost_per_confirmed_dossier`, and `meta_overhead_share` ([SPEC §13](docs/SPEC.md)).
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
- **Stale node.** A node with no heartbeat for one lease TTL (120 s) is marked lost and leases no work. Restart `teuet node run` on it; a fresh heartbeat clears the mark. Check the result with `teuet team`.
- **"several repositories are registered" when adding a dossier.** Name the target with `--repo-target`, or pass `--no-repo` for an item without an outside target: it delivers files and ends with its review and checks.
- **Ask with root cause `merge_scope_rejected:`.** A node of an earlier version refused the merge. Update the node, then revise the goal to try again.
- **`budget_remaining_usd`.** Cost is observe-only: this is the remaining dollars of the team's rolling 24 h spend reference, shown for visibility only, and it never gates dispatch or holds a dossier. Meta and shadow runs are excluded from the total.

## License

[Apache-2.0](LICENSE)
