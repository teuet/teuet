# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

- Experimental: `teuet repo add --publish-to <publisher>=<target>` publishes
  reviewed deliveries to an external system and confirms them after the landed
  content was compared.
- Grant scope `acceptance` (with optional `except <name>,...`) lets a
  supervising L3 satisfy required human and `spot_check` checks; any existing
  grant already stored with scope text `acceptance` becomes effective with this
  release.
- Runtime and notifier handshakes require exactly `1.0`. The Go HTTP client
  requires `contract_version: 4` on versioned views.
- Breaking: the unused per-run cost cap is removed. Runs no longer carry
  `cost_cap_usd`, runtime `start` requests no longer send it, the Claude adapter
  no longer passes `--max-budget-usd` or declares `provider_cost_cap`, and
  receipts with error class `cost_cap` are rejected. Token and wall-time limits
  and cost reporting are unchanged.
- Breaking: `node.json` is the only place for the settings of a node. The setting
  flags of `node run` and `node doctor`, their own `--server` and `--token-file`,
  `TEUET_NODE_TOKEN`, and `runtimes` and `repo_roots` in `remote.json` are
  refused or ignored. `--host-l3` takes no value and reads `host_l3` from the
  file, and its service is named `teuet-node-l3`. [docs/SETUP.md](docs/SETUP.md#move-old-flags-to-nodejson)
  lists the one-time change.

## [0.1.0] - 2026-12-19

First public release. teuet is a single static Go binary: a white-box orchestrator for a
fleet of agents, built around one deterministic writer and one audited ledger.
The mechanisms below are in place; what remains is proof that they hold in daily use (see `docs/ROADMAP.md`).

### Added

- **Ledger and observer.** An L0 kernel as the sole writer over five core
  objects, with every mutation committed alongside its audit trail in one
  transaction; Git observation, an unclaimed-work queue, a "Now" view, and
  baseline metrics.
- **Fleet execution.** Pull-based dispatch across nodes, runtime adapters, a
  credential broker, dead-man sweeps, stateless L2 coordinators, sandboxed L1 workers and reviewers, a merge
  queue, token and wall-time limits, and an inbox.
- **Self-review and evolution.** Drift detectors, an auditor, a genome
  (router state and policy packs), a replay → shadow → canary promotion funnel,
  and Goals, Efficiency, and Evolution views.
- **Team mode.** Postgres-backed storage with leader election, an S3
  content-addressed store, an authenticated HTTP API, `teuet join`, and a Team
  view.
- **Hardening and the evolution loop in use.** A plugin protocol, policy-pack
  archives, meta-role budgets and run caps, derived complexity tiers, mutation
  checks, telemetry calibration, side-effect identity, and node retirement.
- **Consolidation.** The spec audited against the code, a kernel review for
  removal, a README a fresh install can follow, CAS retention, a bounded merge
  retry, and a pre-live audit gate.
- **Redesigned web UI.** A browser interface served from the same address as the
  API, with English and Chinese localization. Work is a three-level Objective →
  Key Result → item tree with an outline and live stage track. The Detail panel
  leads with a six-stage pipeline rail (build, verify, review, audit, merge,
  confirm). Activity is one grouped, titled, filterable feed of landed deliveries
  and human decisions. Fleet is an infrastructure-only view of nodes, pools, and
  repositories with one reason per gap. Insights merges cost and evolution into
  one Efficiency/Evolution switch with deltas and metric rows.
- **Concurrent node execution.** A node runs up to `--concurrency` ordinary leases plus dedicated merge slots at
  once, and each run is bounded by a wall-clock budget (`run_wall_exceeded`).
- **Post-merge verification and `fail_on_base`.** An acceptance check can
  declare `fail_on_base`: the verifier proves a delivered fix actually fixes
  something by running it against the base revision (expecting failure) before
  accepting the delivery's own run. Verification derives that base from the
  delivery's first parent and re-proves fix-forward against the first merge,
  not the latest; a missing base holds the release instead of guessing, and a
  post-merge probe failure retries once before flagging L3 rather than
  reworking.
- **Asks that act when answered.** Owner and L3 decisions on a rework-cap
  retry/cancel, a wake-budget hold, an escalate-intent hold, or a post-merge
  regression now take effect the moment they're answered, instead of only
  being recorded for later. Key Results with landed work and nothing open
  surface correctly in what needs your attention.
- **Node lifecycle.** A node drains its in-flight runs on SIGTERM instead of
  killing them, and `teuet node doctor` checks a joining machine's environment
  before it takes work.
- **Runtime adapters for current vendor CLIs.** The codex and agy adapters
  match their CLIs' current argv and session-resume shapes (codex's
  `--skip-git-repo-check` and `danger-full-access` sandbox so commits work in
  linked worktrees; agy's nested `result` stream event).
- **Approach reporting.** A worker's brief asks for an Approach heading;
  real-runtime adapters extract it, and the node carries the reported
  Approach onto the run's receipt and attempt for review.
- **Release infrastructure.** `make build`, `test`, `test-race`, `lint`, and
  `cross` targets; a GitHub Actions CI workflow (gofmt, vet, build, test,
  `-race`, cross-compile, and a Postgres integration job); and contributor,
  security, and release documentation.
- A "Run a real runtime" section in the README showing how to point a node at
  a real model-backed adapter.

### Changed

- **Honest progress semantics (SPEC §2.6.2).** Objective and Key Result progress
  is computed from what has actually landed: a landed item never counts as
  stuck, and a dossier's figures can't overstate work that isn't done.
- **Policy proposal replay and shadowing.** Offline replay scores guardrail
  coverage by pattern-tag overlap instead of mere presence, closing a gap
  where an unrelated guardrail could look like coverage. Shadow pairing now
  follows the proposal's own layer and stops on every exit path, so a
  revoked or superseded proposal can't keep shadowing after it should have
  ended.

### Fixed

- An idle `teuet serve` no longer rewrites its SQLite ledger on every scan. An
  unchanged repository scan refreshes scan freshness without an audit event or
  outbox row; the ledger syncs at WAL checkpoints (`synchronous=NORMAL`) instead
  of on every commit; and outbox rows older than 30 days are pruned, while audit
  history is kept.
- Merge-conflict rework names the real git commit it conflicted against,
  instead of an internal artifact hash, and skips a reviewer pass that would
  be a no-op.
- A state transition no longer leaves a stale `waiting_on: l3`: a human reject
  now correctly sends a delivery to rework instead of stranding it behind a
  cleared fleet wait.
- A node-environment hold releases itself on a fresh verifier run, every 30
  minutes, and on reactivation, instead of needing a manual clear.

[0.1.0]: https://github.com/teuet/teuet/releases/tag/v0.1.0
