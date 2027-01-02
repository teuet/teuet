# Roadmap

## The end state

The end state is the one in DESIGN §1–§3. In that state a team runs its real engineering work through the fleet every day. The fleet must have four properties together:

- Layered orchestration, so that many agents can work in parallel.
- A white box that tells each person what needs them, what is stuck, and whether the system is improving.
- An evolution loop that has improved the harness on evidence, and that can show it did.
- Process weight that stays low enough that using the fleet is faster than going around it.

Each phase in DESIGN §15 has an exit criterion that can be checked. The end state is reached when all four exit criteria hold in real use, not only in tests.

## Shipped through v0.2.0

M0–M8.1 delivered the ledger, pull execution, protected merges, team mode,
self-review, evolution and the portal. Delivery and fault drills passed (P1).
M9–M11 shipped the public release, node upgrades, owner-defined routing costs,
quota probes, L3 journals and both MCP roles. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.3.0

M18 is met. An item can finish without a commit, deliver commits or files to an external place, or run
one operation there ([SPEC §4.9](SPEC.md#49-merge-coordination-and-multi-repo),
[§4.10](SPEC.md#410-side-effect-fencing-and-idempotency)). Each branch of a repository has its own
target, served by a [publisher](EXTENSIONS.md#publisher) or merged locally. An item names the
branch it lands on, and one item can change several repositories, which are reviewed together and
published one after another. A review can
wait without end for a reviewer of another vendor ([SPEC §4.3](SPEC.md#43-how-an-item-gets-its-agent)).

## Shipped in v0.4.0

An item owns its whole story. `teuet do` starts it in any checkout, every round reads what happened
before, any signed-in agent or model can go on with it, and it can be reopened after it landed. L0
starts agents in item order within one total for load, quota and priority; there are no slots for a
vendor or a machine. Only the owner and their supervisor change an item, others send a request, and
several machines can land on one shared branch. A review states facts, L0 decides from them what
goes back, and the reviewer repairs small problems itself. Corrections of a person hold for every
new item at once, and words to a supervisor stay open until they are dealt with. See
[CHANGELOG](../CHANGELOG.md).

## Shipped in v0.5.0

What waits for a person is one list, and a question opens only where there is a choice. The host of
a supervisor wakes it for unread news, returned work goes on in its last session, and a run leaves
no files or processes behind. A merge is tested with the item's own checks in any language, and
features that no ledger used are gone. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.6.0

An unconfigured runtime routes by item difficulty using `low`, `mid` and `strong` defaults from
its adapter, every supervisor brief carries the short guide on handing out work, and hosted
supervisors receive reliable wakes without repeats on unchanged open decisions. A stopped SQLite
ledger can move to Postgres and be compared table by table, a supervisor with an acceptance grant
can settle a report without a separate review, and `teuet join` explains server refusals cleanly.
See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.7.0

Hosted supervisors compact only at a ready journal save when cache-read savings pay back the
rewrite, `continue` and `reject` reasons stand over the goal for both author and reviewer, and a
supervisor's approval skips report review only when a node ran the delivery in another session.
Efficiency reports break down confirmed tokens by task type, plain required checks reuse passes
across combined and post-merge tests, `grok` joins streamed text cleanly for reviews and audits,
and alerts route to node owners and clear when their items close. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.8.0

Windows 11 can run a native worker that joins a team, runs checks, delivers and
merges work, starts at logon, and can upgrade or roll back. Status shows which
merge is ahead of an item, and repository scans and SQLite sweeps put less
pressure on workers and the server. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.9.0

Checked and reviewed Git deliveries rebase onto the current branch and keep
their checks and review. Scoped checks blocked by a red base retry when the
branch advances. Short and full branch checks can reopen the item whose merge
broke the branch. Nodes adjust starts to available resources, and efficiency
reports show resource costs and daily token waste. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.10.0

Item costs can use declared model prices. Workers see the checks that judge
their delivery. Lasting outside check failures return to the delivery worker,
and small deliveries keep review after a failed base check. Hosted supervisors
keep their live sessions, and a supervisor-only node stays visible. Status and
item details show wait deadlines when known. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.11.0

Ordinary Git deliveries land on the working branch first while checks and review
decide confirmation. Teammates join with one expiring invitation link, and
hosted supervisors upgrade without losing their session or lease. Nodes keep
finished work through short server outages, can place working copies on another
disk, and refuse mismatched server contracts. SQLite ledgers keep a backup copy
before schema changes, and efficiency tracks elapsed time to first confirmation
alongside prompt cache writes and priced token waste. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.12.0

Members control their own credentials and profiles. Hosted supervisors resume
after manual leases expire. Status and reports read less history, and writers
see failed landings on their branches. Work shows the current round, offers
actions by role and state, and fits the phone screen. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.13.0

Work shows progress against expectations, the busiest stage and changes in the
last day. Needs you separates personal decisions from the supervisor's work.
Members choose whether to run teammates' items. Messages reach running writers,
and outside checks can send a failed landing back to its item. Extension authors
can check runtimes, notifiers and message verifiers offline. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.14.0

A default join completes while the hosted supervisor is on duty, and `join` and
`setup` can place `agy` on duty alongside Claude and Codex, with resume, context
tracking and compaction on Linux and macOS. Work opens with a goal map, keeps
objectives in creation order, renders states with one shape-and-colour language
and animates only live work. Item pages show full commits and aligned stage
files, and Efficiency keeps every figure visible with partial coverage marks and
second-accurate windows. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.15.0

Changes on another member's items and machines need authority the owner gave.
A required check can hold a commit until it passes, items deliver files beside
their commit, and the decisions list holds only choices somebody can make. Work
is steadier, lighter and usable from the keyboard. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.16.0

In a space with more than one member, questions, decisions, views, branch
checks, caps, limits, names and credentials stay with the member who owns them
unless the owner gave authority. A table-driven test covers every ledger write
entry. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.17.0

A supervisor resumes receiving news when its session moves past a mistaken
approval signal and gets a reminder to save its journal before the runtime
compacts. You can send your supervisor your exact words, including local paths,
and it can ask you a question without an item. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.18.0

New machines follow the server automatically, and worker services on Linux and
macOS continue in the same process after an upgrade. The Work page guides new
members through their first conversation with their supervisor. Proposals now
give an immediate reason when a hint reaches no item or there are too many
changes to compare.

## Shipped in v0.19.0

A team can add its own pages to the portal. Work survives server restarts, short
losses and interrupted merges more often, and named models and token caps behave
as set. See [CHANGELOG](../CHANGELOG.md).

## Shipped in v0.20.0

A team's own pages can send changes to their back end. A reworded commit is
reviewed again, and a rework that changed nothing is reported. The irreversibility
tolerance setting is removed. See [CHANGELOG](../CHANGELOG.md).

## Next milestones

Product work comes first. Live evidence can accumulate throughout. The kernel
stays deterministic. Integrations live in independent repositories.
See [Extension contracts](SPEC.md#123-extension-contracts).

This file names each milestone's objective and exit criterion only. Individual work items and
their progress live in the ledger as Objectives, KRs and dossiers (the Goals view). Edit this file
only when a milestone opens, closes or changes scope.

### M12 · Extension contracts

Independent authors can test a release and connect existing apps safely.

- Verify the published recipes against the current release.

**Exit** — Offline conformance passes, wrong identities cannot act, a duplicate tap applies once and entries failing the current release are marked stale.

### M13 · Reliable daily operation

Operators can recover failed work and maintain nodes without custom supervision.

- Exercise release upgrades, rollback, backup verification and recovery on a live node.

**Exit** — A seeded regression produces one linked repair, isolation passes with working credentials and a node upgrades without an external watcher.

### M14 · Speed and visibility

Operators can spot a blocker quickly and small changes land with little overhead.

- Render all four cold views in under two seconds on a throttled 390 px phone.
- Reduce delays from dispatch through confirmation.

**Exit** — All four views meet the budget, a small item's median delivery time is at most 25 minutes and review, verification and audit consume at most 15% of fleet time.

### M15 · Live improvement

Daily work demonstrates that self-review catches drift and improves policy (P0 and P2).

- Track every change without manual status entry and review corrections, escaped defects and cost per confirmation weekly.
- Put a rule into effect with evidence, veto one with effect on work already underway, roll it back and verify router publication after cold start. A person decides first only when a proposed rule also reaches supervisors or replaces a rule of a person.

**Exit** — Two weeks of ledger evidence show complete coverage, a real finding caught before escape, safe rollback and human-reviewed calibration.

### M16 · Demand-driven extensions

Validate additional planning, routing and observation needs with independent users.

- Trial exact write paths, capability matching and planning controls only where a real workload needs them.
- Let one person run several supervisors at once, each with its own goals. Until then each person has one, and this step starts by moving the supervisor's lease from the person to the goals.
- Test external runtime and observation recipes against the published contracts.
- Connect an online document system as the next real target, started when somebody who needs it provides an account and buildable from the [extension guide](EXTENSIONS.md#publisher) alone.

**Exit** — Each adopted change has a reproducing workload and an invariant test. Integrations add no kernel imports or ledger objects.

### M17 · Distributed operation (deferred)

Prove shared operation across machines and repositories when the workload warrants it (P3).

- Onboard a teammate on another machine, exercise remote publication and test Postgres failover with shared CAS.
- Move existing workloads individually with owner approval if the trial succeeds.
- Before a held publish, delete or message is available, it must open an authorization question to the item's owner ([SPEC §4.10](SPEC.md#410-side-effect-fencing-and-idempotency)).

**Exit** — Two machines deliver across two repositories on a shared genome, and failover preserves one writer and rejects stale publishes.

## Out of scope

These were considered and rejected because each adds a core object, a dossier state or a
subsystem, or duplicates what L0 already guarantees:

- Ledger objects for incidents, capacity remediation or extensions.
- A per-item step axis or phase states on the Board (SPEC §3.1); worker-authored live status
  surfaces (receipts and attempt history carry progress); interactive-session probes.
- An active, stateful exception handler beside L0, or a multi-writer-on-one-commit protocol
  (the deterministic pipeline, stateless wakes and the dependency DAG already cover these).
- Built-in IM bots, push transports or schedulers. Agent apps already provide them; teuet
  publishes contracts and recipes instead.
