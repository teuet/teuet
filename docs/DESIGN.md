# `teuet` Architecture Design: A White-Box Superagent

> **Status:** Implemented — milestones M0–M11 and M18 have landed; proof in sustained real use is still open (see [ROADMAP.md](ROADMAP.md)) · **Project name:** `teuet` · **License:** Apache-2.0 · **Companion spec:** [SPEC.md](SPEC.md)

## 1. Overview

`teuet` is a white-box superagent that turns coding agents from any vendor into one system for long-running, complex, self-supervised work.
Each person has an L3, their own supervising agent.
Give it a goal and it plans, starts agents, lands their work and confirms it after checks and review.
A deterministic kernel, L0, keeps the only record of a project and shows every step and piece of evidence live.
The same system serves one developer on a laptop and a team with hundreds of concurrent runs, and it improves its own harness from evidence through recursive self-improvement (RSI).

The design rests on two core ideas:

1. **Layered orchestration paired with white-box visibility.**
   Flat pools of agent sessions break down at high concurrency, and humans fall back to babysitting terminals.
   `teuet` divides the work into four layers (§4), and a visibility surface traces every outcome from objectives down to artifacts and human verdicts.
2. **Evidence-backed improvement with use.**
   `teuet` combines an independent process-auditing loop with two levels of recursive self-improvement (RSI)—within individual work items and across the entire harness—gated by external ground truth rather than model self-assessment.

## 2. Motivation

When engineering teams begin running many autonomous agents in parallel, the earliest bottleneck is rarely compute or token throughput; it is **human attention**.
Several failure modes recur across multi-agent setups:

- **Heavy process invites bypass.**
  Putting rigid approval gates, locked contracts, or manual status reporting on the hot path makes using the orchestrator slower than working around it.
- **Unbounded review and rework loops waste spend.**
  Without a fixed rule for what blocks, cross-vendor independence, and bounded rework caps, agents churn through repeated revisions or default to frontier models on routine work.
- **Merged code is mistaken for done.**
  Treating code merge as completion hides broken deployments and unverified behavior, while stalled work sits open indefinitely without a clean parked state.
- **Silent stalls and provider outages cascade.**
  Expired credentials, provider rate limits, and sleeping developer machines leave fleets idle or allow stale workers to push conflicting side effects unless health probes and fencing tokens reach real boundaries.
- **Supervisors drown in upkeep.**
  Restarting sessions, switching vendors, reordering queues, and sending work back fill the one long context that should hold the plan.
- **Notification noise buries real decisions.**
  Shared-failure storms flood chat channels with repetitive alerts, drowning out the small set of calls that require human judgment, while concurrent human supervision creates undetected overwrite races.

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
| **Goals** | Keep humans focused on objectives and high-leverage judgment; provide a white-box answer to what needs attention, what is stuck, and whether the system is improving; catch process drift before humans must step in; keep each supervisor's context for key decisions and overall planning; start agents on demand, as many at once as quota and the machine allow, with nothing to set up first; let people on one project work from the same context; evolve routing and rules on verifiable evidence; show where the tokens go; make using the system faster than bypassing it. |
| **Non-goals** | Fine-grained multi-tenant RBAC (the initial design targets mutually trusting engineering teams with a mandatory security baseline); external billing or chargeback; a Turing-complete workflow DSL; a replacement IDE or chat client; built-in integrations with chat, calendar, or code hosting platforms, which belong in external extensions; full event-sourcing projection toolchains; a universal dashboard for flat agent harnesses. |
| **Anti-goals** | Unreliable metrics (counting merged code as confirmed or rendering missing data as zero); heavy approval chains that incentivize bypass; hard coupling to one model vendor or chat tool; unbounded growth of core objects, states, or global rules. |

### 3.1 Autonomy and human attention

The system optimizes for the least human attention and the most delivered value.
A human does exactly three things: (1) sets OKRs together with acceptance expectations; (2) supplies fine-grained mid-flight context that only a human holds; (3) issues real-time corrections.
All three go through the person's own L3, and the web UI is mostly for looking.
Everything that can be verified is done autonomously.
The L3 decides in the person's place and answers the questions it can settle from evidence.
A human is pulled in only for a key direction or content decision, never for details.

How much a human is involved is **policy, not code**.
One deterministic L0 function decides, per effect, whether to proceed or hold, and the default is proceed.
As models improve, the policy loosens inside a human-delegated envelope and involvement trends to zero without kernel changes.
A single escaped defect tightens it at once, but only as a transient hold, never as an automatic policy rewrite.
Every disposition is logged with its policy version and facts.
The evolution loop can tune policy but can never raise its own ceiling, and the forbidden zone stays human-only.
Normative rules: SPEC §9.10.

## 4. Concepts

Each new [core object](SPEC.md#2-data-model) must remove more complexity than it adds.

- **Dossier:** The canonical unit of work, usually linked to an Objective / Key Result (O/KR).
  One goal is one dossier: requirement, design, development, acceptance, and any rework all happen in it, also after it landed or was confirmed.
  It carries its whole context: the versioned, content-hashed intent (goal plus concise acceptance checklist), the code and working directory, what each round did, why it was rejected, what was decided, and which questions are open.
  It also records its owner, dependencies, target repositories, policy version, and lifecycle state.
  It is also the unit of knowledge: it keeps conclusions that were thought through, which every later item can recall, not what can be computed from the code.
  Jumping to symbols is a tool each project chooses.
- **Run:** A single bounded execution by an agent or deterministic tool against a dossier (or system scope for audit, evolution, and batch verification), recording role, runtime and model, node, lease epoch, token cost, outcome, and dual genome stamps.
- **Artifact:** An immutable output (patch, design note, commit, test receipt, or bundle of files) stored in a **CAS** (content-addressed store) by cryptographic hash.
- **Verdict:** An `approve`, `reject`, or `modify` judgment anchored to an artifact hash, tagged with one of four sources: `human` (direct human token), `human-relayed` (recorded through an L3 with verifiable message ID and verbatim quote), `l3-delegated`, or `agent`.
- **Ask:** A structured escalation strictly restricted to four categories—authorization, irreversible risk, product trade-off, or field acceptance—always carrying a deadline and a safe timeout default.
- **Steer:** An append-only or state-mutating instruction event attached to a dossier, carrying a base revision for optimistic conflict detection on state-mutating steers.
- **Layers (`L0`–`L3`):** Responsibility tiers rather than trust boundaries.
  **Humans** set OKRs and priorities, answer Asks, and issue verdicts and corrections.
  An **L3 supervisor** belongs to one person, breaks down that person's goals, makes the key decisions, and relays verdicts.
  **L2 coordinators** take the handling of worker sessions off the L3.
  They hold no state and wake only for an event that needs judgment.
  **L1 workers and reviewers** each execute one run in one sandbox.
  The **L0 kernel** is the sole state writer and never calls a model.
  A project space, with its repositories and members, has one L0.
- **Context model:** Durable memory lives in the ledger, not in any model's context window.
  A dossier owns its context; agents come and go.
  It may take several rounds by agents of different vendors, one writing at a time, and each goes on in the same directory from the same record.
  A kept session saves time, but nothing depends on it.
  A reviewer gets a clean view: the goal, the changes, and unsettled objections, never the author's defence.
  L2 rebuilds a short, hard-capped context on every wake.
  L3 is the only long-lived session.
  It stays small because routine events reach it as one kernel-generated summary instead of one by one.
  A dependent run starts with the results and decisions of its direct upstream dossiers, whoever owns them.
  (See SPEC §1.)
- **Auditor:** A read-only process reviewer, from another vendor when one is available, that surfaces semantic process drift without commanding execution directly.
- **Harness genome:** Versioned orchestration configuration split into **2 tracks**—fast-updating `router_state` (routing weights, decaying model capability scores, reviewer calibration) and slow-updating `policy_pack` (brief templates, review and audit lenses, rules, thresholds).
- **Working branch vs. release branch:** The working branch is the branch an item names as its target; a team uses its integration branch.
  Items land there first and are checked there.
  A release branch moves only forward, to a commit whose items are confirmed and whose full checks passed.
  Moving it is a release, a separate step and never a consequence of an item landing.
  A team with a single branch gives its items an integration branch.
- **Delivered vs. confirmed & parked:** `delivered` records observable output such as a landed commit or bundle of files.
  `confirmed` records acceptance through checks or human approval (SPEC §3.4).
  Only `confirmed` counts toward delivery metrics.
  `parked` suspends stalled or deferred dossiers and retains their history.
- **Inbox, node, and broker:** The **inbox** is a human's single root-cause-grouped decision queue; a **node** is the background program that runs agents on someone's machine, starts what L0 decided, and chooses nothing; the **broker** probes the credential pools and manages provider failover.

## 5. Architecture

Figure 1 anchors the entire design in six numbered zones (`[1]`–`[6]`).
Every subsequent diagram zooms into specific zones and highlights its location in the top-right mini-map.

![Figure 1: System overview showing humans, L3 supervisors, stateless L2 coordinators, L1 workers and reviewers routed by declared capability, L0 sole-writer kernel, audit and RSI loops, and white-box views](figures/01-system-overview.png)
*Figure 1: A deterministic L0 kernel is the sole state writer beneath humans, their L3 supervisors, stateless L2 coordinators, and L1 workers and reviewers, with the audit and evolution loops and the views beside it.*

| Zone | Component | Primary Responsibility |
|---|---|---|
| `[1]` | **Human** | Enters OKRs, sets Objective priority, answers Asks, and issues verdicts and corrections. |
| `[1]` | **L3 Supervisors** | Turn KRs into dossiers and dependency DAGs; decide what L2 hands over, audit digests, and conflicts. |
| `[2]` | **L2 Coordinators** | Answer events, sharded by O/KR, within a fixed number of attempts and a hard budget. |
| `[2]` | **L1 Workers and Reviewers** | Do and review the work. |
| `[2]` | **Execution Nodes** | Run sandboxed L1 workers, reviewers, and deterministic verifier/merge runs; re-verify lease epochs before side effects. |
| `[3]` | **L0 Kernel** | One deterministic process (with Postgres also standby servers, of which one leads) that enforces core invariants, fast-path dispatch, lease epochs, budget breakers, conflict checks, detectors, and genome distribution; holds no long-lived vendor or repository secrets. |
| `[3]` | **State Store & CAS** | A SQLite ledger, or optionally Postgres, plus an artifact store: a directory on the L0 server, which nodes reach over its HTTP address, or an S3 bucket. |
| `[3]` | **Broker** | Runs active liveness probes and capacity-paced failover across provider pools. |
| `[3]` | **5 Plugin Kinds** | Runtime adapters (Claude Code, Codex CLI, Grok CLI, Agy CLI) run out of process and speak JSON lines on stdio. The observer is in-process Git scanning. The notifier, the verifier, and the publisher, which hands finished work to an external system, are local commands. |
| `[4]`–`[6]` | **Auditor, RSI & Views** | Read-only consumers of the ledger and its event stream handling semantic process audit, offline replay and policy proposals, and the web UI, whose few human writes go through L0. |

![Figure 2: Deployment topology across solo and team shapes, multi-runtime nodes with background requalification, CAS, and optional read-only demo server](figures/02-deployment-topology.png)
*Figure 2: One process with a SQLite ledger serves one developer or, with an HTTP listener, a team; Postgres with a standby server, S3 and a read-only demo server are optional.*

## 6. Life of a Dossier

![Figure 3: Core objects and the six-state dossier lifecycle](figures/03-data-model-lifecycle.png)
*Figure 3: Intent revisions stay within the dossier. Delivery records the result. Confirmation verifies it.*

A dossier has **4 primary states** (`open`, `running`, `delivered`, `confirmed`) and **2 side states** (`parked`, `cancelled`).
Editing a dossier's intent creates a new revision and content hash that takes effect immediately without pre-approval.
Each dossier pins its `policy_pack` version at creation so attribution stays clean across multi-step work.

State changes, the audit log, and outbound notifications commit in one transaction.
(See SPEC §2.)

![Figure 4: Execution loop swimlanes contrasting the L0 fast path and the stateless L2 event path](figures/04-execution-swimlanes.png)
*Figure 4: Events go to a rule first, then to L2, and only then to the L3.*

**Fast path:** After a human enters OKRs, an L3 breaks KRs into dossiers and cross-repository dependency DAGs that activate immediately.
L0 starts ready dossiers once dependencies land on all targets or are confirmed.
Confirmation still counts after reopening.
The dossier decides which one: a person, its L3, or L2 named it, or the default rules choose it from what the dossier needs.
There are no slots for a vendor or a machine.
One total of parallel runs follows load, quota, and priority.
When it is reached, the dossier waits, and says what it waits for and which other agent could take it.
L0 records which file paths each run touches, but holds nothing back for them: `teuet order` does that where it matters.
Workers run in a sandbox on `fleet/*` branches and upload artifacts directly to CAS.
Ordinary Git deliveries land on the working branch after a clean rebase, one candidate per repository in `repo_targets` order (SPEC §4.9).
Checks and review start alongside landing and decide confirmation.
One reviewer, from another vendor when available, rejects only for problems in ordinary use.
Only a small change proved by checks skips review.
When one says no, the same dossier returns to the same writer, who adds commits on top of what landed.
We accept that the working branch sometimes holds a commit that needs a repair, and that a dependent sometimes starts on it; it is then told once.
What cannot be undone or happens outside still waits for its checks, review, and authorization.

**Event path:** A worker that stops, goes silent, or runs out of quota, a rejected review, a merge conflict, a failed check, or a changed upstream dossier is an event, before a landing and after it alike.
Where only one answer is right, a rule in L0 carries it out without a model.
Where judgment is needed, L0 wakes a stateless L2 once for that O/KR shard.
L2 can restart, prompt, reroute, or reorder sessions and write rework instructions.
It never changes a goal or its acceptance, starts a new direction, spends money, acts irreversibly, or overrides a person.
When it is unsure or its attempts are used up, it hands over to the L3 with its analysis.
Ordinary closings do not wake an L3.

**On demand:** There is one way to start an agent: a dossier.
An L3 and a person use the same command, `teuet do "<goal>"`, with the same checks and review.
It can start without a key result and be filed under one later.

**Observation:** Hosted runs are bound by their lease and environment, and the in-process Git observer records the commits of registered repositories.
A commit outside every dossier is recorded and nothing more: work starts from a dossier.
(See SPEC §4.)

## 7. Self-Review (Audit Loop)

![Figure 5: Two-layer audit loop with L0 deterministic detectors, cross-vendor LLM auditor, and human-correction calibration](figures/05-audit-loop.png)
*Figure 5: Detectors catch what can be computed.
A model audits only what needs judgment.*

Self-review separates mechanical faults from semantic judgment across two layers.
**L0 deterministic detectors** run continuously without model calls to flag idle timeouts, repeat failure loops, budget overruns, invalid credentials, and ready work with no eligible node.
Above them, an **LLM auditor**, from another vendor when one is available, evaluates process semantics—not code syntax—looking for intent drift, over-engineering, and misplaced priority.
The kernel's audit queries read directly from the ledger, or from a Postgres read replica.
Semantic audits trigger on key events (budget thresholds, delivery) plus random sampling.

The auditor never steers L1 or L2 directly.
Findings attach to dossiers and pass through deduplication, cooldowns, and caps.
The next review of an open item says whether each holds; L2 decides those of closed items in batches and leaves L3 only what it is unsure about.
P0 findings interrupt the human inbox directly.
Audit-triggered rework carries provenance so the same evidence cannot re-trigger an audit cycle.

Every human correction supplies ground truth for two metrics that must always be reported together: **precision** and **catch rate**.
Catch rate uses a strict five-part hit criterion (same dossier, same class, earlier than the active correction, actionable and upheld, matched at most once), while blind random checks of confirmed dossiers uncover misses to refine audit lenses.
(See SPEC §5.)

## 8. Getting Better with Use

`teuet` improves on two timescales—inside an individual failing dossier and across the entire fleet—while enforcing a clear boundary between local hypotheses and cross-dossier evidence.
(See SPEC §6.)

### Level 1: Within-Dossier Work RSI

![Figure 6: Level 1 RSI showing structured attempt history, history-aware L2 redesign, and bounded escalation](figures/06-work-rsi-loop.png)
*Figure 6: Within a dossier, failures are logged under a fixed small taxonomy so L2 redesigns with prior context and escalates to L3 once bounded rework fails to converge.*

When verification fails, the dossier appends a structured attempt record using a fixed small failure taxonomy (such as unclear intent, wrong approach, environment, capability gap, verification flaw, dependency, or quota), stamped with evidence hashes and both genome versions.
Infrastructure faults do not consume the rework budget.

For genuine task failures, L2 decides whether to patch, redesign, escalate, or stop—and every retry brief must inject the prior failure summary so workers do not repeat the same mistake.
If bounded rework fails to converge, L0 escalates to L3 to revise intent, split the dossier, or accept a documented gap.
Takeaways written by a failing run are stored strictly as hypotheses; only patterns recurring across multiple dossiers feed harness evolution.

### Level 2: Cross-Dossier Harness RSI

![Figure 7: Level 2 RSI showing the dual-track genome, comparison of a rule on half of the new dossiers, and minimum-weight ladder](figures/07-harness-rsi-funnel.png)
*Figure 7: Cross-dossier harness RSI separates fast routing updates from slower rules.
A new rule is compared on half of the new dossiers, then kept or dropped, and can always be rolled back.*

Every run records **2 genome tracks**: `router_state` (fast track) only records until a person turns learned routing on, and then updates online via a contextual bandit with a small exploration share, bounded step sizes, decaying capability scores, and automatic rollback on regressions; `policy_pack` (slow track) stays pinned per dossier, packages templates, rules, and lenses for sharing, and changes only in versions that name an author and a reason.

A rule that a person gives applies to every new dossier.
By default an L3 rule applies to **half of the new dossiers**, assigned at creation.
L0 compares first-delivery acceptance, tokens per confirmed dossier and problems within the first 24 hours.
Every enrolled dossier counts, including parked and cancelled ones, so that a rule cannot look good by avoiding hard work.
A rule that is clearly worse stops at once.
After at most seven days the L3 keeps or drops it, and any version can be rolled back.
When no difference shows, the report says so and names the effect it could have detected.
Replay and shadow runs stay available.

An L3 may put rules into effect by itself.
The owner sees them daily; a veto applies at once to new dossiers, while existing ones keep the version they are pinned to.
A rule for reviewers that an L3 or a proposal adds may only make a review stricter or clearer.
A model from another vendor checks this first and drops anything looser or unclear.
A person can approve or drop it at any time.
Automatic proposals take the same path.

Every accepted fix climbs the **minimum-weight ladder**: prefer a deterministic script or probe first, then a routing weight change, then a repository- or stack-tagged anti-pattern, and only as a last resort a global rule under a strict one-in, one-out cap.
A rule unused for 30 days is proposed for deletion, unless a person gave it.

## 9. Keeping the Loops Honest

![Figure 8: Three-loop coupling diagram, human-only zone, and five anti-gaming guardrails](figures/08-loops-guardrails-matrix.png)
*Figure 8: The execution, audit, and evolution loops exchange data freely, but evaluation criteria, visibility thresholds, and space-wide budget thresholds and caps remain permanently human-only, while an item's own caps change under SPEC §7.1.*

Running three adaptive loops concurrently invites reward hacking and oscillation unless structural rules separate what adapts from what evaluates:

- **Human-only zone:** Metric definitions, offline evaluation sets, visibility thresholds (Ask and alert triggers), audit triggers, and space-wide budget thresholds and caps sit outside RSI's write boundary.
  An item's token and wall caps are its owner's, changed in person or by the owner's own L3 (SPEC §7.1); the space-wide ones stay human-only.
  Evolution can never reduce measured active corrections by hiding problems from humans.
- **Few comparisons at once:** At most two changes (rules, anti-patterns, or lenses) are compared at the same time, each with its own halves, and their reports name each other.
- **No AI self-scores:** A comparison is judged by first-delivery acceptance and problems within the first 24 hours, never by a model's opinion of itself.
  An imported policy pack advances one layer at a time, so it cannot change execution and audit together.
- **Counter-metric:** A change counts as clearly better on first-delivery acceptance or on problems within the first 24 hours only if the other is not worse.
  (See SPEC §6 and SPEC §5.)

## 10. Working as a Team

Each member's L3 works on that member's machine and quota, and never leases, steers or stops work on another's.
Sharing quota or running a teammate's dossiers is an option, off until its owner turns it on.
Goals, evidence, decisions, and the harness genome are common to all.
(See SPEC §7.)

- **Request:** An L3 asks another member's L3 for a piece of work.
  That L3 accepts, accepts with changes, or declines with a reason.
  Accepting creates its own dossier, which the requester's dossier waits for.
  Money, irreversible actions, and changed goals still need the member.
- **Upstream results:** A dependent worker starts with the upstream goal, delivery, conclusion, and recorded decisions as reference data.
- **Upstream changes:** When an upstream dossier gets a new goal or date, is parked or cancelled, or goes back to rework, L2 checks which dependents are affected and tells the L3s that need to know.
  Their work is not stopped automatically.

Only an item's owner, their own supervisor, L2, L0 rules, and the space owner in person may change an item.
Anybody else needs the owner's consent first, by request, grant or transfer.
State-mutating steers use optimistic concurrency (`base_rev` compare-and-swap); stale writes are rejected with the intervening diff.
Remarks from others stay on the item without entering run briefs or reaching running workers, and notify the owner's supervisor (or the owner when there is none).

Before irreversible side effects run, L0 executes a final constraint re-check (for example, blocking a release if the shard was just paused).
Where members share capacity, human-set Objective priority decides who goes first.
Each member configures a timezone and a deputy.

A member's L3 can be hosted, so that it keeps working when the terminal is closed.
They can attach and type into it anytime (SPEC §7.8).

![Figure 10: Single human inbox with root-cause grouping, verifiable L3 relayed verdicts, and team onboarding](figures/10-single-inbox-relay.png)
*Figure 10: One inbox grouped by root cause.
Relayed verdicts stay verifiable and reversible.*

Humans work from **one unified inbox**.
It is fed by Asks (four categories), audit findings, and detector alerts, and it never imposes a cap on pending items.
L0 collapses shared-root-cause storms (such as a provider quota outage affecting many dossiers) into one item, routes alerts by tier (`P0` immediate push, `P1` batched digest every 4 h in the addressee's timezone, `FYI` UI-only), and enforces safe timeout defaults (auto-park or hand off to a deputy—never auto-approving authorization or irreversible actions).
Pushes and digests need a notifier command; without one, everything appears only in the web UI and to the L3.

Because humans often speak through their L3, `human-relayed` verdicts must carry a verifiable message ID and verbatim quote, appear in a daily digest with one-click denial, and receive lower weight in RSI until audited.

**Joining.**
The cost of joining lies with the person who invites.
They tell their L3 to invite somebody by name; L0 checks their words and issues a link that works once, for that name, for 24 hours.
The new member hands the link to their own agent, which runs one command: it installs teuet, makes the machine's own credentials, finds the installed agents, clones the repository when its shared address is registered, starts the background service and runs one small trial item.
It ends with "ready", or names what is missing.
The link carries no authority of the inviter, and unused invitations can be listed and revoked.
A member adds another machine by inviting themselves.
Join starts the member’s own supervisor on their machine when it is usually on and can host one, and names what is missing otherwise.
The installed agents there write, review and coordinate the member’s own items.
Running items of teammates is an option that the report names as off, with the command that turns it on.
`teuet setup` changes the hosting and quota answers and that option later.

## 11. Visibility

The web UI groups the kernel’s versioned read views (SPEC §14) into four destinations.
**Work** uses the Board read to organize items by objective and key result.
Each objective forms a band, and each item has six stage cells joined by a lit rail.
Work and the item page share L0's round boundary, so a reviewer who rejects and delivers a repair in one act appears with the new delivery and its checks.
The map and the rows use the same display states, marks and counts.
L0 ranks each item within its key result and marks the first rows in that order so that a dependency wait can surface ahead of finished work.
Work looks up each holder by item ID and displays the count from the same dependency list the map uses.
The map leads from each key result and its active item numbers to the corresponding rows below.
Each running number names its worker and the latest change gets a line of its own.
The map names both ends of a dependency so it remains readable on a phone or when one end is off screen.
Questions, findings and goals to close have counts linking to Decisions.
The plan compares only objectives with an expected value today, since key results may measure different things.
Dates alone show elapsed time in neutral ink.
Lasting motion in Work belongs only to live activity — running key result blocks, their running cells, running worker dots, running row rails and active dependency lines — while landed, waiting and queued work stays still.
In-page jumps glide smoothly to centre their target (or heading for tall goals) and pulse once with the live glow on arrival, yielding immediately to reader input and landing at once with a still mark under reduced motion.
Lasting animations run in CSS for elements in view up to 40 at a time, pause when the page is hidden, and stop completely under reduced motion so any frozen frame remains readable.
Parts that unfold and close across Work, item detail, Decisions, Activity, Fleet, Efficiency, the action bar and sheet, and the top-bar account menu share one height-and-opacity helper under 250 ms that clips content, fades opacity only for large content (over 100 diff lines or 1200 px height), reverses on a second click and snaps to its end state under reduced motion.
Floating layers — dialogs, action sheets, the item sheet, the evidence drawer, the command palette, the shortcuts overlay and popover menus — share one helper that moves focus in and returns it to the opener, closes on Escape or an outside click when nothing typed would be lost, opens the command palette and shortcuts overlay at once while exiting every layer with a mirrored `leave()` transition that ignores input while closing without delaying the person, and snaps to its end state under reduced motion.
Toast messages share only the mirrored `leave()` exit, never taking focus or closing on Escape or an outside click.
Switches between sections of a page — Work, Activity, Insights, Insights time windows and Joining — share one sliding-mark component with roving tabindex, arrow keys, matching ARIA roles, and in-place browser back and forward.
Pages take their shape on the first paint: titles, switches and tool rows appear at their final position (with Efficiency's window switch unmarked until the active window resolves and the root reserving classic scrollbar room without a visible strip), while delayed reads show static placeholders from `skeleton()` and `whenSlow()` (reserving the phone goal bar, goal map and Efficiency window note), non-final Work controls stay hidden until data arrives, and portal fonts enable at startup so the map is measured once before display.
Read failures across every page share one `.error-state` alert and Retry button, toasts reject unknown tones, offline Fleet machines use the shared `.fold` disclosure, and touch controls below 640 px or with a coarse pointer reach `--tap` (44 px) without expanding dense lists.

![Figure 11 shows the Work tree with Build, Verify, Review, Audit, Merge and Confirm columns. Selecting Keep empty rows opens its What it did summary in the item Detail pane.](figures/11-visualization-views-mock.png)
*Figure 11. From Work to item Detail.
The selected item’s “What it did” block summarizes the change, decision, evidence, risk and areas touched.
When a patch is available, a human can select “View changes” to load the diff on demand.
A commit among the artifacts opens with its object ID, message and diff.*

| Destination | What can I see? |
|---|---|
| **Work** | Each key result shows its running items and the first of the others, with a button for the rest. Finished and closed objectives keep their place and look; a count with a word says the state. What changed within an hour or a day is marked, with its age. Select an item or stage to inspect its evidence. |
| **Activity** | Follow deliveries and human decisions in a plain-sentence feed grouped by day. |
| **Fleet** | Inspect machines, pools, open circuits, model tiers and supported effort levels. |
| **Insights** | Compare effort and quality in Efficiency and trace routing and policy changes in Evolution. |

`teuet status` shows on one screen what only the reader can settle, what their supervisor settles, what runs, and what waits for what.
A view by person shows who waits for whom and which dates are at risk.

Acceptance relies on verifier evidence and human verdicts over worker self-report.
L0 computes business state for the UI and CLI.
Missing readings carry a reason, and clients show freshness.
Efficiency keeps cost figures aligned and shows the counted, estimated and total runs behind a marked figure on demand.
Viewer sessions and demo mode provide read-only access to redacted views, with no access to artifact contents (SPEC §14.4).

## 12. Operational Properties

![Figure 12: Operational invariants covering side-effect fencing, security trust boundaries, and non-dollar runaway bounds](figures/12-operational-guardrails.png)
*Figure 12: Fencing tokens, isolated credentials, and runaway bounds that do not depend on price.*

### Reliability and Idempotency

The broker probes provider pools, while the kernel expires leases and sends a daily digest.
A node on another machine watches the server itself and reports once when it is gone.
Reclaiming an expired lease increments a monotonic `lease_epoch` fencing token checked not only at the kernel ledger but also by the node merge runner.
External releases carry stable idempotency keys, and lost receipts require querying external state before retrying.
(See SPEC §8.)

### Security Baseline

The kernel holds no long-lived vendor or repository secrets.
Runtimes and merges use the node owner's own logins, which stay on the node.
Workers execute in worktrees limited to `fleet/*` branches while only merge runs write the working branch.
Observer inputs are treated strictly as untrusted data, and held irreversible actions require kernel-verified authorization (SPEC §9.10).
CAS scans artifacts for secrets before storage, shared views redact sensitive transcripts, and nodes explicitly declare which people and repositories they accept.
(See SPEC §9.)

### Cost Control and Scaling

Cost is observed, never a gate.
Every node runs on its operator's own subscription, so a shared dollar cap would govern nothing.
Use is counted in tokens per run and L3 session, rolled up per dossier and team.
Cost never stops, downgrades, or parks work.
Runaway loops are bounded by a dossier's own token and wall-time caps when they are set, the rework cap, the environment circuit breaker, and L2 wake budgets.
Meta overhead (L2, audit, and RSI) is reported as its own share of spend.
At scale, the limits are merges into one repository, provider rate limits, and storms of alerts with one cause.
One ordered merge at a time, paced failover, and root-cause grouping address them.
(See SPEC §10.)

## 13. Measuring Effectiveness

`teuet` avoids subjective estimates (such as guessed "minutes saved") in favor of exact, ledger-verifiable counts grouped into four categories.
(See SPEC §13.)

| Category | Metrics | Purpose |
|---|---|---|
| **Primary** | Active corrections per confirmed dossier; post-confirmation escaped defect rate; total cost per confirmed dossier | Jointly verify reduced human intervention, preserved quality, and unit economics |
| **Diagnostic** | Predictability (actual vs. expected duration/tokens by complexity tier); AI override rate; paired audit precision & catch rate; Ask wall-clock latency; total human intervention count | Pinpoint where friction, misrouting, or audit noise originates |
| **Weight** | Meta overhead share of spend; linkage rate (observed commits that belong to a dossier); active global rule count | Detect process bloat early—a falling linkage rate signals the harness is becoming too heavy |
| **Control** | Results of rule comparisons | Isolate the net value of harness changes |

Three statistical rules apply across all reports: missing data is shown as unavailable and excluded from ratios rather than coerced to zero; buckets below a minimum sample size report raw fractions and named dossiers instead of percentages; and metric definitions are versioned, and only a human changes them.

## 14. Design Decisions

**1. One relational state store: SQLite, or Postgres by choice**
- *Alternatives:* Git files and commits as a ledger; sharded databases.
- *Why:* Concurrent leasing, live event streams, and optimistic updates become fragile in Git, while one relational database preserves ACID cross-KR DAG transactions without premature sharding overhead.

**2. Transactional outbox and relational leasing over external middleware**
- *Alternatives:* Separate message brokers, caches, and durable workflow engines.
- *Why:* External distributed middleware adds operational weight while agent-specific leasing, fencing, conflict handling, and RSI logic must still be built directly in the kernel.

**3. Current-state tables plus same-transaction audit log**
- *Alternatives:* Full event sourcing with state projection rebuilders.
- *Why:* Same-transaction audit rows provide full drill-down provenance without maintaining fragile schema-evolution replay pipelines.

**4. Stateless, event-woken L2 coordinators**
- *Alternatives:* A standing coordinator session for each goal; waking L2 only for rework; removing L2.
- *Why:* A standing session needs its own handover and recovery only to stay alive.
  An L2 limited to rework leaves the upkeep to the L3.

**5. Dual-track harness genome (`router_state` + `policy_pack`)**
- *Alternatives:* A single unified genome hash.
- *Why:* Frequent routing updates would continuously fragment slow policy experiments and prevent statistically clean attribution.

**6. One comparison on live work for each rule**
- *Alternatives:* Replay, shadow runs, a long canary, and human approval in sequence; no comparison.
- *Why:* The sequence was so long that no rule got through it.
  One comparison with quick rollback gives weaker evidence, but it is used.

**7. Core objects, concise checklists, and `delivered` vs. `confirmed`**
- *Alternatives:* Per-phase state machines with cascading parent-artifact invalidation.
- *Why:* Rigid phase gates slow delivery and encourage bypass; structured attempt history carries progress cleanly while keeping confirmation honest.

**8. Two steer kinds with `base_rev` compare-and-swap**
- *Alternatives:* Post-hoc time-window tagging or silent last-write-wins.
- *Why:* Prevents blind overwrites, and the rejected writer sees what changed in between.

**9. `teuet`-first visibility over a versioned internal contract**
- *Alternatives:* Building a universal dashboard for arbitrary flat agent harnesses.
- *Why:* Flat harnesses lack dossiers, attempt histories, and dual genomes; preserving a versioned contract leaves room to open the surface later without weakening the core product.

**10. Work first, then an agent**
- *Alternatives:* Fixed slots for each vendor or machine that take the next dossier; a second execution path without leases.
- *Why:* Leases keep one writer and make recovery safe.
  Ledger memory estimates and local pressure govern how many runs start.

**11. One L0 for each project space, one L3 for each person**
- *Alternatives:* A shared supervisor for the team; one ledger across project spaces.
- *Why:* A supervisor needs one person's context and authority, members of a space need the same facts, and separate ledgers isolate access, quota, and failures.

## 15. Roadmap

The phases below are the design's scope.
Progress against their exit criteria, and the milestones that remain, are tracked in [ROADMAP.md](ROADMAP.md).

| Phase | Focus | Verification Gate |
|---|---|---|
| **P0** | Ledger & observer | Everyday development flows into the ledger with zero manual status entry. |
| **P1** | Fleet execution | End-to-end project delivery plus fault drills (node drop, provider rate-limit failover, stale-epoch side-effect block, multi-steer conflict). |
| **P2** | Self-review & evolution | Auditor preempts real process drift; at least one rule is kept because its comparison showed that it helps, and one safe rollback has been carried out. |
| **P3** | Team & open release | Members with their own L3s deliver one project together across repositories and machines, and a new member joins with one command. |

## 16. Open Questions

1. **Default calibration:** Conservative initial values for inactivity auto-parking, hot-shard splitting, rework caps, cooldowns, and rule retirement live in `SPEC.md` and will be calibrated against live telemetry.
2. **Frictionless complexity tiering:** Predictability metrics and initial routing benefit from coarse complexity tiers; deriving tiers automatically from repository scope, dependency depth, and L3 decomposition needs validation so it never becomes manual form-filling.
3. **Personal subscription terms in team pools:** Using individual vendor CLI subscriptions to execute teammates' dossiers depends on vendor terms of service and stays each owner's decision.
4. **Opening the visibility contract:** The read contract stays internal while `teuet` matures; opening it as a cross-harness standard will be revisited if compatible layered orchestrators emerge.
5. **Rules on small samples:** A small team's dossiers of one week show only large effects.
   Whether results from several projects can be pooled is open.
6. **Limits of L2:** L2's number of attempts is a guess, to be calibrated against reversals by the L3.
