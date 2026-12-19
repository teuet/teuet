# Roadmap

## The end state

The end state is the one in DESIGN §1–§3. In that state a team runs its real engineering work through the fleet every day. The fleet must have four properties together:

- Layered orchestration, so that many agents can work in parallel.
- A white box that tells each person what needs them, what is stuck, and whether the system is improving.
- An evolution loop that has improved the harness on evidence, and that can show it did.
- Process weight that stays low enough that using the fleet is faster than going around it.

Each phase in DESIGN §15 has an exit criterion that can be checked. The end state is reached when all four exit criteria hold in real use, not only in tests.

## Where we are

| Milestone | Delivered |
|---|---|
| M0 | Ledger and observer: L0 kernel, five core objects, transactional audit, Git observation, unclaimed work, Now view, baseline metrics |
| M1 | Fleet execution: pull dispatch across nodes, runtime adapters, credential broker, dead-man sweeps, stateless L2 coordinators, sandboxed L1 workers and reviewers, merge queue, token and wall-time limits, inbox |
| M2 | Self-review and evolution: detectors, auditor, genome (router_state + policy_pack), replay → shadow → canary funnel, Goals, Efficiency and Evolution views |
| M3 | Team mode and the web UI: Postgres with leader election, S3 CAS, authenticated HTTP API, `join`, Team view |
| M4 | Team and release packaging: policy_pack archives, plugin protocol v1, hardening found by running teuet on itself |
| M5 | The evolution loop in real use: meta budget, bounded meta roles, run hard caps, derived complexity tiers, mutation check, two-node fleet (claude + grok) |
| M6 | Calibration from telemetry, side-effect identity, node retirement, and fixes for an adversarial review of M4–M5 |
| M7 | Consolidation: SPEC audited against the code; kernel review for removal; a README that a fresh install can follow; light-dossier spot-check batches, CAS retention, a merge retry bound, and the audit lens pre-live gate; fixes from running the fleet on itself |
| M8 | Live-loop building blocks (code): `teuet eval cold-start` for the audit lens pre-live gate, narrow routing-layer proposals for router changes beyond the step cap, observe-only cost, blocked-proposal reasons in the Evolution view, per-KR next milestone in the Goals view, a read-only Board view (a dense cell matrix: objective bands x KR rows x the kernel's lifecycle-state axis, one cell per dossier with the worker token on in-flight cells, confirmed folded to a count tile, and a peek of what a cell produced), protected merges published as a linear fast-forward by the node. The live-use exit below is not yet met |
| M8.1 | Operator ergonomics, worker method, fleet resilience, redesigned web UI, and release packaging (listed below) |

### Shipped in M8.1

**Operator visibility**
- Experiment validity gate reports "uninformative" instead of a false "no difference" when a canary candidate never fired.
- Non-parked waits report a derived detail naming the blocking ask, dependency, or hold.
- Every capped API list reports its true total and a `has_more` flag so truncated views never look complete.
- Contract test pins that the API serves each L0 view verbatim so the web UI and CLI show one shared fact.
- Inbox notifications carry server-built deep links, and shared snapshots redact by constructing an allowlisted summary rather than echoing raw records.
- `teuet say <dossier> "text"` sends a live message from a human or L3 to the dossier's active run: the node injects it into the running adapter when its runtime declares the optional `inject` capability, and otherwise (or once the run has ended) L0 folds it into the dossier's next run brief instead. Any reply rides the run's ordinary stream and shows beside its message in the Detail pane.

**Worker method & throughput**
- Method-carrying worker brief (self-verify acceptance checks, pin the exact commit SHA, drive required checks green) and matching review-finding-quality lens, both stored in `policy_pack` so the evolution loop can improve them.
- Concurrent lease-pulling worker slots on a single node via `teuet node run --concurrency N`.
- Runtime model capability declarations (tier, effort, and tags) so routing matches work to declared model capabilities.

**Verification & merge**
- Risk-tiered confirmation (docs/mechanical, code/config, irreversible) sets the evidence floor a delivery must clear before confirming.
- Post-merge verification re-runs `fail_on_base` probes against the merged tip, treating a missing base as inconclusive rather than a guessed pass.
- Answering an owner or L3 Ask releases its hold and acts on the answer instead of leaving the dossier stuck.

**Fleet resilience**
- Graceful node drain on SIGTERM/SIGINT stops claiming new leases while finishing in-flight runs, and `teuet node doctor` checks runtimes and tooling before taking work.
- Runtime pools track the runtimes a node actually serves and re-route lease losses within a bound instead of stranding work.
- Nodes start on any qualified runtime subset and requalify remaining runtimes in the background.
- `teuet node run --host-l3 '<json>'` keeps one L3 agent session alive for a member in a tmux window (plain child process without tmux), under an epoch-fenced hosting lease; a silent or exited session restarts as a fresh session with the latest L3 brief with exponential backoff, and three consecutive failed resumes raise a P0. A human may attach to the window and type to it directly at any time. Fleet shows each hosted member's L3: node, up-since, restarts, last wake.
- Hosted L3 attention signal (`teuet l3 attention --kind awaiting_approval|awaiting_input` or recent pane-tail classification): the node forwards the wait signal to L0 without ever answering prompts; after 5 min still waiting, L0 opens one P1 `authorization` Ask (`l3_attention:<member>`) with a Fleet deep link and `teuet node attach` command, closing it as answered once activity resumes.

**Web UI**
- Redesigned around a Work tree, item Detail pane, Activity, Fleet, Insights, and Board views.
- Per-delivery change summary in the Detail pane.
- Read-only viewer principal and `teuet serve --demo` public demo mode.
- SSE event stream sends keep-alive pings and re-checks caller authorization on each ping.

**Release**
- Tagged cross-compiled release build of `teuet` and its runtime adapters (`make release`, `docs/RELEASE.md`).

The core mechanisms in DESIGN §15 are implemented and exercised in drills. The code for milestones M0–M8.1 has landed. What remains is proof that the mechanisms work in sustained real use, which is the M8 exit criterion.

## Gaps against the exit criteria

| Phase exit criterion (DESIGN §15) | Status | Gap |
|---|---|---|
| P0: everyday development flows into the ledger with zero manual status entry | Partial | Only teuet itself has been dogfooded, and only in sessions. Daily work across a team's repositories does not yet flow through the ledger. |
| P1: end-to-end delivery plus fault drills | Met | — |
| P2: the auditor preempts real process drift; at least one evidence-gated policy_pack promotion and a safe rollback | Not met live | This has passed on ledger copies and in drills. No live finding has produced a promoted policy_pack yet. The router fast track is still in cold start until the end of its window. |
| P3: distributed multi-repo collaboration across heterogeneous nodes, with frictionless teammate onboarding on a shared genome | Partial | Heterogeneous nodes run, but both are on one machine and serve one repository. No outside teammate has joined, and 0.1.0 (`CHANGELOG.md`), the planned first public release, has not been tagged and published yet. |

M7 reviewed the kernel for removal: about 500 lines went, and the features above added about 1,100 (`make size` reports the current count).

SPEC marks behaviours that do not ship yet with "not yet implemented". Most are deliberate scope cuts for this release (for example: planning steers on a KR, denying a steer, CI/deploy/production-probe observers, a git push hook, and the controlled-comparison drill); the M8 live-use criteria are listed below.

## Remaining milestones

M8's live-use exit and M9 reach the end state. M10 is optional.

### M8 live-use exit: Live loops

The M8 code is in. What remains is running it for real, to validate the ledger and self-review loops in real use.

- Run every development task for teuet through teuet itself. Add at least one more repository, so that multi-repo routing and repository targets are exercised.
- Run the fleet in team mode on Postgres, with nodes on more than one machine that join over HTTP.
- Let the auditor and proposer run on real evidence. Promote at least one policy_pack through the full funnel with human approval, then roll it back safely. Observe the first router fast-track publication at the cold-start cutoff.
- Review the three primary metrics on real data each week: active corrections, escaped defects, and cost per confirmed dossier.
- Two SPEC gaps that blocked these loops are closed in code: an operator path (`teuet eval cold-start`) evaluates an audit lens against the pre-live gate (§5.7), and a router change beyond the step cap now becomes a narrow routing-layer `policy_pack` proposal through the normal funnel (§6.7). What remains on the router path is choosing the proposal's target weight from real evidence rather than a proposer run picking it.
- Cost is observe-only (§10.1): no dollar figure gates dispatch, downgrades a tier, or parks a dossier, so a fleet needs no `budget set` to run. Token, wall-time, rework, environment, merge-retry, and L2 wake bounds stop runaway work. The Objective `emergency` flag moves work ahead of ranked Objectives.

**Exit:** the P0 and P2 criteria hold live for at least two weeks. Calibration on the live ledger is reviewed by a human.

### M9: Team and open release

Meet the P3 exit criterion.

- Onboard a real teammate with `teuet join`, on their own machine, onto the shared genome.
- Version the visibility and plugin contracts that outside users depend on. (The project name is settled: `teuet`.)
- Release: tagged binaries, a release checklist, and a security baseline review covering tokens, redaction and the ref protection hook.

**Exit:** the P3 criterion holds live, and a public release is cut.

### M10 (optional): Migrate the existing fleet

Move an existing fleet's workloads onto teuet, one workload at a time, with the owner's approval at each step. This is the largest real-world test of whether using the fleet is faster than going around it.

### Backlog: visibility and operator ergonomics

Refinements observed while running the fleet on real work. Each adds at most a field, an enum value, a derived read, or a test — none adds a core object, a dossier state, or a subsystem. Ordered by value.

- **Goals view: owner and an honest ETA per KR.** The next-dossier milestone, its reason, and its blocker already show per KR (M8.1). Still missing: a named owner per KR, and an ETA derived from existing predictability metrics or marked `unavailable`.
- **`waiting_on` external and time parties.** A non-parked wait already carries a derived detail naming the blocking ask, dependency, or hold (M8.1). `WaitingOn` itself still only enumerates `deps`, `node`, `quota`, `budget`, `l2`, `l3`, and `human`; it has no `external` or `time` party for a wait with no internal cause.
- **Coverage-gap panel.** For each hour and timezone, whether a P0 Ask can actually be answered by someone — the one genuinely team-shaped ergonomics signal. (The existing coverage-gap list is a different thing: it reports which Now-view readings are stale or unavailable per K7, not staffing coverage.)
- **SSE connection caps.** The event stream already pings on a keep-alive interval and re-checks the caller's authorization on each ping (M8.1); it has no cap on concurrent connections per caller.

Explicitly out of scope: a layer-by-step board (a per-item step axis reintroduces the phase states SPEC §3.1 excludes), a capacity-remediation action ledger or an incident object (new core objects past the five-object budget), and a live file-tail surface (read replicas already give that property). The Board's Requirement, Design, and Feedback pipeline steps (SPEC §14.1) are not this: they add no dossier state and no column, and a row shows one only when it happened — a plan/design note exists, or a defect was reported.

### Backlog: worker method and throughput

A review of the operational orchestration layer found that dispatch, routing, independent review, exact-SHA protected merge, runtime adapters, L3 supervision, and detached pull-execution are already present, often in a stronger deterministic form. The method-carrying worker brief and intra-node concurrent leases that this review called for have since shipped (M8.1). One real gap and one optional addition remain; neither adds a core object, a dossier state, or a subsystem.

- **Stall-vs-wait detector refinement.** Teach the idle and loop detectors to distinguish a provider-accepted capacity wait or an active long build from a genuine stall before alerting, over data the kernel already records (broker queue and circuit state, run heartbeat age, lease age).
- *(optional)* **Declared disjoint write-sets.** Let a dossier declare exact disjoint write paths on its repository target instead of only a soft hint, so the kernel can confidently dispatch more genuinely-disjoint dossiers in one repository at once, tightening the existing path-overlap avoidance.

Explicitly out of scope here: an active, stateful exception-handler with a fast-path control loop (the deterministic verify → review → land → dispatch pipeline already runs in L0 under K2, and the stateless sharded wake handles the judgment exceptions — an active handler would break DESIGN decision 4 and duplicate L0); a multi-writer-on-one-commit integration protocol (the dependency DAG plus the two-phase protected merge already deliver parallel progress on one change with ordered, exact-SHA integration); a worker-authored live status or scratch-progress surface (observation over self-report; receipts and attempt history carry progress); and an interactive-session probe (runs are headless by construction).
