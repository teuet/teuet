# `teuet` Architecture Design: A White-Box Superagent

> **Status:** Implemented — milestones M0–M8.1 have landed; proof in sustained real use is still open (see [ROADMAP.md](ROADMAP.md)) · **Project name:** `teuet` · **License:** Apache-2.0 · **Companion spec:** [SPEC.md](SPEC.md)

## 1. Overview

`teuet` is a white-box superagent that turns a fleet of coding agents from any vendor into one system for long-running, complex, self-supervised work: give it a goal, and it plans, dispatches, verifies, merges, and confirms the work under a deterministic single-writer kernel, keeps every step and piece of evidence visible live, and improves its own harness from evidence through recursive self-improvement (RSI)—scaling from a single developer's laptop to a team running hundreds of concurrent runs.

The design rests on two core ideas:

1. **Layered orchestration paired with white-box visibility.** Flat pools of agent sessions break down at high concurrency: context windows bloat, retries loop without memory, and humans fall back to babysitting terminals. `teuet` pairs a human-directed four-layer architecture (L3 supervisors, L2 coordinators, L1 workers and reviewers, and the deterministic L0 kernel) with a native white-box visibility surface that traces every outcome from high-level objectives down to immutable artifacts and human verdicts.
2. **Evidence-backed improvement with use.** Rather than treating prompt and routing tweaks as ad-hoc guesswork, `teuet` combines an independent process-auditing loop with two levels of recursive self-improvement (RSI)—within individual work items and across the entire harness—gated by external ground truth rather than model self-assessment.

## 2. Motivation

When engineering teams begin running many autonomous agents in parallel, the earliest bottleneck is rarely compute or token throughput; it is **human attention**. Several failure modes recur across multi-agent setups:

- **Heavy process invites bypass.** Putting rigid approval gates, locked contracts, or manual status reporting on the hot path makes using the orchestrator slower than working around it.
- **Unbounded review and rework loops waste spend.** Without severity gates, cross-vendor independence, and bounded rework caps, agents churn through repeated revisions or default to frontier models on routine work.
- **Merged code is mistaken for done.** Treating code merge as completion hides broken deployments and unverified behavior, while stalled work sits open indefinitely without a clean parked state.
- **Silent stalls and provider outages cascade.** Expired credentials, provider rate limits, and sleeping developer machines leave fleets idle or allow stale workers to push conflicting side effects unless health probes and fencing tokens reach real boundaries.
- **Notification noise buries real decisions.** Shared-failure storms flood chat channels with repetitive alerts, drowning out the small set of calls that require human judgment, while concurrent human supervision creates undetected overwrite races.

Existing tool categories each address a slice of this problem without closing the full loop:

| Tool Category | What It Shows | What Is Missing |
|---|---|---|
| **Multi-session dashboards** | Active agent terminals and session status | Goal-to-acceptance progress, root-cause blocking chains, and human attention burden |
| **Call-level LLM tracers** | Individual prompt/response latency and tokens | Cross-session retries, role transitions, and artifact-anchored verdict attribution |
| **Workflow DAG engines** | Static task graphs and manual approval nodes | Evidence-gated self-improvement and process-level semantic auditing |
| **`teuet`** | **Goals → dossiers → attempt history → verdicts → evolution** | Intentionally omits general-purpose workflow DSLs and flat cross-harness dashboards |

## 3. Goals and Non-Goals

| Category | Scope |
|---|---|
| **Goals** | Keep humans focused on objectives and high-leverage judgment; provide a white-box answer to what needs attention, what is stuck, and whether the system is improving; catch process drift before humans must step in; evolve routing and policies on verifiable evidence; make using the system faster than bypassing it. |
| **Non-goals** | Fine-grained multi-tenant RBAC (the initial design targets mutually trusting engineering teams with a mandatory security baseline); external billing or chargeback; a Turing-complete workflow DSL; a replacement IDE or chat client; full event-sourcing projection toolchains; a universal dashboard for flat agent harnesses. |
| **Anti-goals** | Unreliable metrics (counting merged code as confirmed or rendering missing data as zero); heavy approval chains that incentivize bypass; hard coupling to one model vendor or chat tool; unbounded growth of core objects, states, or global rules. |

### 3.1 Autonomy and human attention

The system optimizes for the least human attention and the most delivered value. A human does exactly three things: (1) sets OKRs together with acceptance expectations; (2) supplies fine-grained mid-flight context that only a human holds; (3) issues real-time corrections. Everything that can be verified is done autonomously. A human is pulled in only for a key direction or content decision, never for details.

How much a human is involved is **policy, not code**. One deterministic L0 function decides, per effect, whether to proceed or hold, and the default is proceed. As models improve, the policy loosens inside a human-delegated envelope and involvement trends to zero without kernel changes. A single escaped defect tightens it at once, but only as a transient hold, never as an automatic policy rewrite. The harness stays a thin durable substrate: it delimits work and makes it visible, and every disposition is logged with its policy version and facts so the autonomy is white-box. The evolution loop can tune policy but can never raise its own ceiling, and the forbidden zone stays human-only. Normative rules: SPEC §9.10.

## 4. Concepts

The core data model is intentionally bounded at **5 objects** and **6 dossier states**, keeping all supporting concepts lightweight. (See SPEC §1.)

- **Dossier:** The canonical unit of work, linked to an Objective / Key Result (O/KR). Stores a versioned, content-hashed intent (goal plus concise acceptance checklist), owner, cross-repository dependencies, target repositories, structured attempt history, sticky policy version, and lifecycle state.
- **Run:** A single bounded execution by an agent or deterministic tool against a dossier (or system scope for audit, evolution, and batch verification), recording role, runtime and model, node, lease epoch, token cost, outcome, and dual genome stamps. Runs intentionally carry no workflow stage labels.
- **Artifact:** An immutable output (patch, design note, commit, test receipt, or bundle of files) stored in a **CAS** (content-addressed store) by cryptographic hash.
- **Verdict:** An `approve`, `reject`, or `modify` judgment anchored to an artifact hash, tagged with one of four sources: `human` (direct human token), `human-relayed` (recorded through an L3 with verifiable message ID and verbatim quote), `l3-delegated`, or `agent`.
- **Ask:** A structured escalation strictly restricted to four categories—authorization, irreversible risk, product trade-off, or field acceptance—always carrying a deadline and a safe timeout default.
- **Steer:** An append-only or state-mutating instruction event attached to a dossier, carrying a base revision for optimistic conflict detection on state-mutating steers.
- **Layers (`L0`–`L3`):** Responsibility tiers rather than trust boundaries. **Humans** set OKRs and priorities, answer Asks, and issue verdicts and corrections. The **L0 kernel** is the deterministic sole state writer and never calls a model. **L1 workers and reviewers** each execute one run in one sandbox. Workers produce artifacts and reviewers critique them. **L2 coordinators** are stateless, O/KR-sharded exception handlers off the fast path; **L3 supervisors** decompose KRs, handle escalations, and relay verdicts, usually in each person's own session; a node may also keep one alive for a member under an epoch-fenced hosting lease (SPEC §8.3), with the human free to attach and type to it directly.
- **Context model:** Durable memory lives in the ledger, not in any model's context window. Each L1 run uses one sandbox. A worker can resume an earlier session on the same node. L2 rebuilds a short, hard-capped context from the ledger on every wake (a router-selected reasoning model with a short context, because its decisions are rare but high-leverage); L3 is the only long-lived session, and it stays small by consuming kernel-generated briefs and summaries instead of raw events. No layer requires a long-context model. (See SPEC §1.)
- **Auditor:** A cross-vendor, read-only process reviewer that surfaces semantic process drift without commanding execution directly.
- **Harness genome:** Versioned orchestration configuration split into **2 tracks**—fast-updating `router_state` (routing weights, decaying model capability scores, reviewer calibration) and slow-updating `policy_pack` (brief templates, review and audit lenses, rules, thresholds).
- **Delivered vs. confirmed & parked:** `delivered` records observable output such as a merged commit or bundle of files. `confirmed` records acceptance through checks, individual human approval, or a human spot-check batch (SPEC §3.4). Only `confirmed` counts toward delivery metrics. `parked` suspends stalled or deferred dossiers and retains their history.
- **Inbox, node, and broker:** The **inbox** is a human's single root-cause-grouped decision queue; a **node** is a pull-only execution host (workstation or cloud runner); the **broker** isolates model-vendor and repository credentials, minting scoped short-lived handles and managing provider failover.

## 5. Architecture

Figure 1 anchors the entire design in six numbered zones (`[1]`–`[6]`). Every subsequent diagram zooms into specific zones and highlights its location in the top-right mini-map.

![Figure 1: System overview showing humans, L3 supervisors, stateless L2 coordinators, L1 workers and reviewers routed by declared capability, L0 sole-writer kernel, audit and RSI loops, and white-box views](figures/01-system-overview.png)
*Figure 1: A deterministic L0 kernel (ledger, dispatch, verifier, merge queue, audit) is the sole state writer beneath humans, L3 supervisors, stateless L2 coordinators, L1 workers and reviewers using runtime adapters (`claude`, `codex`, `agy`, `grok`) routed by declared capability (`tier · effort · tags`), the audit and RSI funnel loops, and the white-box views (`Work`, `Board`, `Activity`, `Fleet`, `Insights`, plus read-only viewer/demo).*

| Zone | Component | Primary Responsibility |
|---|---|---|
| `[1]` | **Human** | Enters OKRs, sets Objective priority, answers Asks, and issues verdicts and corrections. |
| `[1]` | **L3 Supervisors** | Decompose KRs into dossiers and dependency DAGs; resolve escalations, audit digests, and conflicts; relay human verdicts with verifiable message references; resume across sessions via kernel-generated L3 briefs. |
| `[2]` | **L2 Coordinators** | Stateless exception handlers sharded by O/KR; batch-woken only on rework, ambiguity, or cross-dossier conflicts, rebuilding minimal context from the dossier under a hard budget. |
| `[2]` | **L1 Workers and Reviewers** | One run in one sandbox. Workers produce artifacts and reviewers critique them. |
| `[2]` | **Execution Nodes** | Pull-only hosts running sandboxed L1 workers, optional cross-vendor reviewers, and deterministic verifier/merge runs; re-verify lease epochs before side effects and declare accepted people and repositories. |
| `[3]` | **L0 Kernel** | Stateless, deterministic replicas acting as the sole state writer (never calls a model): enforce core invariants, fast-path dispatch, lease epochs, budget breakers, optimistic conflict checks, deterministic detectors, and genome distribution; hold zero long-lived vendor or repository secrets. |
| `[3]` | **State Store & CAS** | Single-primary relational storage (SQLite for solo mode, SQLite or Postgres with optional read replicas for team mode) plus local or object storage receiving direct node uploads. L0 audits CAS scan refusals it observes and expires recorded blobs under the retention rules in SPEC §11.3. |
| `[3]` | **Credential Broker** | Isolates model-vendor and repository keys; issues scoped short-lived handles; runs active liveness probes and capacity-paced failover across provider pools. |
| `[3]` | **4 Plugin Kinds** | Runtime adapters for Claude Code, Codex CLI, Grok CLI, and Agy CLI (`fake` is a test double) run out of process and speak JSON lines on stdio. The observer is in-process Git scanning. The notifier and the verifier are local commands. A Gemini CLI adapter, an out-of-process observer, and CI, deploy, and production-probe observers are not yet implemented. Merge is the node merge runner, not a verifier plugin. |
| `[4]`–`[6]` | **Auditor, RSI & Views** | Read-only consumers of replicas and event streams handling semantic process audit, offline replay and policy proposals, and the white-box visibility SPA (`Work`, `Board`, `Activity`, `Fleet`, `Insights`, plus read-only viewer/demo, with explicit human writes routed through L0). |

![Figure 2: Deployment topology across solo and team shapes, multi-runtime nodes with background requalification, CAS, and optional read-only demo server](figures/02-deployment-topology.png)
*Figure 2: One codebase collapses into a single local process for an individual developer and expands to stateless kernel replicas, read replicas, shared CAS, multi-runtime nodes with background requalification, and an optional read-only demo server (`teuet serve --demo` over a periodically refreshed ledger copy behind a bot check) without external message brokers or workflow engines.*

Keeping the data plane—direct CAS uploads, the node merge runner, and plugins—outside the L0 kernel keeps the kernel small and easy to audit. Sticking to a single-primary relational store preserves ACID transactions across cross-KR dossier DAGs while avoiding extra distributed queues or workflow engines, because high agent concurrency still generates modest control-plane write volume.

## 6. Life of a Dossier

![Figure 3: Five core objects and the six-state dossier lifecycle](figures/03-data-model-lifecycle.png)
*Figure 3: Dossiers cap complexity at five objects and six states, treating intent revisions as lightweight and strictly separating observable delivery from verified confirmation.*

A dossier moves through **4 primary states** (`open`, `running`, `delivered`, `confirmed`) and **2 side states** (`parked`, `cancelled`). Editing a dossier's intent creates a new revision and content hash that takes effect immediately without pre-approval, keeping scope changes inside the ledger instead of leaking into side channels. Each dossier pins its `policy_pack` version at creation so attribution stays clean across multi-step work.

Acceptance checklists are deliberately concise. The 24 h light-dossier sampler uses delivery snapshots in the audit log and owner reviews through existing Asks (SPEC §3.4). An inactivity timeout automatically parks idle dossiers with a recorded reason. State changes, the audit log, and outbound notifications commit together in a single transaction via a transactional outbox. (See SPEC §2.)

![Figure 4: Execution loop swimlanes contrasting the L0 fast path and stateless L2 exception path](figures/04-execution-swimlanes.png)
*Figure 4: Routine dossiers move directly from L0 dispatch to sandboxed L1 execution and deterministic verification without ever waking an L2 coordinator.*

**Fast path:** After a human enters OKRs, an L3 breaks KRs into dossiers and cross-repository dependency DAGs that activate immediately (human overrides feed evolution as signals). Once dependencies reach `confirmed`, L0 routes ready dossiers via `router_state` and live broker quota—starting at low tier for complexity S and mid tier otherwise, subject to tier floors—while avoiding concurrent edits to overlapping file paths. Pull-only nodes run sandboxed L1 workers on `fleet/*` branches, upload artifacts directly to CAS, optionally run a single cross-vendor review pass (skipped by default for lightweight dossiers; only P0/P1 production risks block merge), and the node runs a deterministic merge: one candidate per repository, in `repo_targets` order. The runner can speculatively batch up to four and bisect; dispatch does not group dossiers, and a host-native queue is not implemented. Eligible light deliveries can reach `confirmed` when all samples in their KR batch pass human review.

**Exception path and observation:** Only repeated verification failures before the merge, ambiguous outcomes, or cross-dossier conflicts batch-wake a stateless L2 for that O/KR shard (hot shards split cleanly into sub-keys with zero migration). Throughout execution, observation takes precedence over manual reporting: hosted runs are bound by environment and worktree hooks, and the in-process Git observer surfaces unbound commits for claiming or expiry. Session-log, CI, deploy, and production-probe observers are not yet implemented. (See SPEC §4.)

## 7. Self-Review (Audit Loop)

![Figure 5: Two-layer audit loop with L0 deterministic detectors, cross-vendor LLM auditor, and human-correction calibration](figures/05-audit-loop.png)
*Figure 5: Deterministic kernel detectors catch computable faults at zero token cost, reserving a cross-vendor LLM auditor for semantic process drift calibrated against human corrections.*

Self-review separates mechanical faults from semantic judgment across two layers. **L0 deterministic detectors** run continuously without model calls to flag idle timeouts, repeat failure loops, budget overruns, unconfirmed deliveries, stale dossiers, invalid credentials, and ready work with no eligible node. Above them, a **cross-vendor LLM auditor** reads replicas to evaluate process semantics—not code syntax—looking for intent drift, over-engineering, and misplaced priority. Rather than running expensive periodic sweeps, semantic audits trigger on key events (repeated rework, delivery, budget thresholds) plus random sampling.

The auditor never steers L1 or L2 directly. Findings attach to dossiers, pass through deduplication, per-dossier cooldowns, and daily per-L3 caps, and arrive at L3 as severity-ranked digests; only P0 findings interrupt the human inbox directly. Audit-triggered rework carries provenance so the same evidence cannot re-trigger an audit cycle.

Every human correction supplies ground truth for two metrics that must always be reported together: **precision** and **catch rate**. Catch rate uses a strict five-part hit criterion (same dossier, same class, earlier than the active correction, actionable and upheld, matched at most once), while blind random checks of unflagged dossiers uncover misses to refine audit lenses. (See SPEC §5.)

Live auditor briefs include active lenses whose exact content meets the held-out precision target. L0 scores predictions produced outside the kernel against the human-curated cases and records the result in the ledger.

## 8. Getting Better with Use

`teuet` improves on two timescales—inside an individual failing dossier and across the entire fleet—while enforcing a clear boundary between local hypotheses and cross-dossier evidence. (See SPEC §6.)

### Level 1: Within-Dossier Work RSI

![Figure 6: Level 1 RSI showing structured attempt history, history-aware L2 redesign, and bounded escalation](figures/06-work-rsi-loop.png)
*Figure 6: Within a dossier, failures are logged under a fixed small taxonomy so L2 redesigns with prior context and escalates to L3 once bounded rework fails to converge.*

When verification fails, the dossier appends a structured attempt record using a fixed small failure taxonomy (such as unclear intent, wrong approach, environment, capability gap, verification flaw, dependency, or quota), stamped with evidence hashes and both genome versions. Transient infrastructure faults redispatch in L0 without consuming rework budget. L0 bounds merge retries per intent revision and asks the owner to intervene. Stale-base retries can continue as the merge base changes.

For genuine task failures, L2 decides whether to patch, redesign, escalate, or stop—and every retry brief must inject the prior failure summary so workers do not repeat the same mistake. If bounded rework fails to converge, L0 escalates to L3 to revise intent, split the dossier, or accept a documented gap. Takeaways written by a failing run are stored strictly as hypotheses; only patterns recurring across multiple dossiers feed harness evolution.

### Level 2: Cross-Dossier Harness RSI

![Figure 7: Level 2 RSI showing the dual-track genome, three-stage evidence funnel, and minimum-weight ladder](figures/07-harness-rsi-funnel.png)
*Figure 7: Cross-dossier harness RSI decouples fast routing updates from slow policy packs, filtering policy changes through replay, paired shadow runs, and sharded canaries along a minimum-weight ladder.*

Combining fast-moving routing scores and slow-moving policy templates in one hash would fragment slow experiments whenever routing adjusts. Every run therefore records **2 genome tracks**: `router_state` (fast track) updates online via a contextual bandit with a small exploration share, bounded step sizes, decaying capability scores, and automatic rollback on regressions; `policy_pack` (slow track) stays pinned per dossier, packages templates and lenses cleanly for open-source sharing, and receives signal-triggered, rate-limited proposals that expire if unreviewed rather than accumulating into a dead queue.

Because naive online A/B tests require large per-arm sample counts, slow-track candidates pass through **3 evidence stages** ordered from cheapest to costliest: (1) **offline replay** on labeled historical corrections and escaped defects to filter weak ideas at zero live risk, (2) **paired shadow runs** on identical live dossiers where only the baseline acts (eliminating task-difficulty variance), and (3) **sharded online canaries** using sequential non-inferiority under intention-to-treat (ITT) scoring—counting parked and incomplete dossiers so candidates cannot game metrics by parking hard work—followed by one-click human approval and a watch window. During cold start, before minimum sample counts are reached, proposals cite named historical failures rather than claiming statistical significance.

Every accepted fix climbs the **minimum-weight ladder**: prefer a deterministic script or probe first, then a routing weight change, then a repository- or stack-tagged anti-pattern, and only as a last resort a global rule under a strict one-in, one-out cap with automatic retirement of unused rules.

## 9. Keeping the Loops Honest

![Figure 8: Three-loop coupling diagram, human-only zone, and five anti-gaming guardrails](figures/08-loops-guardrails-matrix.png)
*Figure 8: The execution, audit, and evolution loops exchange data freely, but evaluation criteria, visibility thresholds, and budget caps remain permanently human-only.*

Running three adaptive loops concurrently invites reward hacking and oscillation unless structural rules separate what adapts from what evaluates:

- **Human-only zone:** Metric definitions, offline evaluation sets, visibility thresholds (Ask and alert triggers), audit triggers, and budget caps sit outside RSI's write boundary. Evolution can never reduce measured active corrections by hiding problems from humans.
- **Orthogonal experiment isolation:** Live tests are split into routing, policy, and audit layers, with at most one active experiment per layer at any time. Canary decisions compare arms within the same 24 h enrollment slot to account for shared quota. Arm totals include every assigned dossier.
- **No co-evolution of execution and audit:** Testing an execution `policy_pack` freezes the auditor version, and vice versa. Promotions rely exclusively on external ground truth (confirmed rate, active corrections, escaped defects)—never AI self-scores.
- **Counter-metric gates:** Any proposal claiming lower cost or reduced human intervention must also pass a quality gate showing no increase in post-confirmation escaped defects. (See SPEC §6 and SPEC §5.)

## 10. Working as a Team

In team deployments, each engineer runs their own L3 session against a shared L0 kernel and a single team-wide harness genome. (See SPEC §7.)

![Figure 9: Multi-L3 conflict convergence via base_rev compare-and-swap, auto-rebase, owner precedence, and pre-side-effect check](figures/09-multi-l3-conflict-seq.png)
*Figure 9: Concurrent state-mutating steers resolve automatically through base_rev compare-and-swap and auto-rebase, falling back to owner precedence with recorded dissent rather than blocking progress.*

Steers fall into two scopes: `append-only` context notes never conflict, while `state-mutating` steers require optimistic concurrency (`base_rev` compare-and-swap). Informed overwrites commit with an audit trail; stale blind writes are rejected with the intervening diff so the rejected L3 can auto-rebase orthogonal edits without paging humans. When both L3s still insist on conflicting plans, L0 executes the dossier owner's plan immediately and delivers the competing view as dissent to the owner's inbox.

Two corrective steers in 30 minutes exhaust the author's limit on a dossier. The next attempt opens an advisory inbox Ask to consolidate the corrections into one intent revision.

Before irreversible side effects run, L0 executes a final constraint re-check (for example, blocking a release if the shard was just paused). At high concurrency, the primary contention between L3s is shared node capacity and model quota rather than edits to the same dossier, arbitrated by human-set Objective priority. Each teammate configures a timezone, deputy, and optional restricted headless L3 for offline continuity.

A human need not keep their own terminal open for their L3 to keep working: a node can host it instead, in a tmux window the human can attach to and type into directly at any time. Hosting is an ordinary pull-only lease (one host per member, epoch-fenced, like a run lease) plus heartbeat facts, not a new kind of object, and each decision about who may host and when three failed restarts escalate to a human is made by L0 deterministically from what the node reports, never by calling a model itself (K2). The node decides *when* to attempt a restart, on its own clock; L0 only ever learns the outcome on the node's next heartbeat, never reaching back to tell it to try (K1, pull-only).

![Figure 10: Single human inbox with root-cause grouping, verifiable L3 relayed verdicts, and team onboarding](figures/10-single-inbox-relay.png)
*Figure 10: A single root-cause-grouped inbox shields human attention without artificial task limits, while relayed L3 verdicts remain verifiable and reversible.*

Humans work from **one unified inbox**. It is fed by Asks (four categories), unresolved multi-L3 conflicts, audit findings, and detector alerts, and it never imposes a cap on pending items. L0 collapses shared-root-cause storms (such as a provider quota outage affecting many dossiers) into one item, routes alerts by tier (`P0` immediate push, `P1` batched digest every 4 h in the addressee's timezone, `FYI` UI-only), and enforces safe timeout defaults (auto-park or hand off to a deputy—never auto-approving authorization or irreversible actions).

Because humans often speak through their L3, `human-relayed` verdicts must carry a verifiable message ID and verbatim quote, appear in a daily digest with one-click denial, and receive lower weight in RSI until audited. New teammates join via `teuet join <url>`, registering a pull-only node and adopting the shared team genome (personal overrides cover notifications and authorization preferences only).

## 11. Visibility

The web UI groups the kernel’s versioned read views (SPEC §14) into four destinations. **Work** uses the Board read to organize items by objective and key result. Each objective forms a band, and each item has a cell for each lifecycle stage.

![Figure 11 shows the Work tree with Build, Verify, Review, Audit, Merge and Confirm columns. Selecting Keep empty rows opens its What it did summary in the item Detail pane.](figures/11-visualization-views-mock.png)
*Figure 11. From Work to item Detail. The selected item’s “What it did” block summarizes the change, decision, evidence, risk and areas touched. When a patch is available, a human can select “View changes” to load the diff on demand.*

| Destination | What can I see? |
|---|---|
| **Work** | Expand an objective and key result to see each item’s progress. Select an item or stage to inspect its evidence. |
| **Activity** | Follow deliveries and human decisions in a plain-sentence feed grouped by day. |
| **Fleet** | Inspect nodes, pools, open circuits, model tiers and supported effort levels. |
| **Insights** | Compare effort and quality in Efficiency and trace routing and policy changes in Evolution. |

Acceptance relies on verifier evidence and human verdicts over worker self-report. L0 computes business state for the UI and CLI. Missing readings carry a reason, and clients show freshness. Viewer sessions and demo mode provide read-only access to redacted views, with no access to artifact contents (SPEC §14.4).

## 12. Operational Properties

![Figure 12: Operational invariants covering side-effect fencing, security trust boundaries, and non-dollar runaway bounds](figures/12-operational-guardrails.png)
*Figure 12: End-to-end fencing tokens, broker-isolated credentials, and non-dollar runaway bounds (not cost caps — cost stays observe-only) keep concurrent fleets reliable, safe, and economical.*

### Reliability and Idempotency

The broker runs lightweight live API probes against provider pools, while a leader-elected kernel replica runs dead-man sweeps and flags ready dossiers with no eligible node. Reclaiming an expired lease increments a monotonic `lease_epoch` fencing token checked not only at the kernel ledger but also by the node merge runner. External releases carry stable idempotency keys, and lost receipts require querying external state before retrying. (See SPEC §8.)

### Security Baseline

Even without heavy multi-tenant RBAC, the design enforces strict trust boundaries. The kernel holds no long-lived vendor or repository secrets. The broker mints short-lived `repo × action` handles, and runtimes may use the node owner's credentials. Workers execute in worktrees limited to `fleet/*` branches while only the merge queue writes `main`. Observer inputs are treated strictly as untrusted data, and held irreversible actions require kernel-verified authorization (SPEC §9.10). CAS scans artifacts for secrets before storage, shared views redact sensitive transcripts, and nodes explicitly declare which people and repositories they accept. (See SPEC §9.)

### Cost Control and Scaling

Cost is observed, never a gate. Every node runs on its operator's own agent subscription under that provider's own rate limits, so a shared dollar cap would be an entity that governs nothing; spend is recorded per run, rolled up per dossier and team, and shown, but it never stops, downgrades, or parks work. Runaway loops are bounded by limits that hold regardless of price: a dossier's own token and wall-time caps, the rework cap, the environment circuit breaker, the merge retry limit, and L2 wake budgets. Runs normally start at mid tier, with low-tier defaults for worker runs of complexity S and mechanical rebases, and meta overhead (L2, audit, and RSI) is reported as its own share of spend. At scale, the design targets the true bottlenecks upfront: single-repo merge contention (the node merge runner plus path-overlap avoidance), rate-limit thundering herds (token-bucket pacing with jittered failover scaled to backup capacity), and shared-failure inbox storms (root-cause grouping). (See SPEC §10.)

## 13. Measuring Effectiveness

`teuet` avoids subjective estimates (such as guessed "minutes saved") in favor of exact, ledger-verifiable counts grouped into four categories. (See SPEC §13.)

| Category | Metrics | Purpose |
|---|---|---|
| **Primary** | Active corrections per confirmed dossier; post-confirmation escaped defect rate; total cost per confirmed dossier | Jointly verify reduced human intervention, preserved quality, and unit economics |
| **Diagnostic** | Predictability (actual vs. expected duration/tokens by complexity tier); AI override rate; paired audit precision & catch rate; Ask wall-clock latency; total human intervention count | Pinpoint where friction, misrouting, or audit noise originates |
| **Weight** | Meta overhead share of spend; bypass rate (tracked vs. retroactively claimed vs. expired unclaimed work); active global rule count; core object count; kernel footprint | Detect process bloat early—rising bypass rates signal the harness is becoming too heavy |
| **Control** | Genome replay/shadow/canary deltas; optional alternating direct-run vs. coordinated-run control on comparable dossiers | Isolate the net value of layered coordination and harness changes |

Three statistical rules apply across all reports: missing data is shown as unavailable and excluded from ratios rather than coerced to zero; buckets below a minimum sample size report raw fractions and named dossiers instead of percentages; and metric definitions are versioned and frozen for the duration of any active experiment.

## 14. Design Decisions

**1. Single-primary relational state store**
- *Alternatives:* Git files and commits as a ledger; sharded databases.
- *Why:* Concurrent leasing, live event streams, and optimistic updates become fragile in Git, while single-primary relational storage preserves ACID cross-KR DAG transactions without premature sharding overhead.

**2. Transactional outbox and relational leasing over external middleware**
- *Alternatives:* Separate message brokers, caches, and durable workflow engines.
- *Why:* External distributed middleware adds operational weight while agent-specific leasing, fencing, conflict handling, and RSI logic must still be built directly in the kernel.

**3. Current-state tables plus same-transaction audit log**
- *Alternatives:* Full event sourcing with state projection rebuilders.
- *Why:* Same-transaction audit rows provide full drill-down provenance without maintaining fragile schema-evolution replay pipelines.

**4. Off-fast-path stateless L2 coordinators**
- *Alternatives:* Persistent L2 sessions on every run; removing L2 completely.
- *Why:* Persistent hot-path sessions bloat context and spend on routine tasks, whereas removing L2 overloads L3 supervisors when many dossiers hit exceptions simultaneously.

**5. Dual-track harness genome (`router_state` + `policy_pack`)**
- *Alternatives:* A single unified genome hash.
- *Why:* Frequent routing updates would continuously fragment slow policy experiments and prevent statistically clean attribution.

**6. Three-stage evidence funnel for policy evolution**
- *Alternatives:* Pure online two-arm A/B significance tests.
- *Why:* Online A/B sample thresholds stall small and mid-sized teams; offline replay and paired shadow runs remove most task-difficulty variance before touching live shards.

**7. Five objects, concise checklists, and `delivered` vs. `confirmed`**
- *Alternatives:* Per-phase state machines with cascading parent-artifact invalidation.
- *Why:* Rigid phase gates slow delivery and encourage bypass; structured attempt history carries progress cleanly while keeping confirmation honest.

**8. Two steer scopes with `base_rev` compare-and-swap**
- *Alternatives:* Post-hoc time-window tagging or silent last-write-wins.
- *Why:* Prevents blind overwrites while letting orthogonal edits auto-rebase without interrupting humans.

**9. `teuet`-first visibility over a versioned internal contract**
- *Alternatives:* Building a universal dashboard for arbitrary flat agent harnesses.
- *Why:* Flat harnesses lack dossiers, attempt histories, and dual genomes; preserving a versioned contract leaves room to open the surface later without weakening the core product.

## 15. Roadmap

The phases below are the design's scope. Progress against their exit criteria, and the milestones that remain, are tracked in [ROADMAP.md](ROADMAP.md).

Development advances by capability phase rather than fixed calendar dates, validating each phase with concrete operational drills before layering the next.

| Phase | Focus | Capabilities | Verification Gate |
|---|---|---|---|
| **P0** | Ledger & observer | Single-process L0 kernel, 5 core objects with transactional audit log, CLI, repository observer, unclaimed-work claiming, CLI `Now` view, steer conflict fields, baseline tracking metrics. | Everyday development flows into the ledger with zero manual status entry. |
| **P1** | Fleet execution | Multi-node pull dispatch, multiple CLI runtime adapters, credential broker with active probes and paced failover, dead-man sweeps, fast-path routing, stateless L2, sandboxed L1 workers and reviewers, attempt history, node merge runner, token and wall-time limits, unified inbox, initial `Now` & `Dossier` views. | End-to-end project delivery plus fault drills (node drop, provider rate-limit failover, stale-epoch side-effect block, multi-steer conflict). |
| **P2** | Self-review & evolution | L0 deterministic detectors, cross-vendor LLM auditor with cold-start test set, paired precision/catch rate tracking, dual-track genome (`router_state` + `policy_pack`), three-stage evidence funnel, minimum-weight ladder, remaining `Goals`, `Efficiency`, & `Evolution` views. | Auditor preempts real process drift; at least one evidence-gated `policy_pack` promotion and safe rollback. |
| **P3** | Team & open release | Replicated relational store with read replicas, stateless multi-replica kernel, multi-L3 Objective-priority arbitration, deputies and optional headless L3, `Team` view, `teuet join <url>`, stabilized out-of-process plugin contracts, shareable `policy_pack` format. | Distributed multi-repo collaboration across heterogeneous nodes with frictionless teammate onboarding on a shared genome. |

## 16. Open Questions

1. **Project naming:** `Dossier` is settled for the core work item; the project name is `teuet`.
2. **Default calibration:** Conservative initial values for inactivity auto-parking, hot-shard splitting, rework caps, cooldowns, and rule retirement live in `SPEC.md` and will be calibrated against live telemetry.
3. **Frictionless complexity tiering:** Predictability metrics and initial routing benefit from coarse complexity tiers; deriving tiers automatically from repository scope, dependency depth, and L3 decomposition needs validation so it never becomes manual form-filling.
4. **Personal subscription terms in team pools:** Using individual vendor CLI subscriptions to execute teammates' dossiers depends on vendor terms of service; nodes expose explicit self-only vs. team-pool scoping rather than assuming sharing is permitted.
5. **Opening the visibility contract:** The read contract stays internal while `teuet` matures; opening it as a cross-harness standard will be revisited if compatible layered orchestrators emerge.
