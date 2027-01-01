# `teuet` Specification

Normative behavior of the `teuet` kernel, its loops and its contracts (Apache-2.0).
[DESIGN.md](DESIGN.md) says *why* the system has this shape.
This document says *what* holds and wins where the two disagree about behavior.

---

## 0. Status and conventions

### 0.1 Normative language
The key words **MUST**, **MUST NOT**, **REQUIRED**, **SHALL**, **SHALL NOT**, **SHOULD**, **SHOULD NOT**, **RECOMMENDED**, **MAY**, and **OPTIONAL** are to be interpreted as described in RFC 2119 and RFC 8174 when, and only when, they appear in all capitals.

### 0.2 Conventions
- Field schemas are logical, not DDL.
  Types: `id` (opaque string), `ts` (UTC timestamp), `dur` (duration), `sha256` (lowercase hex content hash), `enum{…}`, `ref<Obj>`, `[]T`, `T?` (nullable).
- Every numeric threshold is a **default** unless stated otherwise; **Appendix A** lists them and who may change them.
- "Kernel" is L0.
  "Agent" is any model-driven actor.
  "Item" and "dossier" are the same thing.

### 0.3 Conformance
Conformance requires the core objects (§2), the dossier lifecycle (§3), the kernel invariants (§1.3), side-effect fencing (§4.10), ownership and steers (§7.1), the forbidden zone (§6.10) and the metric definitions (§13).
Everything else is RECOMMENDED behavior.
A statement marked "(not yet implemented)" is outside conformance.

---

## 1. Concepts and glossary

### 1.1 Layers

| Layer | Who / what | Model calls | Responsibility |
|---|---|---|---|
| **Human** | A team member | — | Enters Objectives and Key Results, sets priority, answers Asks, issues verdicts and corrections. |
| **L3 supervisor** | Each human's *own* agent session, or one hosted for a member on a node (§7.8) | Yes | Decomposes KRs into items; handles escalations and audit summaries; relays the human's verdicts. |
| **L2 coordinator** | Stateless wake function keyed by an O/KR shard | Yes, budgeted | Rework routing, ambiguity, coordination between items. Off the fast path. |
| **L1 worker / reviewer** | One run in one sandbox | Yes | Workers produce artifacts, reviewers judge them. |
| **L0 kernel** | Deterministic service | **Never** | Sole state writer: objects, scheduling, leases, budgets, ownership, inbox, detectors, genome distribution. |

Every action is attributed to a concrete **principal** (a human, an L3 session, a run, a node) through its token (§9.2).

### 1.2 Glossary

| Term | Definition |
|---|---|
| **Objective (O) / Key Result (KR)** | Human-entered planning tree; not core objects. An Objective carries a priority rank (§7.3). |
| **Handle** | `O{n}` / `O{n}.KR{m}` / `O{n}.KR{m}.W{k}`, derived by L0 from a creation **ordinal** that is monotonic in its parent and never reused. Only a move (§2.6) changes it. The CLI takes a handle wherever it takes an ID. |
| **Dossier (item)** | The unit of work, owned by exactly one KR. |
| **Run** | One execution by one actor in one role. |
| **Artifact** | Content-addressed output (design, commit, receipt, plan, log). |
| **Verdict** | Approve / reject / modify judgement on an artifact hash, with provenance. |
| **Ask** | A question to a human with a real choice, of exactly four kinds (§2.5). |
| **Steer** | An *event* by which a human or L3 directs an item (§2.7). |
| **Genome** | Versioned configuration: `router_state` + `policy_pack` (§6.1). |
| **Fast path** | Ready item → dispatch → node → merge, beside checks and review → `confirmed`, without L2. |
| **Working branch** | The branch an item names as its target; a team uses its integration branch. Items land there first and are checked there, so it can hold work that is not confirmed yet. |
| **Release branch** | Moves only forward, to a commit whose items are confirmed and whose full checks passed. Moving it is a release, a separate step and never a consequence of an item landing. No item names it as its target. |
| **Landed** | The delivery is on the working branch. Its checks and review decide whether it is confirmed. |
| **Confirmed** | The only completion state that counts in metrics. |
| **Active correction** | A human intervention that no Ask solicited (§13.1). |
| **Shard key** | `O:<id>` or `KR:<id>` (optionally `#<bucket>`), the unit of L2 mutual exclusion. |
| **Lease epoch** | Monotonic fencing token issued with each lease (§8.3). |
| **Meta overhead** | Cost of L2, audit and evolution as a share of total cost. |
| **L3 brief** | Kernel-generated summary with which a supervisor resumes in a fresh session. |

### 1.3 Kernel invariants
- **K1 — Single writer.**
  All state mutations go through the kernel.
  No other component writes state tables.
- **K2 — Determinism.**
  The kernel MUST NOT call a model.
  Every kernel decision is reproducible from stored state and configuration.
- **K3 — Transactional audit.**
  Each state mutation, its audit row, and its outbox row MUST commit in the same transaction.
  The renewal of a member's hosted L3 lease within its epoch (§7.8) has no audit row: the lease row says it.
- **K4 — State is computed once.**
  Dashboards, CLI, and plugins MUST NOT derive object state; they read kernel-computed state.
- **K5 — No secrets.**
  The kernel MUST NOT store vendor or repository secrets (§9.1).
- **K6 — Stale writes are rejected.**
  Any receipt or mutation carrying a stale lease epoch or stale `base_rev` MUST be rejected (§7.1, §8.3).
- **K7 — Missing is not zero.**
  A missing measurement MUST be represented as unavailable with a reason, never as `0`.
  A measurement that exists but is older than its reading's natural freshness bound (a heartbeat/lease TTL, probe interval, or similar existing interval; §14.2) MUST be marked stale rather than shown as current; a reading with no such bound is never stale.

### 1.4 Context model
Durable memory lives in the ledger, never in a model's context window.
An actor whose context grows with fleet size or time is a design defect.

| Actor | Context lifetime | Context size |
|---|---|---|
| L1 worker / reviewer | One run | Brief, attempt summary, workspace |
| L2 coordinator | One wake, rebuilt from the ledger every time | Short and hard-capped (§4.2) |
| L3 supervisor | Long-lived, replaceable at any time by a fresh brief (§7.6) | Kernel summaries and briefs, never the raw event stream |
| Auditor | One audit run | The triggering item and its direct dependencies |
| Proposer | One offline batch | The signal cluster |

Each space keeps one **"what holds now"** page (`teuet known`) for decisions, limits and traps that neither code nor repository rules show.
It is empty by default, at most **3 KB** as rendered (a larger write or one with a secret is refused) and stored as append-only versions in `l3_journals` under the reserved `space:known`.
- An entry is immutable: ID, text, source (`person` or `supervisor`), whose it is, date and basis.
  The basis is an item for a supervisor's conclusion, a verifiable message and quote for a relayed entry, and nothing for a person's own.
- Workers, reviewers and L2 get the page at lease time, before the item and never in a resume delta; supervisor briefs carry it.
- Only members and their supervisors write: `add [--replaces <id>]` and `remove`, with `--expected-version`, and `--reason` to replace or remove.
  When another member's supervisor replaces or removes a person's entry, that person is told.
  Changes appear in Activity and in other supervisors' briefs.

---

## 2. Data model

The core objects are Dossier, Run, Artifact, Verdict and Ask.

### 2.1 Dossier

| Field | Type | Notes |
|---|---|---|
| `id`, `kr_id` | id, ref<KR> | Exactly one KR. |
| `owner` | principal (human) | The member whose item it is (§7.1). For an item an L3 creates, L0 sets the L3's member whatever owner was requested. |
| `rev` | int | Incremented by every state-mutating change; target of `base_rev` CAS. |
| `intent` | object | `{intent_rev, goal, acceptance:[]Check, design_first?, sha256}`. A change makes a new `intent_rev` and hash and needs no approval. `design_first` resets to `false` on each new goal revision unless given again. |
| `acceptance[]` | Check | `{id, kind:enum{probe,mutation,human,review}, spec, required, fail_on_base, final?, before_landing?, rule_id?}`; see below. |
| `complexity_tier` | enum{S, M, L}? | The creator's, or derived once at creation (Appendix A); `dossier.created` records `complexity_basis` as `declared` or `derived`. |
| `task_type`, `tags` | string?, []string | Routing context (§4.3). `requirement` and `design` mark an item filed so that another can depend on its note (§14.1). |
| `depends_on` | []ref<Dossier> | DAG; MAY cross KRs, Os and repositories; see below. |
| `repo_targets` | []{repo_id, branch?, paths_hint?, place?, publishes?} | One or more repositories, or none; see below. |
| `min_model_tier` | enum{low, mid, high, strong}? | Floor for the worker's model tier (§4.3). |
| `required_capabilities` | []string | Routing entries (§4.3): node capabilities, runtime/model constraints, preferences, and `machine:<node-id>`. A list with a contradiction or an empty part is refused. |
| `state` | enum{open, running, delivered, confirmed, parked, cancelled} | §3. |
| `waiting_on` | enum{none, deps, node, quota, budget, l2, l3, human, time, external}? | See below. |
| `attempts`, `rework_count` | []Attempt, int | §4.6; the count holds only failures that consume budget (§4.5). |
| `approach` | text? | Current hypothesis; each rework brief replaces it. |
| `priority` | int? | Non-negative, lower first within the Objective (§7.3). |
| `policy_pack_ver` | version | **Pinned at creation** (§6.6). |
| `budget` | {tokens_cap, cost_cap, wall_cap} | §10.1. A cap not above 0 is refused. |
| `park_reason` | {kind, text, reactivate_when?}? | Required when `state=parked`. |
| `delivery` | {artifact_sha256, intent_rev, delivered_at}? | Set at T3. |
| `confirmed_at`, `confirm_basis` | ts?, enum{probe, human}? | Set at T4: `probe` for verifier evidence alone, `human` for an approval. |
| `created_by`, `created_at`, `last_event_at` | | `last_event_at` drives auto-park. |

**Checks.**
Use `probe` for all that a command can check and `human` only when the owner asked to judge the item.
`mutation` is opt-in, needs exactly one repository and a parseable spec, and passes like a probe.
`fail_on_base` (default `false`) needs a `probe` and exactly one repository: the verifier requires the check to fail on the commit the delivery was written on and to pass on the delivery.
An unobtainable base commit is inconclusive.
`before_landing` (default `false`) requires a repository target and a required command check other than `scoped-go-test`.
Use it for content that must stay out of the branch history, such as a forbidden word in a commit message.
The item shows which checks must pass before landing.
Only L0 sets `rule_id`, on checks it adds for a rule (§6.5).

**Dependencies.**
A cycle is refused with its path.
A start dependency holds the start until the named item is `confirmed` or its current delivery has landed on all its targets, also while its checks, its review or a person's acceptance are still open.
If the named item is sent back later, the dependent is told once (`upstream_changed`, §4.2).
A publication outside lands only after its checks and review, so there the start waits for both.
A merge dependency (`merge_after`) holds only the merge until the named item is `confirmed` or its current delivery has landed on all its targets for the current goal.
A cancelled item or an item without a merge cannot hold a merge order.
The status names the unreleased dependency and its state, and the owner's L3 brief a cancelled one.

**Targets.**
`branch` is the branch the item lands on; a short name means `refs/heads/<name>`, and several items may name the same one.
L0 refuses a fleet branch, a branch on an external place, and one missing from the repository's target list (§4.10) or, when that list is empty, one the last scan did not find; before the first scan it accepts any.
No steer changes the branch.

| `repo_targets` at creation | Result |
|---|---|
| Absent | The only registered repository with a checkout; refused when several have one; empty when none has |
| Empty (`--no-repo`) | No outside target: the item delivers a `bundle` (§2.3), ends with its review and checks and reports `no_target`; `fail_on_base` and `mutation` checks are refused |
| An external place (§4.10) | The item's only target, with the limits of a bundle. L0 sets `place`, and `publishes` when the place has a publisher; without one the item is an operation |

**Waiting.**
`Dossier.Wait` alone says for whom an item waits, why, since when and until when.
Status and the item page show the same wait and deadline as JSON.
An Ask, a quota reset or a scheduled retry supplies its deadline when known.
Otherwise L2 has 2 hours, L3 has 8 hours, and other system waits, including a queued round without a lease, have 60 minutes from the wait or its last item event, whichever is later.
A person without an Ask and an active dependency have no known deadline.
A wait for a place, memory, machine load or a run limit on an online machine with a live lease has no deadline of its own.
The view names the live runs as the reason for having no deadline.
The first that applies counts: an Ask that holds the run (including a timed-out `keep_waiting` question until answered, withdrawn or superseded, except expired work requests), a dependency, a paused KR, a cap, a decision only a person can make, a time or outside party (behind a quota or L3 hold), a recorded hold.
`secondary_detail` names the other cause.

Invariants: **D1** an item belongs to exactly one KR.
**D2** unregistered repositories and nonexistent dependencies are refused.
**D3** `cancelled` is terminal; `confirmed` ends only by a reopen (§3.2).
**D4** an item has no phase states or labels; progress is `intent_rev` and `attempts`.
**D5** every attempt, retry and scope correction for one goal belongs to the *same* item, corrected in place by a `goal_acceptance` steer (§2.7).
A new item is filed only for a different goal or for follow-up work, linked by `depends_on`.

### 2.2 Run

| Field | Type | Notes |
|---|---|---|
| `id`, `dossier_id?` | | `dossier_id` is null for coordinators, proposers, audits of a random sample, reviews of a rule (§6.5) and batch suites (§4.11). |
| `role` | enum{worker, reviewer, coordinator, auditor, proposer, verifier, merge} | `verifier` and `merge` use no model. |
| `kind` | enum{item, shadow, audit, sample, rule_review, batch_suite, fleet} | Not stored: set from role, item, proposal and trigger when the run is created, read or received. `item` works on its item, `shadow` tries out a proposal (§6.4), `sample` is a blind review (§5.6), `fleet` is any other run without an item. |
| `runtime`, `model`, `model_tier`, `pool_id` | | Chosen at the lease (§4.3); none before it, and none ever for `verifier` and `merge`. |
| `node_id`, `lease_epoch` | ref, int | §8.3. |
| `router_state_ver`, `policy_pack_ver`, `known_version`, `intent_rev` | | What the run was actually given: genome (§6.6), space page (§1.4, 0 when empty), goal revision. |
| `tokens`, `cost`, `cost_basis` | | Of this run only; `cost_basis ∈ {measured, estimated}`. The stored `cost` and `cost_basis` record only what the runtime itself reported; when it reports none they are empty, and views, metrics and the command line estimate the cost from tokens at declared prices when read. Checks (`verifier`) and merges (`merge`) use no model and cost 0. An interrupted run records what it used or marks it unavailable (K7). `turns` counts observed model calls for Codex. `tokens_before_first_write` counts through the first call associated with an observed file write. The optional step measurements include median and peak tokens per call and tokens on wait-only calls. Absent measurements mean unavailable. |
| `cause` | enum{first, rejected, conflict, failed_check, goal_changed, interrupted} | Why L0 queued it, based for worker rounds on the latest previously leased worker run and relevant delivery evidence. A conflict round that is interrupted and queued again stays `conflict`. A repair requeued after lease loss stays `failed_check` if it started for a failed check. |
| `queued_at`, `leased_at?`, `ended_at?` | ts | `leased_at` is the first lease. Waiting ends there, working starts there. |
| `outcome` | enum{succeeded, failed, cancelled, lease_lost, outcome_unknown} | |
| `failover_from?` | ref<Run> | The run it replaces after a quota, auth or environment failure; the lease avoids that pool and node. |
| `provenance?` | enum{audit, steer, rework, scheduled} | `audit` blocks re-audit loops (§5.4). |
| `session_id` | string | Set by the first heartbeat that carries it, or at the lease when a session goes on (§8.7); the receipt confirms it. |
| `resume_node_id?`, `resume_run_id?`, `resume_brief_delta?` | | §8.7. |

Invariants: **R1** a run carries no phase label.
**R2** L2 and auditors are runs and are accounted like any other.

### 2.3 Artifact

| Field | Type | Notes |
|---|---|---|
| `sha256` | sha256 | Primary key, over `<type>\0<schema_ver>\0<body>`; excludes ids and timestamps. |
| `type` | enum{plan, design, patch, commit, test_receipt, bundle, acceptance_receipt, review, log, contract, other} | |
| `schema_ver`, `size`, `retention_class` | | |
| `cas_ref` | uri | Location in CAS (§11.3); the kernel stores only hash and metadata. |
| `secret_scan` | enum{clean, redacted, blocked} | MUST be `clean` or `redacted` before storage is acknowledged (§9.5). |

A **bundle** is the delivery of work without a commit: the JSON list of its files sorted by path, each with `path`, `size`, `sha256` of the plain content and `artifact_sha256` of the stored `other` artifact.
Files are stored unredacted or the bundle is refused.
Every worker run gets an output directory outside all checkouts, named in `TEUET_OUTPUT_DIR`; on rework the files of the current delivery are unpacked there first.
A delivery is the commits of its repositories plus, when that directory is not empty, one bundle of its files, held together by one hash (§4.9); an item without a repository delivers the bundle alone, and an item with one needs a commit before files count.
A refused bundle fails the run with class `failure` and the reason, and none of its commits is delivered.
The files reach the reviewer and dependent items, never a branch; a design run delivers none with a commit.

An artifact is tied to items by separate links (`artifact_sha256`, `dossier_id`, `intent_rev`, `run_id?`, `observation_id?`).

A `commit` artifact holds only a Git object ID, or for a delivery over several repositories or with files the list of its commit artifacts and, last, of its bundle.
With a delivery the node names for each commit the `patch` artifact of the same run and repository and hands over the commit message, at most 16 KiB, after the secret scan a patch passes (§9.5).
L0 refuses a receipt whose commit message fails that scan and records patch and message on the completion event of the run, in no table of their own.
`GET /api/v1/dossiers/{id}/commits/{sha256}` serves a commit of the item as text to whoever may read its patch: the line `commit <object ID>`, the message indented by four spaces, then the diff, repeated for each commit of a delivery over several repositories.
L0 takes patch and message from the newest run of the item that linked the commit and named them, else the patch of the newest run that linked the commit with exactly one commit and one patch.
A message or a patch that was not recorded is named in a line of its own, so the text never holds only the object ID.
The item page opens a commit as this text, with the diff in its diff view, and offers the same text as the download `<short object ID>.patch`.
Invariant **A1**: artifacts are immutable, and none invalidates another automatically.

### 2.4 Verdict

| Field | Type | Notes |
|---|---|---|
| `id`, `artifact_sha256`, `dossier_id`, `idempotency_key` | | |
| `decision` | enum{approve, reject, modify} | §4.4 for a reviewer's. |
| `findings?` | list | What the review found, each with its facts and whether it blocked (§4.4). |
| `reason`, `production_scenario?` | text | |
| `severity?` | enum{P0, P1, P2, P3} | Of a person's verdict and of older reviews. It decides nothing. |
| `provenance` | enum{human, human-relayed, l3-delegated, agent} | See below. |
| `principal` | principal | Token identity of the writer. |
| `source_msg_id?`, `quote?` | string, text | The human's message and verbatim words; REQUIRED for `human-relayed`. |
| `grant_ref?` | ref | REQUIRED for `l3-delegated`. |
| `spot_checked`, `denied_at?` | bool, ts | §7.5. |

| Provenance | Written by | Requirements |
|---|---|---|
| `human` | Human token, in the dashboard or the CLI | The person may change the item (§7.1) |
| `human-relayed` | L3 token | The supervisor's own member may change the item (§7.1); `on_behalf_of` is the item's owner or a member holding the owner's grant for it (§7.5); verbatim `quote`, and a `source_msg_id` that the message verifier accepted before the write (§7.5, §12.1) |
| `l3-delegated` | L3 token | A human's authorization grant that covers the decision, repository and item |
| `agent` | Run token | Reviewer, auditor or verifier output |

**Grants.**
Only a human creates, widens or revokes a grant; repository limits, expiry and revocation apply to every scope.

| Scope | What it allows |
|---|---|
| `verdict`, `verdict:<decision>` | A delegated verdict that never closes an item |
| `acceptance`, `acceptance except <name>,<name>` | An `l3-delegated` approval satisfying required `human` checks for confirmation, except the listed task types or tags (an empty or malformed list is refused); the L3's answers to Asks (§4.5) |

`grantee` is the member whose supervisor may use the grant.
A grant covers only items of the person who gave it, also older ones that name the person's supervisor as `owner`.
Whatever a grant says, items that `DeriveRisk` calls `irreversible` (task types `deploy`, `migration`, `release`, `publish`, `purchase`, or an irreversible side effect) and `authorization` or `irreversible_risk` Asks stay with the human.
A delegated approval carries no `human_intervention` mark, names the L3 and the grant in the item view and evidence, stands in the daily digest, and can be denied by the owner within 7 days (§7.5).

Invariants: **V1** only a human token can produce `provenance=human`.
**V2** a verdict whose provenance requirements are unmet MUST be rejected, not downgraded silently.

### 2.5 Ask

| Field | Type | Notes |
|---|---|---|
| `id`, `kind` | enum{authorization, irreversible_risk, product_tradeoff, field_acceptance} | No other kinds. |
| `addressee` | principal (human) | The item's owner unless routed otherwise. |
| `dossier_ids`, `root_cause_key?` | []ref, string | Several items share an Ask by root cause (§7.4). |
| `question`, `options`, `deadline`, `answer_verdict?` | | |
| `timeout_default` | enum{park, route_to_deputy, keep_waiting, take_fallback} | `take_fallback` is refused on opening; a stored one escalates to L3 and never approves or executes an option. |
| `tier` | enum{P0, P1, FYI} | §7.4. |
| `state` | enum{open, answered, timed_out, withdrawn} | |

Invariant **Q1**: authorization and irreversible actions are never executed by timeout.

When all items of an open or timed-out Ask have ended, L0 withdraws it as `obsolete`, in the same transaction or by the sweep, except `relayed_spot_check:`, `work_request_back:` and side-effect outcome-unknown Asks.
The head of the `root_cause_key` says what an Ask is about; the table `askRules` gives its rules.
L0 refuses `acknowledge` as the only option.
An Ask that goes to the supervisor first keeps its human addressee and shows `supervisor_since` or `owner_reason`; its first route to the owner is recorded as `ask.routed_to_owner`.

### 2.6 Relations
- O 1—n KR 1—n Dossier; Dossier n—n Dossier via `depends_on`.
- Dossier 1—n Run; Run 1—n Artifact; Artifact 1—n Verdict.
- Ask n—n Dossier; every steer attaches to exactly one dossier.
  A member or their supervisor may open an Ask with no dossier for that member alone, naming any relevant goal in the question.
  A run must name its own dossier.
- Audit findings (§5.3) are records attached to dossiers, not core objects.

#### 2.6.1 OKR restructuring
Humans add and edit Objectives and Key Results directly.
An L3 does so (title, owner, start and due date, expected values, target value, priority, close, reopen, move) only for its own person and with a verified relayed message (§7.5).
A KR owner's L3 may update `current_value` and the recheck rate without a quote.
It may also close a key result of its person without one when the key result has had items, all are confirmed or cancelled, and either its due date has passed or `--reason` says how the target was met; a status line that names `kr close` still asks for more on purpose and states before the command that the goal is met and the owner asks.
A key result without an owner belongs to the member who created it.
The event records the reason, or that the date has passed, and the supervisor; Activity shows both, and `teuet kr reopen` of the person opens it again.

| Command | Event | Rule |
|---|---|---|
| `objective edit`, `kr edit` | `okr.edited` | `kr edit --recheck <percent>\|none` sets how often closing items are checked again (§5.6) |
| `objective close\|reopen`, `kr close\|reopen` | `okr.closed`, `okr.reopened` | Refused with the list while an item beneath is open, running or delivered. Nothing new or moved goes under a closed goal; closed goals leave the active lists and keep their place in Work (§2.6.2) |
| `kr move <KR> --objective <O>` | `okr.moved` | Takes the next KR ordinal there; the handles of its items follow |
| `okr prune [--apply]` | `okr.pruned` | Human or L3. Lists or removes closed goals whose items are all `cancelled` and have no open Ask, finding, alert, or surviving dependent. Refused as a whole when the ownership check (§7.1) fails for any item. Audit history stays, and the event records removed handles, titles and IDs |
| `dossier move <D> --kr <KR> [--base-rev N]` | `dossier.moved` | In any state; takes the next W ordinal there. Leases, claims, runs and evidence stay |
| `dossier retitle <D> --title` | `dossier.retitled` | Human or L3; at most 80 runes, outside the intent hash. Without a title L0 derives one from the goal |

A handle replaced by a move stays in `former_handles` and keeps resolving; its ordinal is never reissued.
Every view and count reads the current binding.

Goals accept an optional member `owner`, calendar `starts_on` and `due_on`, and `expected`; KRs also single-line `target_value` and `current_value` (up to 120 characters).
`starts_on` is not after `due_on`.
`expected` holds at most 12 points, each a date and the value expected by then in the measure of the goal (for an Objective, whole numbers of key results met); dates rise, and values all rise or all fall (for an Objective they stay rising).
It is set, replaced and removed as a whole (`--expected 2030-01-01=0,2030-03-01=10`, or `none`) and keeps who set it and when.
Changing or clearing a set owner, date or `expected` requires a reason.
Items keep only their own date and otherwise inherit that of the KR.

L0 marks a date through three calendar days ahead as due soon and one before today as overdue, in the effective owner's time zone (else UTC); a set KR owner wins over the one derived from its open items.
Closed goals and finished items have no due status.
In the same time zone L0 calculates `plan` for each goal in Goals and Work: the share of the days from `starts_on` to `due_on` that has passed (0 to 1), the reached value and its target (for an Objective, closed KRs of all its KRs; for a KR, the numbers its values begin with), the value expected today, reached minus expected, and `behind` (below a rising course or above a falling one).
The expected value follows the straight line between two points and keeps the last value after the last date; before the first date it is unavailable, and after the last date `behind` is omitted so an expired expectation gives no judgement.
Nothing is filled in (K7): a missing `starts_on` is unknown, not the creation time, and without `expected` there is no difference and no judgement, only the reason `expected_missing`.
A closed goal has neither a time share nor an expected value.
One overdue alert per ID stays open until the date moves, the item ends or the goal closes; items that inherit rely on the KR's alert, which counts them.
The alert of a KR without a set owner goes to every owner of its open items, and one without any owner to the people of the space (§5.1).

#### 2.6.2 Display state (KRState and ObjectiveStatus)
Computed by L0 on every read, never stored (K4).
First match wins.

| Value | Rule |
|---|---|
| KR `achieved` / `paused` | Closed / paused |
| KR `no_work` | No item that is not cancelled |
| KR `landed_open` / `in_progress` | Confirmed count equals scope / otherwise |
| Objective `archived` | Closed |
| Objective `done` | At least one KR, and every one achieved |
| Objective `in_progress` | An item is open, running or delivered |
| Objective `idle` / `next` | Some item that is not cancelled / none |

Board lanes hold every Objective, closed ones included, in the order of their creation, whatever their state.
A closed Objective counts in no total.
Work shows them in this order with the same colours in every state; the confirmed count with a word (`652/656 in progress`, `2/2 closed`) says the state.

**Board display.**
L0 gives each item in scope one `display_state` from its headline.
A running stage reads `running`, a decision due from a person reads `person`, a dependency wait reads `blocked`, and a confirmed item reads `landed`.
Other open work reads `queued`, including a parked item whose headline still says parked.
Cancelled items have neither a display state nor a rank.
The five `counts` sum to the scope of the key result, objective or board, including unfiled work on the board and excluding closed objectives from board totals.
Within a key result `display_rank` starts at one and follows running, person, blocked, queued and landed, then newest `changed_at` first within each state.
Missing times follow known ones and ties keep the handle order of `rows`.
Work uses display order for both the first items and the expanded list.
Objective and key result heads keep their colours and show the count with a word, plus each positive count of running items, decisions due from people and blocked items.
The key result meter runs along the lower edge of its head.
The running item's headline names its stage, `worker` names the executor and model, and `running_since` gives the start of that stage's lease.
The key result's `latest_running` names the first running item in display order with a known change time.
Each entry in `holds` names the holding item and the items it directly holds, with both ends identified by item and key result.
Its count covers the open dependents in the board total, excluding parked items, and `standing_seconds` measures time since the holder's last change at the Board read.

**Work map.**
Work opens with the map of objectives in lane order, with a choice of all objectives or one.
The board reports whether the reading member owns any item in any state apart from a join readiness trial, omitting the field for nonmembers.
For a member who owns no such item, Work shows guidance in place of the empty message when the space has no objectives, or above the map when the member joined less than 14 days ago.
Getting started in the account menu keeps the guidance open for the lifetime of the page.
Each key result has a link to its band and each running, person or blocked item has a link to its row, revealing it even when folded.
The map shows every running worker and the latest running item with a known change time.
Up to 40 items have individual cells, then the bar uses proportional state segments with a minimum width of three pixels for running, person and blocked work.
A finished objective or one without running, person or blocked work takes one low row whose key result chips wrap rather than clip, and active key results appear before quiet ones inside an objective.
Closed and achieved objectives omit pace text rather than printing unknown, achieved key results without items show the achieved mark, and a running non-model role such as a verifier names its role instead of unknown.
An objective button reveals up to eight key results below its row in cell order, with a count to show the rest or show fewer.
Each line links to the same band as its cell and shows the handle, title, state and landed count out of the total.
On phones quiet objectives show only the heading until opened, while live blocks stay visible.
Each hold names its blocker once with the count it holds, shows the blocked count on the waiting block with up to six dashed arrows on desktop (largest holds first when both blocks are visible), and names the blocker on the waiting block in words when no arrow is drawn.
The map and rows share the state marks, including a check for landed work and a hollow ring for queued work.

**Work motion.**
Only live work carries lasting motion in Work: key result blocks with running items (a breathing glow and slow sweep), their running cells, running worker dots, the lit stage rail of a running row, and dependency lines (moving dashes in the hold direction with an occasional spark).
Landed, waiting and queued elements remain still.
Meters fill and counts rise once when they first come into view during a visit, and state changes receive a single cue.
A press gives visible feedback within 100 ms.
Parts and floating layers return along the same path in the same time, reversing from their current position on a second press.
Disclosures, including map key result lists and their extra lines, glide in clipped height and opacity, fading alone above 100 diff lines or 1200 px.
A page or section stays until its replacement is ready, with a placeholder taking its place after 120 ms.
Late content grows from the height already shown.
Live updates change only what changed and preserve open parts, typed text, focus and reading position.
Layers take focus immediately, return it to the opener and close on Escape or outside click when no typed input would be lost.
Messages float over content without moving it, taking focus or closing on Escape or outside click.
Reduced motion reaches the end state at once.
Read failures across Work, Fleet, Activity, Insights and the shell share one `.error-state` alert with a Retry button, toasts accept only the four defined tones (`info`, `ok`, `warn`, `danger`), and interactive controls below 640 px or with a coarse pointer reach `--tap` (44 px) without pulling dense lists apart.
Every in-page jump in Work glides smoothly to centre its target (or its heading when the target is taller than the window, without scrolling a row already fully in view) and pulses it once with the live glow on arrival, while opening a URL jumps at once and still pulses once.
Wheel, touch or keyboard input ends an active glide immediately, and the command palette follows its active entry smoothly except while a key is held down.
Lasting motion runs in CSS on `transform` and `opacity` only (`stroke-dashoffset` once, for the dial), only for elements in view, capped at 40 active animations at a time, and pauses while the page is hidden.
With `prefers-reduced-motion: reduce`, all motion stops, jumps land at once with a still mark that clears, meters and numbers stand at their final values, and dependency lines stay static dashed arrows.
A frozen frame at any moment still shows what is running, waiting, blocked or behind plan.
While a page waits on its first answer, parts known without data — titles, switches, filters and time windows — stand at their final place from the first paint, Efficiency's window switch leaves no button marked until the active window is known without changing size, the root keeps classic scrollbar room from the start without showing a track on short pages, placeholders from `skeleton()` and `whenSlow()` reserve the shape of the phone goal bar and goal map (hiding non-final map chrome, view switch and sidebar shortcuts until data arrives), fonts enable at startup so the map is measured once before it is shown, and cached pages still paint immediately.

**Board plan.**
The objective and key result carry their own `plan` (§2.6.1), with `difference_unavailable` on the corresponding Board lane or key result when a comparison is missing.
The board's `plan` sums reached, target and expected in closed key results for the `expected_objectives` open objectives with an expected value today.
Its difference is reached minus expected, with the same missing reason rule as for one goal.
The plan is behind when reached is less than expected and every covered objective has a current judgement.
The time share is the mean of those objectives' elapsed shares, or of all open objectives when none has an expectation today.
Any missing share leaves that mean unavailable with its reason.
Only a current judgement of `behind` qualifies for `furthest_behind`, the objective with the largest shortfall in key results, first created on a tie.
Dates alone give a neutral time mark, with no deficit or judgement.

### 2.7 Steer (event schema)

| Field | Type | Notes |
|---|---|---|
| `steer_id`, `dossier_id` | id, ref | |
| `author`, `on_behalf_of?`, `source_msg_id?` | principal | Human or L3 session; the last two when an L3 relays a human. |
| `scope` | enum{info, goal_acceptance, approach, priority, park, cancel, reactivate} | |
| `kind` | enum{append_only, state_mutating} | `append_only` exactly for `info`. |
| `base_rev` | int | REQUIRED for `state_mutating`; the CLI reads the current revision when none is given. |
| `payload` | object | By scope; see below. |
| `unsolicited` | bool | Computed by L0. False only when the steer cites an open Ask to its author, inside its window, about this item. Feeds *active correction* (§13.1). |
| `live?` | bool | `info` only; see below. |

**Goal steers.**
A `goal_acceptance` payload names what changes: `intent` (`goal`, `title`, `acceptance`), `repo_targets`, `depends_on`, `required_capabilities`, `min_model_tier`, `tokens_cap`, `wall_cap`.
- L0 keeps what is omitted.
  An empty list, `none` for the tier or 0 for a cap clears.
  A repository that stays keeps its `paths_hint` unless a new one is given.
  Only the member who owns the item changes its cap, in person or through their supervisor (§6.10, §7.1); the space owner and a deputy do not, and another member gets there only by a transfer or a work request.
  Set one or both caps in a separate steer without planning changes.
  Checks of active rules stay (§6.5): the result lists the checks added, removed and kept by a rule, and a clear that would change nothing is refused.
- A title, routing or cap alone keeps the intent revision, delivery and evidence.
  A changed goal text clears the approach.
- `teuet route <item> [<entry>...] [--tier] [--tokens-cap] [--wall-cap]` uses the same payload; its entries replace the list, and the single entry `none` empties it.

**Effect on runs.**
A routing change replaces incompatible queued bindings at once; a leased run finishes its round and its delivery counts.
A goal revision replaces queued work and ends outdated reviews at once; a leased worker may finish, but its receipt then delivers nothing, and the next worker goes on by §8.7 with a brief that names the changes.
`--now` ends the affected leased runs at once.
The report lists ended and continuing runs.
Platform refusal, account failure, cancel and park always end work at once.

**Notes.**
An `info` payload carries a `note`.
- `teuet say <item> <text>` reaches the running writer through `inject` when its adapter declares it (§12.2).
  The node reports the adapter's capability at startup and adds messages received since the lease to the first prompt.
  Without `inject`, L0 ends the running writer's lease and queues a continuation with the message at once, using the session and working directory of the interrupted run (§8.7).
  The continuation keeps the original cause and the stop counts toward no attempt, retry, rework or interruption limit and raises no alert.
  Messages received before the continuation starts go into that same round.
  A queued or leased writer awaiting startup keeps its run, and messages leave other roles alone.
  If a targeted message is still unacknowledged when the worker delivers, L0 returns the delivery to the worker before review.
  Its brief says that leaving the commit in place delivers the same result and that putting the branch back to its base withdraws it (§4.5).
  A text that starts with `For the reviewer` waits for the next reviewer brief.
  A run that ends without success leaves its brief's messages unread.
- After delivery, `say` keeps the message with the item and reviews, checks and merges go on.
  The message appears in the next applicable brief if one runs, and confirmation shows it, like any unread message, as one the delivery did not take into account.
- `teuet say --rework <item> <text>` (a live steer with `payload.rework: true` in the API) returns the delivery to the worker with the message (§8.7); on an open item waiting on L2 it settles that wait and queues a worker round with the message, and on one waiting on L3 for an escalation or rework limit it answers the open Ask as `retry` with the message as reason.
  A delivery that landed can be taken back too: the worker goes on from the tip of the target with further commits.
  L0 refuses rework while the delivery is landing, and once the item is confirmed it names `teuet reopen`.
  The answer reports live delivery, a stop and continuation, a message kept for the next brief, or a delivery taken back.
- Use `teuet steer <item> --scope info --note <text>` for information that can wait.
  L0 records it for the next brief, including a continued session, without holding a review or merge or starting another worker.
- `--decision "<text>" [--replaces <decision>]` records a decision, which is never live; `replaces` names the one, on any item, that it makes invalid.
  `teuet decisions [--kr <key result>]` lists the valid ones, redacted, with author and date.

---

## 3. Dossier lifecycle

### 3.1 States
`open`, `running`, `delivered`, `confirmed` (main path); `parked`, `cancelled` (side states).

### 3.2 Transition table

| # | From | To | Trigger | Guards |
|---|---|---|---|---|
| T1 | — | open | Item created | Valid KR; DAG acyclic; `policy_pack_ver` pinned. |
| T2 | open | running | Kernel dispatch | No dependency holds the start; token and wall-time caps have headroom (§10.1), counting reported tokens when a run was interrupted before reporting usage; an eligible node and runtime (§4.3); KR not paused. |
| T3 | running | delivered | A `commit` or `bundle` from a run with a valid lease epoch, an observed `commit` on a bound branch (§4.7), or changed content on an external system (§12.4) | An item with a checkout takes commits, with a bundle of files or without (§2.3), one without only bundles. L0 rebuilds a bundle from the receipt and refuses another hash, a missing file, and a bundle already delivered on this `intent_rev`; one that was approved, never rejected and since replaced is accepted again and reviewed anew. |
| T4 | delivered | confirmed | Acceptance satisfied | See below. |
| T5 | delivered | running | Acceptance failed | A required `probe` or `mutation` has a final failure or a scoped regression on the delivery (§4.11); a `human`, `human-relayed` or `l3-delegated` reject; a review that rejects (§4.4). Enters rework (§4.5). An inconclusive probe stays `delivered` and retries after a backoff, on another node if available. Two consecutive inconclusive results for the same required check and delivery open a supervisor question (§4.5) when the exit code and stored output match after digits are removed. If either output is empty, the exit code decides. Otherwise after three inconclusive rounds the item waits on the node for one retry after 30 minutes or on a new node build. If that retry is inconclusive, it opens the same question. Scoped Go test time limits and scoped checks waiting for a red base to move keep their own rules (§4.11). |
| T6 | open, running, delivered | parked | Park steer; Ask timeout with `park`; auto-park (§3.3); `environment_failure` (§4.2) | `park_reason` recorded; active leases revoked. |
| T7 | parked | open | `reactivate` steer, or `reactivate_when` met | Dispatch evaluates it again. |
| T8 | open, running, delivered, parked | cancelled | `cancel` steer, or `cancel` answered on a hold Ask (§4.5) | Active leases revoked. |

**T4.**
Required `probe` and `mutation` checks pass on the current `intent_rev`, and:
- A required `human` check, or a delivery without a required check, needs an approval on the delivery artifact: `human`, `human-relayed`, or `l3-delegated` under an `acceptance` grant (§2.4) while no `authorization` or `irreversible_risk` Ask is open.
- Code, configuration and anything `irreversible` also need a required command check, which no approval replaces; a human's own commit is exempt.
  Without it the item waits on `human`, and the answer to an approval names the command that adds one.
  Files of an item without a checkout are not code.

**Changed goal.**
An intent revision with a new hash moves a `delivered` item to `running` (§2.7).
Acceptance evidence counts only for its `intent_rev`.

**Reopening.**
`teuet reopen <item> --reason --evidence <ref>` (`dossier.reopened`) moves a `confirmed` item to `running`; a `cancelled` one stays cancelled.
- Who: the owner, their deputy or L3; L0 after a blind sample that finds an error still on the target, an audit finding that L2 judged to hold (§5.3).
  Never L2 or a worker.
  Whoever may change the item (§7.1) may report a defect, and name the item that repairs it (§9.10).
- It starts a new intent revision with the same goal and checks, and fresh verdicts, merges, attempts and L2 budgets.
  The first worker starts fresh from the present target.
  The reason stands ahead of the goal in every worker and reviewer brief until the item closes.
- When the earlier result was right, L2 (`close_as_right`) or the owner or L3 (`teuet reopen --close`) closes the item unchanged, and a blind sample that caused it is marked `wrongly_judged`.
  This holds also when the current revision delivered the same content again (unchanged or rebased), and is refused once a changed delivery exists on the current revision.
- Dependents, closed ones too, hear `upstream_changed:reopened` once.
  Start dependencies stay met.
  Merge dependencies wait again until the present round lands or is confirmed.
  External publications, deployments and operations need a new human authorization.
  Reopenings are counted per item, KR and fleet.

An escalation to L3 or an open Ask does **not** change the state; it sets `waiting_on`.

### 3.3 Auto-park
The kernel MUST park a non-terminal item without a recorded event for `auto_park_days` (default **7 days**), with park kind `inactivity`.
Heartbeats are not events.
An item that waits on dependencies is exempt while one of them is active (not parked or cancelled).
An item with an open Ask follows the Ask's deadline instead.

### 3.4 Confirmation evidence
Each delivery is confirmed on its own evidence under T4, never by batch or by sample.
All items follow the same rules: a request that names a `weight` is refused, and a stored `light` or a policy pack's `spot_check_rate` has no effect.

---

## 4. Execution

### 4.1 Fast path
1. An item becomes ready (T2).
2. L0 enqueues a run; a node pulls its lease with runtime and model (§4.3), executes in a sandbox, uploads artifacts to CAS and submits a receipt.
3. L0 records the delivery from the worker receipt (T3).
   Any required review, publication and acceptance probes follow according to the item's targets and checks, and L0 confirms the item when T4 is satisfied.

Dispatch MUST NOT require L2: L0 renders the brief from the `policy_pack` template and the intent.

| Part of the brief | For | Content and limit |
|---|---|---|
| Earlier rounds | Worker | 2 KiB, oldest cut first, never the last rejection or answer: the latest two rounds (runtime and model, rejection reasons, failed checks, closing lines, a failing actor's lesson as a hypothesis), older ones in one line, the item's questions |
| Acceptance checks | Worker | The declared checks and, for a single-repository code run with a root Go module and a required command check, one scoped Go check (§4.11). The node resolves this entry after preparing the checkout, including when the item already declares it, and names the local command. Bundles and outside places have no scoped entry. |
| Failed landed work | Worker, at every start and continuation, also after a rebase | Of other items on its branches: handle, commit, failed check or reason of the rejection, state of the repair. Five newest, gone once a repair lands or the item is confirmed. Cancellation stops the repair and leaves the warning. Nobody waits for it |
| Failed checks | Worker, coordinator | Checks whose last result on this delivery is a failure: commit and failed tests with messages, else the end of the output. About 2 KiB each, recorded with the receipt; never output of passed tests. Cut check output keeps Go failure lines within a separate bound, giving names and package results priority over messages; if any names or results are omitted, it says so and the scoped retry runs whole packages |
| Current check results | Delivery reviewer | One line per required check with its latest result, or its pending or running state. The node copies available receipt output into the run directory and the brief names those files as the only place to read it. |
| Learned rules, claims, §1.4 entries; path hints | Worker | 1 KiB each; 0.25 KiB. A cut names the command that shows the rest |
| Reference | Worker, reviewer, coordinator | Direct upstream items and the valid decisions of the item, its upstream and its KR, with title, owner, state, goal, delivery and conclusion. At most 16 KiB (worker 3.5, one item 4) |
| Recall | Worker, in the reference | 2 KiB of distinct conclusions matched by specific paths or names in the title, goal and later messages. A top-level directory hint alone supplies no match. Omit the block when nothing matches. Use the same search as `teuet recall <file\|symbol\|word>...`, with a bounded candidate set. Put reopened or wrongly judged items last and mark them. Rank by matches weighted by inverse item frequency, omit results whose combined matches are too weak to narrow the search, prefer Learned and Decision to Risk at equal relevance, then prefer newer results. Give a lower bound for later file changes. The full search covers all items and the §1.4 page. |
| Upstream files | Worker, reviewer | Unpacked read-only outside every worktree; the brief names the place or says why not |

A mechanical rebase gets no earlier rounds, failed checks or reference.
Earlier rounds and reference are marked, redacted and no instruction; the finding to settle stands apart as one.
A round closes with Changed, Decision, Evidence, Risk and up to five `Learned` facts with their place.
One that only replayed, solved a conflict or ran checks replaces no earlier Decision or Learned.

The default worker instructions call for narrow tests by name during editing, including during rework or a mechanical rebase.
Before delivery, the writer runs the tests they wrote or changed and the tests of each package they changed, then delivers.
After delivery, the node runs the tests of dependent packages and every other listed check command once.
Repair failures introduced by the change in the same session and leave failures already on the base alone.
Skip checks that already passed on the same content.
Only the node's checks after delivery count as evidence.

### 4.2 L2 wake protocol
`domain.WakeRules` is the one table of cause, rule, tries and who is woken.
L0 applies a rule in the transaction of the event, without a model.
Tries count per goal revision, for a check or delivery review per delivery, for the environment in a row.

| Cause | What L0 does by itself | Then wakes |
|---|---|---|
| `worker_stopped` | Checks the commit left behind, or resumes once (§4.5) | **L2** on the second stop or a gone node |
| `run_silent` | Ends and requeues a run whose process the node reports gone (§8.4) | **L2** if the process lives |
| `merge_conflict` | Back to its worker with the files, however often the branch moves. It is no failed attempt | **L3**, by a `merge_conflict:` Ask (§4.5), when the delivery conflicts again on the same tip in the goal revision, or the worker makes no commit and writes the line `Rebase: cannot keep both sides` |
| `upstream_changed` | Records `new_goal`, `new_date`, `held`, `cancelled`, `rework`, `delivery_replaced` or `reopened` on unfinished direct dependents, `reopened` on confirmed ones too | **L2** for each unfinished direct dependent, except when the upstream item was sent back (`rework`) or delivered again (`delivery_replaced`) while the dependent has no commit of it in its base and was given no brief after that delivery (those stay in the dependent's activity only, without a wake or owner alert). Several qualifying changes of one upstream item between two wakes make one trigger. Without L2 or its budget, one alert per upstream item to the **owner** for qualifying changes (and for confirmed dependents on `reopened`), not for a change by their own L3. Closed dependents drop from the alert, which resolves when none remain (except `reopened`, which resolves when the reopened item closes again). Work goes on |
| `closed_findings` | Collects them by KR | **L2** once per batch (§5.3) |
| `check_failed`, `review_unfinished` | Repeats it once | As the next row. A second failed design review in the goal revision holds on **L3** with an **owner** Ask |
| `acceptance_failure`, `review_block` | Patches the first failed check or rejecting review | **L2** on later failures or a disputed first failure; **L3** at `rework_cap` |
| `combined_failure`, also a closed change (§12.4) | Back to its worker, twice | Holds on **L3** (§4.5) |
| `environment_failure`, also a failed launch | Retries twice; a lost lease can still reroute from the third failure | **Owner**, by a `loop` alert, when parked on the third failure without a reroute, or earlier by §5.1 |
| `no_session` (worker lease lost before session or usage) | Retries up to four times, switching pools from the third failure, with backoff | **Owner**, by a `loop` alert, without an eligible reroute from the third failure or on the fifth in a row; parks with a backoff |
| `l2_transfer`, `item_stopped`, `refused_twice`, `awaited`, `kr_closed`, `human_word`, `inbox` | Nothing | **L3** (§7.4) |
| `item_closed`, `runtime_changed` | Collects | **Summary** (§7.4) |

Each run or delivery counts once per cause as `rule.applied`.
An end that a person or supervisor caused triggers no rule; platform refusals, quota and login have their own (§4.5, §8.5).
`inconclusive`, `coordination` and `l3_request` stand in the table, but no event wakes L2 for them yet.

**Protocol**
1. L0 adds the trigger to the shard's pending set and opens a coalescing window.
2. When it closes, L0 takes the shard lock and enqueues one `coordinator` run on the **triggered items only**: intents, attempt summaries, failed checks, steers, the last 10 actions with reasons, and the reference (§4.1).
   Input over the context cap is split, never truncated; a single larger item is sent whole.
   With configured coordinator pools, L0 also splits the input when adding an item would leave no pool eligible (§4.3).
3. L2 rebuilds its context **only** from that input and returns for each item `{dossier_id, base_rev, decision, brief, failure_class?, hypothesis?}` and the fields the decision names.
   The node retries temporary submission failures for each decision as it does for the run receipt (§8.3).
   While the lease and shard lock are current, repeating an applied decision for the same run and item returns its first result without repeating the effect.
   A different decision for that run and item conflicts.
4. The lock is released.
   Triggers that arrived meanwhile open a new window.

**Decisions.**
`patch` (same approach), `redesign` and `stop` are rework decisions; the first two replace a leased worker, which goes on by §8.7, and a delivery before the decision ends the wake.
The others consume no rework budget and need a reason, except `escalate_intent`.
`no_action` says that `upstream_changed` does not matter here, or carries the answers to `closed_findings`; `close_as_right` see §3.2.

| Decision | Effect | L0 refuses it |
|---|---|---|
| `say`, `restart` | Adds a line to the running worker; ends and restarts it | Without a leased worker |
| `route` | Another `runtime` or `tier` | When a person set the route, against an entry or exclusion others set, below their tier |
| `order` | Replaces what the item waits for (`after`, `at_merge`) | Outside the KR, or when the order came with the item |
| `limit` | Caps the worker runs of the KR, never of a runtime | Without a number |
| `escalate_intent` | Leaves the item to L3 with the analysis | — |

All but the last also need an `open` or `running` item.
L0 also refuses what §7.3 keeps from L2, and any point on which a person, or an L3 after a decision of L2, had the last word in this goal revision.
By the same checks the input offers each item only the decisions that its state and history allow.
A refused decision changes nothing and becomes `escalate_intent` with both reasons; the other decisions of the answer still take effect.
L2 cannot change a goal or its acceptance, nor create an item.
Each decision is an `l2.decision` with cause and reason.
For an applied decision, L0 records the request digest and the first reply in `l2.result` in the same transaction, including when it escalates a refusal.

`teuet l2 off|on <objective, key result or item>` sends events past L2 to L3 (`upstream_changed`: to the owner), also those already waiting.
L2 is on by default, a narrower `on` does not lift a wider `off`, and what a person switched only that person switches back.

A trigger is dropped when its item closes (one about findings: reopens) or, for a failed check, review or run, on a goal revision.
For a closed KR or Objective no coordinator run is queued; triggers wait.

**Budgets (hard).**
Appendix A caps the wakes per item and the context per wake.
When the wakes are spent, L3 gets the item with the last analysis; a `retry` counts them anew.

**Hot shards.**
The kernel MUST split a shard with more unfinished items than Appendix A allows into `KR:<id>#<n>` or `O:<id>#<n>`, by hashing the item ID into `ceil(active/limit)` buckets, and merges them again below its lower limit.

### 4.3 How an item gets its agent

L0 considers ready items in order across the fleet and counts live leases and each earlier choice against machine capacity, quota, reserve and limits.
Only a lease records a choice; a waiting item consumes nothing.
A person may target a specific run for acceptance.

| Step | Rule |
|---|---|
| Next run, in order | The repair of a landed branch whose outside checks failed (§12.4), Objective priority, coordinators, item priority, items put first (§7.3), merge, verifier, reviewer, item audit and continued workers, rechecks of closed items (§5.6), first workers, the rest, queue time, run ID. The weekly blind draw comes last. Within the verifier positions, a batch run goes after every older check and before every newer one (§4.11) |
| Eligibility | Item state, open Ask, dependencies for this role, paused KR, data policy, node acceptance (§9.3), capabilities, named runtime or model, exclusions, quota (§8.5), limits (§7.3), token and wall caps, tier floor |
| Continuity | Runtime, model and effort of `resume_run_id` when eligible and available at the requested strength, subject to the vendor rule and an explicit preference |
| Ranking, in order | Other vendor than the author's for reviews and audits, explicit runtime or model preference, nearest tier, work tag, predecessor node, then its runtime (§8.7), avoid failed pool then failed node. Below `min_runs_for_auto_routing` lower cost then higher tier if all have a cost, otherwise nearest tier. Then health, more tag matches, exploration, score, remaining units, pool, node, model |
| Start | The first eligible choice with room, subject to the worker rule below. A near-term reset explains the wait if none can start (§8.5). Later items go on |

A pool that can take a queued continued worker, including rework and conflict resolution, gives it precedence over a first worker even across item and Objective priorities.
Where pools share a runtime or machine limit, first workers leave it the free places that such continued workers need.
An item put first by name (§7.3) keeps its queue position.
L0 preserves the order within each group and applies the normal eligibility rules before giving a continuation precedence.
The rule leaves live leases, reviews, and checks alone.

The same decision explains each wait on the item and in Now: account and known return, alternative agent, machine memory, limit and setter, or no machine online.
An open Ask takes precedence.

On filing with `teuet do` or changing routing with `teuet steer` or `teuet route`, L0 identifies any work, review or required check that no registered candidate can take, the rule excluding the candidates and the command to change it.
The item can still be filed and a node may join later.
An offline node or a candidate held by quota, reserve or capacity still counts as possible.
While a routing rule holds up a step, status, show and the supervisor brief give the same reason.
The supervisor gets one alert for the ongoing block.
A fleet without a registered runtime or offered models uses the ordinary wait reasons and alerts (§5.1).

**Vendor rule.**
A pool's `vendor` defaults to its runtime name.
The author is the first run that linked the delivery hash (a worker, or a reviewer with its repair), judged by its pool, or its runtime name once that is gone.
An unknown author restricts nothing.
- While another vendor is eligible, the author's waits `other_vendor_wait_minutes` (missing or 0: the default, which is fixed for sample reviews).
  With **-1** only a different declared vendor qualifies, even if none is registered; other negative values are invalid.
  `teuet autonomy set --other-vendor-wait` changes it, also for queued runs.
- A held review shows `waiting_on=node` and the author's vendor; a held audit leaves the item free.
  A finite wait still permits the author's vendor in a fresh session.
  A review by the author's vendor is `session_only`, shown as "same vendor as the author".

**Named runtimes and models** (`required_capabilities`).
An unknown runtime is refused with the existing names.
- `runtime`: workers use only its pools; other roles ignore it.
- `runtime/model`: every worker run, including rework, a changed goal, a reopening and a continued session, uses the exact name and only a pool of that runtime that declares it.
  The name wins over the tier and `min_model_tier`.
  A pool with no model declarations accepts any name, with tier and cost unavailable (K7).
  L0 checks the current declarations at enqueue and again at lease.
  If no node lists the name and no such open pool can take it, the item waits for a node without substituting another model.
  Status and the item view name the missing model and direct the owner to add it to a node's runtime config or change the route with `teuet route <item> [<entry>...]`.
- `prefer:` only ranks eligible pools for the item's model runs; `teuet do --runtime` writes it for a bare runtime.
- `not:` keeps every worker, reviewer, auditor and shadow off that runtime or model (not its vendor).
  A coordinator takes only pools that none of its items exclude, on nodes that accept the owner of each (§9.3); a proposer omits such items.
- `machine:<node-id>`: restricts worker leases to that node (`teuet do --on <machine>` resolves the machine to its node ID and writes this); other roles ignore it.

A routing edit that pins the worker to a runtime that cannot take work now warns when another eligible runtime has room and names the corresponding preference.
The requested pin is saved.
A pool whose quota is read for one model family refuses another by name with a working alternative.
A model the vendor refuses (`unknown_model`) holds the item with an `unknown_model:` Ask to whoever named it, with the vendor's words, until the routing changes, without retry or L2.
A runtime whose vendor's platform refused the item in a role (§8.5) is avoided for that role across goal revisions, except for coordinators.

**Windows.**
Workers, verifiers and merges use a node with the `windows` capability exactly when the item requires it.
Review and audit ignore this capability.
If only Windows nodes have a target repository, `teuet do` and `teuet status` tell the owner to add `--capability windows`.

**Runs without a model.**
Verifier and merge runs use no pool and record no routing observation.
Any live node that passes data policy, node acceptance and capabilities takes them, also without quota.

**What a lease names.**
Only the item's repositories with a checkout; for an item without one, reviewer and verifier get the bundle hash and its paths.
A node reads an artifact from its own store, then once from `GET /node/artifacts/{sha256}`, and checks the hash.
L0 allows that only while the node holds a live lease on an item linked to it, or on a direct dependent of the item that delivered it in a bundle.
An artifact its store does not take goes to the ledger's; failure of both is an `environment` failure.

**Tiers.**
A runtime spec takes an optional `vendor`, a `reserve` percentage (0 to 100, default 0, §8.5), and models by name or with `name`, `tier` (default mid), `efforts`, `tags`, `cost` and optional `price` (§10).
An effort has a `score` or hand-set `tier` (neither: low) and an optional `cost` (default: its model's).
The node derives scored tiers from the runtime's increasing `tier_lines` (low, mid, high, strong), drops efforts below low, and gives the model its highest remaining tier; one left without efforts is low and does only `rebase` work.
Owners may add `source` and `date`.
Only node doctor shows dominated profiles; Attention also shows missing costs and declarations over 30 days old.

| Run | Target tier |
|---|---|
| Worker | Mid; low for complexity S and mechanical rebases. Each `capability` failure on the current intent adds one, up to strong. `min_model_tier` is a floor for workers only |
| Reviewer | Mid, with a high floor when `DeriveRisk` says `irreversible`. A failed latest result for a required or scoped check on a reviewer-approved delivery of this goal makes high a preference until a later reviewer-approved delivery passes its checks. Choose among pools that can take the review now. A review limited to conflict resolution (§4.9) carries no preference from earlier checks. |
| Coordinator, auditor, proposer | Mid |

If none meets the target, the highest tier at or above the floor is used; without one the item waits on node with `filter_model_tier` and the offered models.
Mechanical rebases add the work tag `rebase` and alone use `rebase`-only models.

**Hints for L3.**
Attention shows at most one pair of worker profiles (first delivery) by median cost of confirmed items of one complexity: US dollars from §10 over all started worker and reviewer runs, all known.
Only items wholly under one policy version count, the newest with at least 20 for both.
Also one line per runtime without quota for unfinished items L3, not a person, restricted to it and another could take, with commands to lift this.
Dispatch ignores both.

**Learned routing.**
With `learned_routing` (§9.10) on, a bucket (complexity, task type, repo tags, role) that reaches `min_runs_for_auto_routing` ranks by first-attempt acceptance less normalized cost, seeded by run ID.
While off, observations are recorded, no version is published or rolled back, and the static order holds.

### 4.4 Review policy
One reviewer run judges the whole delivery, once.

The review starts with the delivery, beside the landing (§4.9) and the checks, and waits for neither.
A failed required check ends the queued or running review of its delivery immediately, including when the check can retry; the review is queued again once a repetition passes.

- **None is needed** for a complexity S delivery in one repository, with at most 200 recorded changed lines and a required `fail_on_base` check that failed on the base and passed on the delivery.
  The review waits for that check; if it passed on the base, was missing or inconclusive, only an approval clears it.
- **Seen by the L3.**
  An `l3-delegated` approval under an `acceptance` grant replaces a report's review and withdraws reviews and audits until denial, redelivery or a changed goal.
  A run L0 saw a node start outside the L3's session gave a bundle or changed only files named singly in `paths_hint` at filing with task type `report`.
  No review rejected it; the item is no operation and has required checks, none `human`.
  Else the review stays; the answer says why.
  Shown as "seen by the L3, no separate review", it counts in no review rate.
- **Several repositories.**
  The workspace holds a clone of each, `<position in repo_targets>-<repository name>`, at the delivered commit, without a remote, with its merge target ref.
  Paths in brief and findings start with it; if one lacks paths or stats, the delivery has none.
  The verdict is bound to the manifest's hash (§4.9).
  Node and pool must serve all.
- **Design step.**
  With `--design-first`, or when a worker's first run of a goal revision ends with a `design` artifact, no commit, an untouched repository and `Design-Review: request`, a design-only pass runs that counts no attempt.
  One review of it follows, under the vendor rule, without human approval.
  Then the worker writes the code with design and findings, without a second design review; `goal_wrong` holds the item on L3 with an `escalate_intent:` Ask.
  The code review gets the design and notes unreasoned departures.
- **Findings** state facts and no grade: `reach` (`ordinary` when documented use meets it in the first days without special timing, scale, setup or a person's mistake, else `unusual`), `effect` (`goal_unmet`, `fails`, `data_or_security`, `other`), `fix_lines` (without tests), `location` and `scenario`.
  They judge what was delivered, also a file or result the goal asks for; what concerns only the worker's closing report, process or length is `other`.
- **L0 decides**, whatever is stated: an `ordinary` finding whose effect is not `other` blocks and makes the review a `reject`, else it is an `approve`.
  Only blocking findings reach the rework; the verdict keeps all.
  A reviewer's other API verdicts are remarks, except `modify`, which blocks.
- **No conclusion.**
  Without facts, findings for a rejection, or a changed file, the node asks once in that session; then missing facts fail as `environment`, no file as `failure`.
  No conclusion is `review_unfinished` (§4.2); a denied or conflicting verdict triggers rework.
- **Repair by the reviewer.**
  The reviewer repairs blocking findings of at most 50 `fix_lines` together; the node adds that as one commit on top with a trailer naming the model.
  L0 takes it as the next delivery if it changes at most 50 lines outside tests and, for a blocking `fails` or `data_or_security`, adds to a test.
  It lands and is checked like any delivery, without another review, and the item says that no second vendor saw it; else the author gets the findings.
  No repair with several repositories or files, without a required command check, of what cannot be undone, or in a design, sample, rule or comment review.
- **Brief.**
  It holds what the owner or their L3 said after the goal (the later words stand, for the worker too), never the author's closing lines or defence, nor recalled conclusions.
  For the worker and the reviewer, words of the owner or their L3 after reopening stand where they differ from the reopened finding, and the rest of the finding stands.
  A goal revision gets one full review, in a new session; later rounds go on in it when they can (§8.7), with only the objections to the last reviewed delivery and what changed since.
  What is unsettled blocks again.
  When an approved delivery comes back changed after rework, the next review judges only what changed.
  It gets the patch difference or the prior bundle to compare, the earlier approval and, for conflict resolution, the conflicting files.
  Any vendor other than the writer may review a conflict resolution.
- **Form.**
  An adapter with structured output returns `disposition`, `findings` and `conclusion`.
  Others write lines `Finding: <reach> | <effect> | <fix_lines> | <location> | <scenario>` and end with `Review-Disposition: approve` or `request_changes`, as reviews of designs (also `goal_wrong`), samples, rules and comments always do.
  Conflicting markers or a receipt without a typed disposition clear nothing.
  The node checks out the pinned delivery, checks the cited files and redacts.
- **What it clears.**
  Otherwise confirmation requires a current, undenied approval of that delivery, or its repair, by the successful live reviewer.
  So does the publication of what §4.9 verifies before it lands: its enqueue, merge lease and permit.
  A reviewed delivery replayed on a newer base stays cleared when its patch is proven identical apart from line positions and migration numbers, and the item shows that.
  Each new delivery needs its own checks.

### 4.5 Iteration decision rules
**Rework.**
The first final check failure or rejecting review of a goal revision goes directly to its writer (§8.7), with the evidence.
It counts as a `patch` in the shared budget (§4.6) for failed checks and review blocks.
Merge conflicts use neither this budget nor that of external rejections (§4.2).
L2 decides later failures, and L3 revises the intent, splits the item or accepts the gap at the limit.
A person or L3 can steer the approach.
After environment or quota failure, lease loss, timeout or cancellation, L0 dispatches the same brief on another node or pool.
Token or wall caps hold (§10.1).
An interruption before the run reports usage leaves the token cap in force on the reported total.
Views count deliveries and goal revisions, excluding mechanical rebases from deliveries.

**Delivered or not.**
On a clean exit the node snapshots Git-visible work without hooks and publishes it on the run’s fleet ref.
Empty commits and tips at the base, a resumed ancestor, the earlier delivery or its replay, or with its tree and parents add no work.
An identical patch replayed onto a strictly newer target base after a failed check is a new delivery with applicable approval and fresh checks.
A writer disputing a direct rework leaves the delivery unchanged and gives evidence.
Unless the check first runs on the branch tip (After landing), L2 gets the answer and the failed check output or review, and any rejection stands.
Otherwise a clean unchanged answer can hand in the earlier delivery without charge, keeping applicable passes and reviews and running outstanding checks.
A clean worker that took the current delivery off its branch, leaving only its base, withdraws it, unless it is landing or has landed; no later round starts on it, and it is never restated or merged.
The item then stands on its last delivery that landed in this goal revision and closes by its checks; without one, L2 gets the answer.
A withdrawal costs no budget and starts no worker; with several repositories, withdrawing the commit of one withdraws the delivery.
A tip or tree that cannot be read, a branch that never held the delivery, or a round about a merge conflict withdraws nothing.
Otherwise a rejection or missing delivery leaves the run failed.
A repeated answer or another failed check wakes L2 with both sides.

**Merged.**
An item is merged when its repository target carries the current delivery through a committed merge of a run leased for that delivery at its intent revision; with several targets, when the entry of each repository landed in this goal revision (§4.9).
An item without a delivery or target is never merged, and an earlier merged delivery proves nothing about a later one, even of the same commit.

**Hold Asks.**
Questions about the rework or wake budget, a merge conflict, escalation, a wrong goal found in design review, or a platform refusal start with the cause and name the item by its handle and display title.
Every L3 hold tells the owner why through one `product_tradeoff` Ask with the root cause `rework_cap:`, `l2_wake_budget_exhausted:`, `escalate_intent:`, `platform_refused:`, `merge_scope_rejected:`, `merge_remote_refused:` or `merge_conflict:` (`unknown_model:` see §4.3).
`retry` starts one more attempt with the cause from the question and the answer’s reason in the worker’s brief, or continues what a delivered item still owes, and resets the wake budget; `cancel`, where offered, cancels the item.
Whatever else ends the hold withdraws all its hold Asks in the same transaction.
Without a pool for L2 an `l2_unavailable:` Ask with `retry` blocks the item until it is answered.

**Who answers.**
Only the addressed human, except that the owner's L3 may answer work requests (§7.1) and:

| Ask | Answer | Needs |
|---|---|---|
| Any that offers it | `rerun_check` | — |
| `inconclusive_check:` | `rerun_check`, revise acceptance with a `goal_acceptance` steer, or `park` | The addressed human can park or revise acceptance. The L3 can rerun the check. |
| `rework_cap:`, `platform_refused:` | `retry` | The same grant |
| `escalate_intent:`, `l2_wake_budget_exhausted:` | `retry` | — |
| `merge_conflict:` | `retry`, as often as needed | — |
| Comments of a publication (§12.4), but the owner's | Any but `park` | — |

An inconclusive-check question names the check, its exit code and the end of its stored output.
Each item gets its own question.
While it is open, the item queues no verifier or reviewer.
A rerun answer or a new node build releases it for one run, and the same result asks again immediately.

An answer under a grant needs `--reason`, is audited with the grant and stands in the daily digest, without a `human_intervention` mark.
The `retry` answers of the L3 share a limit of two per goal revision, except those to `merge_conflict:`, which do not count.
With `teuet ask answer --to-owner --reason` the L3 passes on a question that is with the supervisor (§7.4), all answers intact.

**Platform refusals.**
When a second vendor refuses an item in one role, or no other can take it, a `platform_refused:` Ask that names the vendors holds the item.
Nobody rewrites the content to get past a refusal.
Only `retry` lifts the avoidance (§4.3).
A refused audit or shadow run holds nothing.

**Repeated checks.**
A question about a failed required check can offer `rerun_check` to repeat it without a worker.
A failure after that answer goes to the supervisor.
A scoped regression the goal does not declare offers no `rerun_check`.

**Stopped worker.**
A worker run that fails with class `failure` stopped without a delivery receipt.
- A new commit on its branch becomes the delivery on trial, with the files of its output directory (§2.3): its checks run, no reviewer, and it does not land.
  If they pass, the delivery takes the usual path.
  A first failure, also a scoped regression, sends the item back to `running`, without charge, and one more run goes on (§8.7) with the failing checks and the worker's last message.
- Without a commit that run is queued at once, unless failed checks are repeated instead.
  When no node can take it, it stays owed; an empty start never replaces it.
- These runs are leased to the worker's node only.
  When that is lost, retired, no longer eligible or cannot run the checks (three inconclusive rounds), a new run starts on any node with the last message in its brief, and L2 is woken.
  A session that cannot be resumed is no second stop.
- The commit rule covers items with one repository.
  An operation (§4.10) goes to L2 or the owner instead.

**After landing.**
One rule holds before and after a landing.
A failed check or a rejecting review sends the same item back to its writer and session with the findings, within the same limits.
- The work goes on at the present tip of the target, which holds the landed commit, and the next delivery adds commits to it.
  Nothing is reverted by itself and no other item is made.
  A landing that has begun ends first.
- **Failed check of a landed delivery.**
  Once the delivery is on all its targets, L0's one repeat of a failed required check (§4.11) runs on the tip of the working branch instead of the delivered commit, if the tip is a later commit that contains the landing.
  L0 names the landed commit and the node reads the tip; without such a tip the check runs on the delivered commit as before.
  A pass there is the result of the check for this delivery, and its evidence names the commit that was checked.
  A failure there sends the item back.
  - A required `scoped-go-test` and a writer who answers the first rework without a commit have no other repeat, so they get this one only when L0 recorded a later landing on the branch.
    The answer goes to L2 only if that run fails.
    `scoped-go-test` still tests the packages of the delivery and compares with its base.
  - A `rerun_check` answer runs there too.
  - Checks that need the tip run apart from what else the delivery still owes.
  - Nothing changes before the landing, while one of several targets has not landed, without a repository, for a publisher delivery and for a `final` check.
    Nothing changes either for a check that compares the delivery with its base: a `mutation` or `fail_on_base` check, or a command that names `TEUET_ITEM_BASE`.
    It is repeated on the delivered commit, and a writer's answer to its failure goes to L2.
- Dependents that started on the landed commit are told once (§4.2), and every later writer on the branch by its brief (§4.1).
- A pass and a review count for the delivery that landed, also when it was replayed on a newer base (§4.4, §4.11).
  A publisher delivery is checked again on the published content before the item closes.
- The item view names the commits on its branches since its last confirmation, or since it began (`landed_commits`).
  This includes commits from earlier goal revisions and commits that stay on a branch when the item is cancelled or parked.
  Questions at the rework and wake limits name these branches and commits when present.
- Regression questions, receipts and dispositions from ledgers of earlier versions stay as history.

**One evaluation.**
A verdict, dismissed finding, receipt, sweep, or answer that releases a hold or settles a check is recorded first; then L0 evaluates the item once, from ledger facts alone.
The first matching row applies; after "continue" the delivered rows follow.
*Full approval* is by the human, relayed, or delegated under an `acceptance` grant; *any approval* adds one under a `verdict` grant.
*Now* means recorded in the same transaction.
A decision on a delivered item also queues what the delivery still owes.

| State | Facts | Next step |
|---|---|---|
| any | no delivery, or one of an older intent revision | nothing: a goal change voids all evidence |
| running | any approval now; a worker run is active | refuse with a conflict, record nothing |
| running | any approval now; waiting on L2 or L3; the review round ended without a conclusion and without a rejection; no worker leased since the delivery; no failed check | return to `delivered`, queue one fresh review (`review_reopened`) |
| running | otherwise | nothing: the rework goes on, whatever has landed |
| delivered | waiting on L3; full approval now, or an audit finding of the item dismissed now | release the hold, continue (`l3_accepted`) |
| delivered | rejected or a check failed for good, while its merge may be moving a target | stay until the outcome is recorded |
| delivered | the commit of a stopped worker failed a check, not a repeated one | the worker goes on (§8.7) |
| delivered | rejected, review blocked, a check had a final failure, or a scoped regression (§4.11) | rework, waking L2 or at the rework limit escalating to L3 |
| delivered | a check failed once | queue one more verifier, continue |
| delivered | a review, check or human decision is owed, the delivery is not published, a dependency is open, or the KR is paused | stay |
| delivered | nothing owed | confirm |

An item that returns to `delivered` this way keeps its `rework_count`, and all its wakes end, claimed ones too.
On a delivered item an approval waives no check and releases no wait on L2.
A dismissed finding confirms nothing and leaves the hold Ask open.

**Approvals that leave the item open** return `open_reason`: the first thing acceptance still owes, or the item's state and wait.
A replay returns the reason that holds then, or none when the item is confirmed or the approval was for an earlier delivery or goal revision.
One human message may approve several items, and may be relayed again with a new idempotency key while intent revision and delivery are current; otherwise, or when it already backed an approval of that item for another one, it is refused as a conflict.

### 4.6 Attempt history and failure taxonomy

`Attempt` fields: `attempt_no`, `intent_rev`, `approach`, `run_ids`, `artifact_hashes`, `verification {result ∈ {pass, fail, inconclusive}, evidence_refs}`, `failure_class?`, `root_cause_ref?` (artifact hash or event id), `learned_hypothesis?`, `counts_against_budget`, `router_state_ver`, `policy_pack_ver`, `decided_by` (kernel, L2 run id, or who steered).

Budgeted failure classes (fixed, §6.10):
- `intent_unclear`: goal or acceptance ambiguous
- `wrong_approach`: method could not satisfy acceptance
- `capability`: model or runtime insufficient
- `verification_defect`: probe or check itself wrong
- `dependency`: upstream not as assumed
- `other`: fallback, also for an unrecognized class; frequent use is itself a signal

No budget: `environment` (infra, network, sandbox), `quota` (402, 429, auth exhaustion).
A merge conflict is no attempt.

### 4.7 Observation
- An in-process Git scan observes repositories.
  One that is a repository's first, records a commit, moves a tip or suspends a binding writes `repository.scanned`; an unchanged one only refreshes the freshness (§14.2).
- `teuet repo bind` gives a branch to an item for work done by hand.
  The scan links eligible new commits from the item's repository and takes the branch tip as the delivery when that tip is among them.
  A branch has one binding, and L0 MUST refuse to take it from an open item.
  The scan never delivers a commit on a branch with a publisher (§4.10) or for an item without a repository.
- Acceptance uses verifier evidence and human verdicts (T4), not the worker's self-report.

### 4.8 Commits outside an item
A commit that no binding gives to an item is an observation without a link and never becomes a delivery.
It tells L0 where the branch stands and counts in the linkage rate (§13.3).
`teuet repo add` counts the last **7 days** of history there (`--since` sets another window, `--all` counts everything); older commits are the baseline.
Sessions are not collected.

### 4.9 Merge coordination and multi-repo
- **Landing.**
  A delivery to a Git branch without a publisher lands on its working branch as soon as it rebases cleanly.
  Its checks and review start at the same time and decide only whether it is confirmed; a landing neither ends nor skips them.
  L0 applies one rule when it queues, leases and permits the merge.
  What still comes before a landing:
  - a clean rebase and the secret scan (§9.5);
  - a fresh pass of every `before_landing` check on the candidate commit (§4.11);
  - a hold by a person or supervisor: an order at the merge, a pause or a park;
  - its dependencies and the earlier repositories of the same item;
  - a result that already says no to this very delivery: a failed required check, a scoped regression, or a rejection;
  - for a commit on trial from a stopped worker (§4.5), its checks;
  - for a delivery that needs a verifier run and has no recorded base for one of its repositories, such as a commit made by hand or a delivery from before 0.11, its checks: after a landing they would compare it with itself (§4.11);
  - for an irreversible item or one with an external target, required command checks, review and authorization under the policy (§9.7).
  To require a person before landing, use a publisher whose external system requires their approval (§4.10).
  The policy can authorize landing without a person, including for `--task-type release`, and a required `human` check holds only confirmation.
- **Branches.**
  An item names a working branch, never a release branch.
  A team with a single branch gives its items an integration branch and moves the release branch itself, forward to a commit whose items are confirmed and whose full checks passed.
  Without targets, an item goes straight to review and checks.
  Work on other items cannot hold a merge.
- **Order.**
  Several repositories are published one at a time, in `repo_targets` order, each to the target of its own branch; a later one is refused (`earlier_repository_not_landed`) until the earlier ones landed.
- **Several repositories.**
  One landing never takes back another.
  - A delivery is a manifest with one entry for each repository.
    One repository with files has such a manifest too, with the same rules (§2.3).
    The worker gets all of them, a landed one at the tip of its target.
    A repository it leaves unchanged keeps its entry and its landing, also when only the files changed; one it changes lands again.
  - A failed check or a rejection sends the item back also when every repository has landed.
  - Some can have landed and others not, also after a cancel.
    When each part has to stand alone, use one item for each repository, tied by dependencies.
  - The item view lists each repository as `not_started`, `submitted`, `landed`, `closed` or `outcome_unknown`.
- **Publication.**
  Rebase the delivered commits with Git on the observed target tip and publish by guarded fast-forward.
  Only the registered branch may move, using one refspec, `--no-follow-tags`, `--recurse-submodules=no`, and no force.
  Before its first lease and before another local branch update, the node checks each affected repository for an interrupted checkout update.
  If the branch update landed and the index and worktree still match the old commit, the node finishes the checkout update.
  If they already match the new commit, the node clears the recovery record.
  If they match neither, the node clears the record, leaves the person's files alone and applies the ordinary dirty checkout rule to later landings.
  The node prints the checkout path and the same command as `teuet do` for use after reviewing local changes, `git read-tree -m -u <old-commit> HEAD`.
  A dirty checkout blocks the update unless the target permits landing with the checkout left as it was.
  Preserve authors and full messages and omit merge commits, empty commits and patches already on the target.
  Check the messages of the commits that would be added to the target.
  The node runs each `before_landing` check in a private checkout of the candidate for each Git target, after replay and before requesting the final permit.
  L0 requires the checked commit to match the proposed update.
  A moved target requires a fresh check of the rebuilt candidate, even when its tree is identical.
  A failure returns the delivery and the check output to the writer through the ordinary rework path without the automatic repeat.
  An inconclusive result holds the landing and uses the same retry schedule and visible wait as other checks.
  A publisher still requires checks on the delivery before submission and on the published result as applicable.
  When replay adds no commits, record that the change was already on the branch and continue with the same checks and confirmation.
  If the target moved, repeat the rebase and guarded update immediately in the same lease.
  A conflict reported by Git ends the merge and returns the item once with the target and conflicting files.
  The next delivery gets its own checks.
  When its review is limited to the conflict resolution (§4.4), use the ordinary reviewer tier and vendor rule.
- **Shared Git branch** (`git=<URL>#<branch>`).
  - Every worker, check and merge worktree starts from a fresh fetch of it, without any prompt; a failed fetch, or a `pushInsteadOf` that splits fetch and push, is an environment failure.
    The local branch of that name is fast-forwarded when clean and never decides what lands.
  - After a refused push the node fetches the tip.
    A tip that contains the candidate means landed; a moved tip is a stale base; an unmoved one (rights, protection, hook) is not landed and holds the item at once, with the remote's text in the alert.

**Accepted risks.**
The working branch can hold a commit that fails its checks until the item's next delivery repairs it.
In a rework after a landing the scoped check compares with the base before the item's first landing, so what another item broke in between can be laid to this one; the worker can dispute it.
A commit pushed past L0 is no recorded landing, so a failed `scoped-go-test` or an answer without a commit then goes on without a run on the tip.
With several repositories a pass on the tips is still noted as `probe.flaky_noted`, because the result names no single commit.
With a red base, the item's own landing causes one more scoped retry.
An open question about an inconclusive check can hold a merge that has to be retried.

### 4.10 Side-effect fencing and idempotency
Every external side effect (push, merge, deploy, publish, delete, message on behalf of a human) MUST carry `{dossier_id, run_id, lease_epoch, op_id}` where `op_id = sha256(dossier_id, intent_rev, action, target)` is stable across retries.
1. **Fence:** immediately before acting, the caller MUST present the epoch and fresh nonce issued with its lease, and the kernel MUST reject a mismatch as stale ownership.
   The kernel MUST store only the nonce hash, and MUST check the nonce echoed in the receipt against the grant.
   For a Git merge the request also carries the candidate commit and the leased target; L0 records both before the push and refuses a target that is no longer registered, so the merge is leased again.
2. **Final check** for irreversible actions (§9.7): item not parked, cancelled or confirmed, shard not paused, authorization valid, token and wall caps not exhausted (except for a merge run).
3. **Idempotency:** the external system SHOULD receive `op_id` as its idempotency key.
   To update an open change, the publisher receives the `op_id` that opened it (§12.4).
   L0 still checks the current goal revision, delivery, lease, and authorization before granting the update.
4. **Outcome unknown:** if a receipt is lost, the successor MUST query the target before acting again; blind retry is forbidden.
   For a shared Git branch any node with the repository fetches the recorded remote, also after the registration changed, and the commit landed only if the branch contains it.
   For a local branch the run's node checks that the branch contains the marked commit or, without a landing mark, the permitted candidate.
   When the node no longer runs the merge and finds no landing mark, it MUST first close the lost permit against any late Git update before reporting the candidate absent.
   The branch update and its landing mark share a Git transaction that requires the mark to be absent or to match the closed permit seen before the final check.
   Recovery takes that same ref by compare-and-swap with a distinct value for the lost run, so a new run can replace it and an old one cannot.
   A definite absence releases the grant as `fence_rejected` and the delivery runs a new merge without an answer.
   For a local branch, `resolved_committed` and `side-effect resolve` reporting a commit keep the outcome unknown until the node checks the branch.
   L0 tells the owner what the node observed and records a landing only for a commit the node found on the branch.
   A merge whose owner is lost before the fence was granted is `fence_rejected` and runs again without an Ask.
   The node retries transient failures reporting a finished side effect while its lease holds, without repeating the action.
   An outcome that cannot be determined suspends the action and ends the run as `outcome_unknown`.
   L0 gives nodes three minutes from the unknown outcome to report what happened and opens an `irreversible_risk` Ask on the first sweep after that interval if the outcome is still unknown.

**Merge retries.**
Transient failures retry the same delivery with the scheduler's capped backoff, retaining its checks and review.
When backoff reaches its cap, L0 sends the owner one notice (§7.4) that resolves when the merge succeeds.
The notice carries the number of failed attempts on the delivery and the last error a run reported, redacted, cut to 300 characters and marked as text from outside, and every further failure brings both up to date.
A rejected credential scope or a refused push opens a hold Ask.
After repair, `retry` continues the same delivery.
A rebase conflict goes back to the worker (§4.2).
L0 settles an unknown push outcome before another push.

**Held effects.**
A held `merge` or `deploy` and any effect above the irreversibility tolerance open an `authorization` Ask to the item's owner.
For other holds on `publish`, `delete` or `message`, L0 MUST refuse the check as invalid, without recording a side effect.
Before this rule is lifted for one of them, it MUST open that Ask too.

**Operations.**
An item whose only target is an external place without a publisher is one operation on that place, with `action = deploy` and the place as `target`, so each goal revision allows one.
The worker's run is the operation, its `bundle` is the evidence, and there is no merge or shadow run.
- **Authorization.**
  L0 evaluates the policy before a worker is queued.
  When it holds, the `authorization` Ask names the place and identifies the item by its handle and display title.
  `deny` parks the item, a resumed item is asked again, and a new goal revision withdraws the old question.
- **Permission.**
  Right before the runtime starts, the node MUST take the permission with the epoch and nonce of its lease; refused, the run is an `environment` failure and the runtime is not started.
- **Committed.**
  A successful run records the operation as `committed` with the hash of its bundle, in the transaction of the receipt, and it counts as delivered to its target.
  L0 MUST refuse a bundle from a run that took no permission, unless the operation is already committed.
- **Unknown.**
  After the permission, any other end leaves the operation `outcome_unknown` and subject to the wait in §4.10.4.
  No worker is queued until a person resolves the outcome.
  `resolved_not_applied` lets a new worker carry it out, `resolved_committed` lets one supply only the evidence, `park` parks the item and the question returns with it.
- **Rework** corrects the evidence under the same operation; the brief says that it must not be repeated.
  L0 cannot stop a worker from acting twice within its run or against its brief: an accepted risk.
- **View.**
  `operation` names the place and `not_started`, `authorization_required`, `requested`, `committed` or `outcome_unknown`.

**Publication targets.**
A repository has a list of targets, at most one per branch (`teuet repo add --target "<branch>:<form>"`).
Only working branches are registered, because an item lands on its target before it is confirmed, and a release branch is moved by a release step outside.
Only a human may set or change them.
`--target` replaces the whole list, `none` clears it.

| Form | Publishes |
|---|---|
| `local` | By a merge in the node's checkout |
| `git=<URL>#<branch>` | To a shared Git branch (§4.9) with the node user's Git configuration and credentials; a URL with a password or token is refused |
| `<publisher>=<external target>` | Through a publisher, for external review (§12.4) |

- An item's branch is that of its repository target (§2.1), else its binding (§4.7), else `refs/heads/main`.
  With an empty list every branch merges locally and nothing is pushed; when several nodes that are not retired serve such a repository, the CLI warns with the command that registers a target.
- **The list is complete.**
  L0 MUST refuse a branch missing from a non-empty list, and never merges it locally instead: when an item is created for it or bound to it, when a target an open item uses is removed, and at the fence.
  L0 also MUST refuse the local branch and any other target for a branch with a publisher (`invalid_merge_target`).
- An external target may not contain `refs/heads/`, and no two targets share one.
  A target cannot change while an external change made under it is open, nor can that item be bound to another branch.
- **External place.**
  `teuet repo add --external <name>` registers a repository without a checkout: root `external:<name>`, no Git refs, at most one target with an empty branch.
  Nothing scans it, a node serves it when `repo_roots` maps its ID to `""`, and L0 MUST refuse a Git merge into it.
  It cannot be one of several repositories of an item.

### 4.11 Verification that scales
1. **Delivery verification.**
   Ordinary required command checks run on the delivered commit, beside its landing and its review (§4.9).
   A plain probe passes on exit code 0 unless all reported Go package results say `[no tests to run]`, in which case the verifier records an inconclusive result due to a check defect.
   The verifier records an inconclusive result with failure class `environment` for exit codes 126 (command cannot execute), 127 (command not found) and any negative code (a signal ended the process or it never started).
   L0 holds the delivery pending without assigning fault to it or starting rework.
   See T5 for retries and the supervisor question that can follow.
   Any other exit code fails the plain probe.
   A `fail_on_base` probe must fail on the base and pass on the delivery, and a mutation check treats a nonzero exit on the delivery as inconclusive.
   For Git, the merge lease records the `before_landing` results as probe evidence on the actual candidate commit.
   An item with several repositories checks its delivered commits together.
   For a single repository, each command check gets `TEUET_ITEM_BASE` as the full commit ID of the first delivery's recorded base, available in its checkout across rebases, landings, later rounds and reopening, or the variable is absent if that base is unknown.
   The scope and `fail_on_base` compare with the commit the delivery was written on, which the run that delivered it reports, because the target may hold the delivery by then.
   After a landing in the same round they compare with the base of the first delivery that landed, so what the item itself broke never counts as red on the base.
   A delivery without a recorded base uses the merge base with its target, and lands only after its checks passed (§4.9), so its target cannot hold it yet.
   A pass and the review stay valid for the delivery and goal as the branch advances.
   A branch move leaves an active check running.
   L0 releases scoped checks waiting on that branch when it records an item or batch landing there.
   - **Concurrent commands.**
     Concurrency is subject to available verifier places, memory capacity and machine pressure (§9.3).
     Each concurrent command gets its own checkout and temporary directory, with separate Git metadata and object files or a separate unpacking of the bundle.
     Git checkouts retain the source checkout’s branch refs.
     Commands must keep outputs within those directories or use their own independent destinations.
     A caller-supplied workspace that cannot be recreated is checked serially.
     Checks in progress appear together in the run status, and results and evidence are reported in check order.
     Mutation checks start only after the required probes pass.
   - **Scoped verify.**
     The verifier run of a delivery adds one `go test` probe for the packages of the delivery's changed `.go` files and every package of the module that depends on one of them, tests included.
     Go files under directories named `testdata` or beginning with `_` or `.` name no package.
     A changed Go fixture under `testdata` adds the nearest module package above that directory, if one exists.
     When an adapter package under `plugins/runtime/` is in scope, the check also runs `plugins/runtime`, whose tests build the adapter commands.
     A package left without Go files is not named; one that still imports it is, and fails.
     Without a changed Go file, a package left to test, a module at the root or a base it adds nothing; for a bundle the node unpacks the files and runs the item's own checks there.
     When a declared probe of the same run is a plain `go test` of named packages without a filter, environment override, or option that changes what is tested and has passed on that tree, the undeclared scoped check omits the packages it covered and records which check covers them in its receipt.
     It is reported as `scoped-go-test`, the one undeclared check ID L0 accepts.
     An `inconclusive` result keeps verification pending.
     The next verifier brief includes the scoped check even when the item did not declare it, and omits checks that already passed.
     If the red base is the sole reason for no verdict, the delivery waits for the target branch to move beyond the base commit recorded in the receipt.
     Its review can proceed, the wait does not count against the item budget or node breaker, and the idle-wait notice tells the supervisor if the branch stays there.
     A retry uses the recorded landing or, for a shared Git branch, the commit fetched from its publication target.
     A local branch reading can also release the wait when it is the target branch and has caught up with the recorded landings.
     The node verifies that the new commit is a strict descendant of the receipt’s comparison base.
     An older, unrelated, or unavailable commit leaves the check without a verdict.
     The delivery's own landing counts as such a move.
     A retry keeps the delivery’s base for selecting packages, tests the delivery merged with the new target commit, and calls a repeated failure a regression only if it is absent from that commit.
     If that merge has a text conflict, L0 sends the delivery to the same rebase rework as a landing conflict (§4.9), naming the conflicting files and applying the same approval rule.
     The scoped check records no verdict for the conflict.
   - At launch, each check command sets `GOMAXPROCS` and `GOFLAGS -p` to the live CPU set divided by the number of running local check commands including itself, rounded down with a minimum of two.
     Generated scoped Go commands, declared or undeclared, give Go a package time limit based on the command’s CPU limit and remaining wall time.
     Give fewer processors more time within that budget, and leave time for Go to report which tests were running.
     The run’s wall limit is the final bound.
     Run the item’s own commands as written.
   - If Go reports only package timeouts and no failed test, record the machine time limit and the package-qualified names of the tests still running.
     Leave the delivery pending and retry after a backoff when a node has capacity, without worker rework.
     On a second consecutive timeout of the same check on the delivery, tell its supervisor which tests were running at both limits.
     If any package-qualified test appears at both limits, name it as likely hung and fail the check.
     A failed test alongside a timeout takes the ordinary failure path.
   - The node reruns the failing packages on the delivered commit.
     It selects the exact names of the failed tests in one invocation per package.
     Subtests run through their top-level tests.
     A package that named no failed tests runs in full.
     The batch suite and scoped check use the same command narrowing, with the whole command as the fallback when narrowing is unavailable.
     A package reproduces its failure if both runs fail and they share a failing test or either run names none.
     A package that passes on retry or fails in disjoint sets of named tests is unstable.
     If every failing package is unstable, the check passes.
     The receipt keeps both delivery runs and names the unstable packages and tests that failed only on the first run.
     The node includes those tests in its wavering notice, even when other tests fail again.
     A retry that cannot complete is inconclusive.
   - The node compares repeated failures against the base with the same selection by name and at most one invocation per package.
     A selected test that does not exist on the base counts as passing there.
     A package that reproduces its failure and passes on the base, or is new, is a regression.
     If both versions fail, a test that fails in both delivery runs and on the base is skipped.
     A test that fails in both delivery runs and only on the delivery is a regression.
     A regression fails the check and reworks the item without a re-run, except on the tip after a landing (§4.5).
     The receipt names the regressions and reports shared failures as "red on the base already, skipped: <tests>" in `show` and the review and coordinator evidence.
   - If a repeated delivery failure cannot be compared because the base does not build or either side has no failing test names, the comparison is inconclusive and reports the reason.
     A regression in another package still fails the check.
     A delivery that repairs a broken build passes for that package when it builds and its tests pass.
     Other ordinary failures of an undeclared check are evidence only.
   - An item may declare `scoped-go-test` itself, as `teuet do` does by default in a Go module.
     The same comparison applies.
     Nothing to test is a pass, and a missing merge base is an `environment` failure.
     The brief assigns the scoped check to the node after delivery and gives the local command for people.
     From the checkout root, `teuet scoped-test <target>` runs the same package selection locally from the merge base with the target commit or ref named in the brief.
     It includes staged, unstaged and untracked files Git would add, inherits the worker's processor limits, and reports concise failures without contacting L0.
   - The receipt lists at most 20 packages that fail on the base for the `base_broken` alert (§5.1).
   - With several repositories the node runs this check in each, against its base, only to list such packages by repository, at most 20 together; a regression is not reported, because one repository may not build without the others.
     Such an item is therefore confirmed only after a verifier run completed on its delivery, also without a command check.
     A repository without a base, or where the check cannot run, is left out, and packages without a repository are dropped.
   - A command check can declare `"final":true` in the API or the JSON form of `--check`.
     A check with `before_landing` also has this effect.
     Its first conclusive failure goes straight to the existing failure handling.
     By default L0 retries a required check once before treating its failure as final, after a landing on the branch tip (§4.5).
     A person or supervisor can still use `rerun_check`.
     Machine interruptions and inconclusive results keep their usual retry rules.
2. **Probe result reuse.**
   Reuse requires the same `TEUET_ITEM_BASE` in both runs, including when it is absent in both.
   A `pass` is reused on the node that ran it only when the command's inputs are confined to the tested Git tree: a plain `go test`, `go vet`, or `go build` command with no shell syntax, environment overrides, or external paths reuses a `pass` for the same tree and command text, and a declared `scoped-go-test` reuses a `pass` on the same tree that tested every package it would test now and excused no failures on the base; the receipt sets `reused_from`.
   Any other command (including outside scripts, shell commands, `mutation`, `fail_on_base`, `before_landing`, an undeclared scoped probe, a bundle, or an item with several repositories) runs again.
3. **Batch suite.**
   The full suite runs the policy pack's `verifier_scripts` (§6.1) on the branch head.
   It is due when something landed beyond the tested head and the last full suite of the branch was queued at least **24 h** ago, whatever its result.
   Each repository branch has at most one open verifier run, tied to no item and routed to a node with that repository.
   Merges to a shared branch count even without a matching local branch.
   Cancelled runs and lost leases do not count.
   - Batch runs wait among the item checks by age (§4.3), under the same verifier limits, memory and pressure rules.
     A targeted acceptance check does not wait for them.
   - When a Go module delivery lands at a different commit from the delivered one, which its checks run on, L0 makes a short pass due on that branch immediately.
     It pins the head and the change range from recorded landings.
     The node compiles every module package, including test sources, and runs only added or changed tests in that range.
     A landing at the checked commit does not make a short pass due.
     Merges recorded during a short pass are covered by a single follow-up when another replay is pending.
     All batch runs share the one open run per branch.
     A due short pass goes before a due full suite or repair run, which gets its turn after one short pass.
     Short passes do not move the day of the full suite.
     Items land independently of the batch result; a release waits for a green full suite (§1.2).
   - A short pass uses the full suite’s retry and history search on its pinned head, starting from the last green pass of either kind.
     It names and reopens a proven item through the same receipt path.
     Without a proven merge, it gives the reason and puts one finding about the combined head before the coordinator.
   - Before searching history, the node retries failed checks on the same commit without reuse.
     It runs each named failing Go test by package and test name in isolation.
     If the command cannot be narrowed or its output does not identify which tests to run, the node retries the whole command.
     A passing retry or a narrowed retry with disjoint named failures is recorded as wavering and counts as a pass.
     An inconclusive retry supplies no culprit evidence.
     For a reproduced failure the node tests the last green commit and bisects recorded merges in first-parent order.
     After a narrowed retry, it searches each test that failed again separately until it finds a boundary for the check.
     After a failing whole-check retry, it searches with the whole check.
     A boundary needs two failures at the same commit and a pass at its first parent.
     A selected test that did not exist yet, including when its package is absent, counts as passing on the historical commit.
     This can miss an earlier regression fixed within the interval.
   - L0 records the search and reports red runs with the branch, failed checks, named tests and newest 20 merges since green.
     The notice, finding and item view show up to five failing tests per check and the number omitted.
     For a proven merge, L0 names the item, commit and checks and reopens the confirmed item once with the failure output for repair on the current head.
     Other items and merges proceed.
     Without a proven merge the report gives the reason and no item reopens; each owner of the newest 20 merges since green gets one notice linked to those items, which ends when no failure of the branch is known.
   - A known failure never delays a due run.
     Every batch run records its receipt and skips the history search and report for failures already reported on that branch since its last green full suite.
     The check, package and test identify a named failure.
     Compiler lines identify a failure without test names when available, and otherwise the check identifies it.
     Short Go checks share named tests and compiler diagnostics with the full suite.
     A later observed pass of a test clears that known failure.
     A pass that skips the test leaves it known.
     When only some failures are new, the report names only those failures.
     When an item reopened by a batch run lands again, a repair run is due immediately.
     It repeats only the checks with known failures, narrowed to the failed tests when all of them have names and the command can be narrowed, and otherwise the whole check.
     A check that passes there clears its known failures, also when the repair removed the failed tests.
     A repair run is not a full suite and does not move the last green commit.
     A green full suite clears the known failures and sends each named item’s owner a linked notice, regardless of the item’s state or which item repaired the branch.
     Resolving a failure leaves the item in its current state.
   - As a person or supervisor, add the daily Go suite to a fresh export and import it.
     Without the `batch` tag, this script would be a required check on every new `teuet do` item.

     ```sh
     teuet genome export --track policy_pack --out policy.json
     python3 - <<'PY'
     import hashlib, json
     from pathlib import Path

     path = Path("policy.json")
     pack = json.loads(path.read_text())
     pack["content"]["verifier_scripts"] += [
         {"id": "full-suite", "name": "Full suite", "spec": "go test -race ./...", "tags": ["batch"]}
     ]
     pack["diff"] = {"reason": "Run the full suite once a day"}

     def encode(value):
         raw = json.dumps(value, ensure_ascii=False, separators=(",", ":"))
         return raw.translate({ord(c): f"\\u{ord(c):04x}" for c in "<>&\u2028\u2029"}).encode()

     pack["sha256"] = hashlib.sha256(encode(pack["content"])).hexdigest()
     path.write_bytes(encode(pack))
     PY
     teuet genome import policy.json
     ```

     To replace or remove the script, edit its entry in a fresh export and import the updated pack the same way.
     The branch needs a pending merge for its first run.

4. **Capacity.**
   Verifiers use memory and pressure (§9.3), with an optional `verifier_concurrency` ceiling.
   Merges need neither model nor verifier capacity.

Worker and verifier runs append `-trimpath` to `GOFLAGS`; mutation tests override it with `-trimpath=false`.

---

## 5. Audit

### 5.1 Detector catalog (kernel, deterministic, zero tokens, real time)

Alerts go through the inbox (§7.4), aggregated by root cause, and resolve when the condition ends.
One about items of several people opens for each owner with their own items.
One without an owner opens for each person of the space: its members, or without a team the owners of its nodes and items.

| Detector | Condition (default) |
|---|---|
| `idle_wait` | The deadline from §2.1 arrives without a new item event. An overdue system wait opens the existing supervisor escalation question with the reason and last event, unless a question already holds the item. One question or alert covers items with the same blocker. People retain their Ask deadline alert, and waiting for an active dependency does not alert. |
| `loop` | Same `failure_class` on two consecutive attempts, neither recorded for a merge conflict by an earlier version, unless a current worker or verifier has a live lease with recent progress (§8.3); also the third delivery under one goal revision, and the fifth of the item, that follows a failed check or a rejection of the one before (T5, before or after landing), once each. One after a merge conflict, a moved base, an interruption or a reopening does not count. The alert states how many followed a rejection and how many a failed check. It stops nothing |
| `budget` | A token or wall-time cap crosses 70 / 85 / 100% (§10.1). Cost is never alerted |
| `credential_invalid` | Probe failure on a credential pool (§8.1) |
| `ready_unrunnable` | Ready for 15 min without an eligible node or runtime, unless waiting for a known quota reset. A routing rule that blocks the current step alerts on the next sweep (§4.3). It MUST name the cause |
| `dispatch_stall` | A run queued for 15 min without a lease, one alert per role. Uses the same capacity wait as the item deadline (§2.1): a run waiting for a place, memory, machine load or a run limit on an online machine with a live lease does not count. A capacity wait with no live lease, an offline machine, or a wait with no known cause still counts. A queued merge or verification with a place it can take or a turn to wait for is FYI in the item and status. Checks with no eligible runner remain P1. The alert resolves when no stalled runs remain. Suppressed while every pool for the run has a scheduled retry or one returns soon (§8.5), or while the step has a routing-rule alert. When live leases fill the places a continued worker could use, the item view names the holding items and runs, their rounds and lease start times |
| `run_silent` | A leased, heartbeating run without an adapter event or verifier output for 20 min, unless its pool is in a retry window (§8.5); one alert per pool. Delivery checks use the next detector |
| `merge_check_slow` | An approved delivery, landed or not, has spent more than 30 min since its first check lease, including repeats. One alert for each affected owner, naming all items checked together, the start time, and the current check, elapsed time and last cleaned output line, or what the check is waiting for. It is FYI in the item and status while the lease is live or the check can take its turn. A dead lease or a queue with no eligible runner raises it to P1 and wakes the owner’s supervisor. Resolves when checking ends. Human waits and deliberate holds do not page. The alert changes no run |
| `l3_absent` | A person has an open P0/P1 Ask or an open P0 finding waiting for their L3, and their L3 has made no authenticated call for 2 h. One never seen counts once the oldest such Ask or finding has been open for 2 h. Only for persons who ever had an L3 token. A hosted session seen within 2 h, started and without an unavailable reason, counts as present; one whose host cannot read the server is not seen (§7.8); §7.6 uses the same rule. One alert per person per absence covers all such items and names the findings. P0 to the person, and P1 to their deputy |
| `node_lost` | `node.lost` for 10 min without a drain. A supervisor heartbeat within one lease TTL suppresses this alert unless the stopped worker held work that has yet to go on. An expired run lease still counts until the work has gone on. Also a hosted grant expired for 10 min, even if workers still heartbeat. P1 in the owner's status, with a push outside quiet hours |
| `node_flapping` | `node.lost` 3 or more times within 1 h. P1 to the node's owner |
| `node_duplicate` | A superseded instance of a node ID still heartbeats, not draining, beside a live current one more than 5 min after the first change (§8.1). P0 to the node's owner; ends once one instance has been alone for a full lease TTL |
| `base_broken` | Receipts of the last 24 h named packages that also fail on the base (§4.11), one per repository (FYI to the owners of the items that reported it); or the same named Go test failed required checks of at least three different single-repository items of one repository within 24 h (excluding time limits and killed processes), one FYI alert per test and repository carrying all items, their first and latest failure, and closing 24 h after the latest failure. While it is open, the rework brief of an item whose only failed test is this one names the alert and asks the writer to repair it here only when this item's change causes it |
| `token_waste` | Hourly, one alert per person when waste exceeds 15% of the recorded 24 h amount with at least five finished worker or reviewer rounds. Also checks open key results for stalled value. Neither check holds a run |

Count each token once, in order:
- Waiting for commands when confirmed wait-only calls used more than 10% of the run's tokens.
  A wait-only call polls a running command without sending input.
- Long history when the median call exceeds 64 000 tokens.
  Count cached input after allowing one peak-sized call and subtracting observed waiting.
- Remaining amount of repeated rounds (rejection, conflict or failed check), repeated reviews and rounds without a result.
- Hosted supervisor usage above 30% of the same person's worker usage over the same day.
  Count unassigned supervisor usage too.
  Worker runs without a number add nothing to the allowance; when no worker run has one, the share is unavailable.

When all counted usage can be priced at declared list prices (§10), the amount is estimated USD, with a note when cache writes were priced as input.
Waiting and long history are valued at the cache-read price and deducted from the run amount before assigning the remainder.
Thresholds for context size and waiting calls still use tokens.
If any counted usage cannot be priced, the whole reading uses tokens and gives a reason and count of unpriced runs or sessions.
Runs without token numbers remain unmeasured.

The share alert wakes nobody.
It names the largest part, its amount, token count and share, and its three largest contributors.
For each run include the item, round, run ID, tokens, model calls, median tokens per call and tokens before the first write where recorded.
Hosted usage identifies its session and item where recorded.

The addressee answers from their brief or status with `teuet ask answer --alert ID --option OPTION --reason SENTENCE`.
Acceptance covers the cause until the share rises by more than a quarter in the same unit.
A change of unit makes the new reading the accepted baseline without reopening the alert.
A `changed` answer can add `--item ITEM`.
The alert and item show the answer, and `teuet efficiency` shows the item, confirmation time and comparison.
The first sweep at least 24 h after confirmation with the delivery on all targets compares the day after confirmation with the day before the earlier of the answer and confirmation.
Both show counts and shares for waste, repeated rounds and confirmed items with post-confirmation problems.
Waste must fall and neither other share can rise.
A failed or unknown comparison opens the alert again with the earlier answer, the item and all three pairs.
A share with insufficient evidence is unknown and shows its counts.
Waste comparisons across units are unknown and give the reason.
Earlier readings without a stored unit use tokens.
A change can be withdrawn in the same item by the supervisor.
Reopening the item restarts the wait at its next confirmation.
Cancellation ends the wait, and while the item is parked the alert returns with the answer if the waste share rises by more than a quarter.
Without an item the first sweep at least 24 h after the answer still judges waste alone.
After improvement, a different cause or a fresh day's breach can open a new alert.
The first sweep resolves alerts from replaced token-waste rules and keeps their answers as history.

For an open key result, compare leading numbers in its current value and target, ignoring suffixes.
Only a new smallest distance to the target is progress.
A change to the numeric target starts a new comparison.
Show a missing, non-numeric or undated reading as such, and mark a value stale when its last report is older than seven days.
These readings do not count as stalled.
An explicit report of the same current value counts as another report.

The hourly check asks after at least two numeric reports without progress and when recorded tokens spent under the key result since its last improvement exceed three times the usual price of one unit gained.
Count finished run usage and assigned hosted supervisor usage under the key result that held the item at the time of the charge.
The usual price is the median of tokens per unit gained at improvements in the last seven days.
Improvements without recorded spending supply no price, and fewer than five priced improvements give no question.
Reconstruct progress from the before and after values of OKR audit events.

One open P1 `token_waste` question per key result goes to its owner or the effective owner of its items and wakes their supervisor once.
It names the current value, target, last improvement time, tokens spent since then and the usual price.
The addressee can answer `accepted` with a reason or `changed` with a reason and optionally an item.
The next question requires twice the cumulative spend at the previous question without progress.
Progress resets that threshold.

### 5.2 Auditor
- An auditor is a run that only reads, preferably on another vendor than the work it audits.
- It judges process semantics (§5.3) without reviewing code or duplicating detector checks.
- **Triggers**, in priority order: the item crosses 50% of its token or wall-time cap; it is `delivered` and, if it has a required `probe` or `mutation` check, the verifier has reported its first result for that delivery; a random sample of active items (default **5%** per day).
- Auditors MUST NOT steer L1/L2.

### 5.3 Finding lifecycle
A finding names what the delivered result gets wrong or leaves out against the goal, or what it changed outside the goal, and where to see it.
A wish for another check, a baseline run, a report, a citation, a record or stronger acceptance criteria is not a finding.
If a check passes despite a wrong result, name the wrong result.

Fields: `id`, `dossier_id`, `category ∈ {intent_deviation, over_building, misprioritization}`, `severity ∈ {P0, P1, P2}`, nonempty `evidence_refs`, actionable `recommended_action`, `scope`, `state`, `auditor_run_id`, `policy_pack_ver`.

Findings never expire and move from `open → acknowledged → acted | dismissed`.
P0 and blind-sample findings (§5.6) go straight to L3, and P0 also goes to the human.
Others depend on the item:
- **Open item:** the next review and any worker starting first get the claim.
  The reviewer answers `holds` or `does_not_hold` with evidence.
  A claim that holds joins requested changes as `acted` or stays open on approval.
  Other answered claims are `dismissed`.
- **Closed item:** `closed_findings` (§4.2) wakes L2 for up to 20 of one KR, oldest first, once 10 are open or the oldest is 24 h old.
  L2 gives a reason for each answer.
  `act` reopens the item for a finding that holds (§3.2).
  `dismiss` records the reason on the item.
  `unsure`, omitted and unrepairable findings go to L3 as one line per KR.
  If L2 is off, L3 gets the batches.

Report provisional L3 dismissals separately from dismissals grounded in a human's words.
Record P2 intent drafts about report format or requirement traceability alone as `finding.noted`.

### 5.4 Dedupe, cooldown, quotas, anti-oscillation
- Dedupe key: `(dossier_id, category, evidence hash set)`.
  Cooldown: one finding per `(dossier, category)` per **4 h**.
- Caps, never on P0: per L3 **10** a day, by severity, the rest marked `held_from_digest`; per shard **3** an hour, the rest dropped.
- Rework caused by a finding carries `provenance=audit`.
  While the latest execution run at the current intent has it, no further audit is triggered, nor by the same evidence hash.

### 5.5 Hit definition, precision, catch rate
A **hit** pairs one finding with one human active correction (§13.1) when all hold: same dossier; same category; finding created before the correction and within **24 h** of it; finding actionable; finding not dismissed.
Each finding and each correction matches at most once (greedy by earliest finding).

- `precision = acted / (acted + dismissed)`; target ≥ **0.8**, shown with the number of undecided findings.
- `catch_rate = hits / human_active_corrections`, rules (§6.5) excepted.
  It is **diagnostic only** and MUST be displayed with precision and findings per 100 dossiers.
  Neither is an optimization target for automated evolution.

### 5.6 Blind sampling for misses

**Draw.**
Each week L0 deterministically draws `blind_sample_rate` (default **5%**, minimum 1 of a nonempty population, maximum 5) of all items confirmed in the last complete UTC ISO week.
Items already drawn for that week count toward the total.
An earlier draw above five keeps all its items and adds none.
A KR with a recheck rate (0–100 percent) leaves this draw: each of its items is drawn once when it closes, by the same hash at that rate, and always when it was judged wrong before, unless the rate is 0.
An item closed again unchanged keeps its earlier result.

**Run.**
One live reviewer run per open sample, on the worktree of the confirmed delivery.
In the weekly draw at most one is leased at a time, last in the queue (§4.3), and an ended run delays the item's next by six hours; under a recheck rate it waits only after repeated runs without a result.
Vendors with a succeeded worker run on the item are excluded, and one other than the latest approving reviewer's is preferred.
Without a pool the sample stays open and is no `dispatch_stall`.
A weekly sample that no reviewer can check out (no repository or several) stays open until a person submits the blind review on the server machine with `teuet blind-sample review`; a recheck rate does not draw such items.

**Brief.**
Goal, checks, changed files, review rules and the reference (§4.1), without the item's history or the fact that this is a sample.
The reviewer may request changes only for an unmet acceptance criterion, a wrong result in normal use, or a change to data that must stay unchanged, and then cites file and line, gives steps that reproduce the error, and says whether the merge target still has it.

**Result.**
An approval is `reviewed_clean`.
A request for changes is `missed_drift` and opens one P1 `intent_deviation` finding for L3.
When the target still has the error, L0 reopens the item (§3.2), under a recheck rate once; judged wrong again, L3 decides.
Sample reviews are excluded from item token, wall-time, tier and first-pass measurements, sample findings from precision, catch rate and findings per 100 items.

**Counts.**
The closed items of each KR are split into checked right, judged wrong, not checked yet, and cannot be checked; closed alone is never shown as verified.
The efficiency report gives reviewed `n`, judged wrong `k` (without `wrongly_judged` ones, §3.2), L3 dismissals among them `m`, and `k/n` with a two-sided 95% Wilson interval.

### 5.7 Evaluation cases and lenses
A person records a past case with `teuet eval add`: item, source, category and whether a finding was expected.
Only `teuet proposal replay` (§6.4) reads these cases.
An audit lens needs none of them: once active in the item's `policy_pack` (§6.5), it stands in the auditor's brief.

---

## 6. Evolution (harness self-improvement)

Evolution changes the harness — routing, templates, lenses, rules — never model weights.

### 6.1 Genome structure and versioning

| Track | Contents | Attribution | Change path |
|---|---|---|---|
| `router_state` (fast) | Routing table, capability posteriors, reviewer weights | Per run | Online bandit within bounds, auto-rollback |
| `policy_pack` (slow) | Brief templates, review and audit lenses, rules, tag-scoped anti-patterns, non-forbidden thresholds, verifier scripts | Per item (pinned at creation) | Comparison (§6.5), human approval (§6.7), or manual verifier import |

Each version: `{track, ver (monotonic), sha256, parent_ver, created_by, created_at, diff}`.
The team shares one lineage; individuals MAY override only notification and authorization preferences.
`policy_pack` versions SHOULD be exportable.

A verifier-only change from `teuet genome import` by an authenticated person or supervisor applies at once.
The proposal records the caller, time and reason.
Policy rollback keeps these edits, including removals.
Changes to a person's rule checks still require that person's approval (§6.5).

### 6.2 Signals
Verdicts (relayed ones weighted, §7.5), overturned AI decisions, active corrections, audit misses and false positives, recurring attempt failures, post-confirmation defects, `router_state` step-cap overflow (§6.7).

### 6.3 Proposal generation and throttling
Manual verifier imports (§6.1) skip recurrence, the weekly limit, comparison and expiry.
The following gates apply to proposer runs and other imports.

- Proposals are signal-triggered, never scheduled: **≥3** occurrences across **≥2** items, or a rule not followed for the **2nd** time (§6.5).
- A proposer run starts only when its cause has evidence that no earlier run of that cause has seen; its brief shows what earlier runs concluded, including refusals and the recorded reason for removing a promoted change.
- The brief lists each tag on the cluster's items and how many of those items have it.
- An anti-pattern applies only to items with at least one of its tags.
  Before storing a proposal or starting a waiting comparison, L0 checks each added anti-pattern against the named failures, or all past items if none are named, before assigning comparison halves.
  A proposal with an unmatched entry is refused with the entry, the number of items checked and their tags, and a waiting draft with such an entry stays out of comparison.
- L0 refuses a proposal before storing it if it would automatically start a comparison of more than **2** changes.
- Rule-type proposals are disabled until **50** confirmed items exist.
  At most **3** proposals per week, not counting those for a repeated rule; they expire after **14 days**.
- Every proposal MUST name the historical failures (item IDs) it would have blocked and its ladder rung (§6.9), except stale-rule deletions, which name the rule ID.

### 6.4 Evidence
Offline replay and paired shadow runs are optional evidence and decide neither comparison nor approval.

### 6.5 Comparing changes
A rule, anti-pattern or lens in the active `policy_pack` carries its author, reason, version and state (`active`, `comparing`, `pending_approval`).
A rule names its readers: `worker`, `reviewer`, `coordinator`, `supervisor`, each with at most **15** rules, compared ones included.
Rules for supervisors stand in the L3 brief (§7.8), which never carries a compared text.
Halves are compared only for changes no person asked for and for two wordings of a person's rule.

- **Rule of a person.**
  `teuet rule add "<text>" --for <readers>`, by a person or by a supervisor with a verified relayed message (§7.5), applies to every new item and brief at once and never expires.
  Only that person's command or verified message (for reviewers' rules see below) removes, replaces or rewrites it or removes its checks; a rollback keeps it.
  New words keep its ID and repetitions.
- **Rule of a supervisor.**
  `--why <items>` starts a comparison, `--all` applies it to all new items, `teuet rule keep|drop <id>` decides.
  A compared `--replace` needs the same readers, one at a time per rule; keeping it removes the original.
- **Limit.**
  At most **2** changes of all kinds are compared at once.
  Automatic proposals take a free place unless the rule reaches supervisors, and otherwise wait in `draft`.
- **Rules that reach reviewers** apply at once when a person adds them, or when the supervisor quoting a person states with `--stricter` that no review is loosened; any other quoted one waits for that person's own command.
  A message is never enough to change or remove a person's rule that reaches reviewers.
  For one of a supervisor or proposal L0 first queues a reviewer run without an item on another vendor than its author's, repeated an hour after a run without an answer: `approve` starts the comparison, `request_changes` drops the rule.
  One that also reaches supervisors or replaces a person's rule waits for a person, who can keep or drop it at any time.
  If no pool serves a supervisor's recorded runtime, the vendor stays unknown unless the heartbeat for the member's matching hosted lease reports at least one model and every reported name exactly matches a pool declaration, in which case all matching vendors count.
- **Results.**
  At 24 hours each enrolled item yields its first-pass results (§14.1), tokens if confirmed and whether the item had a problem.
  An item counts once if a delivery was committed on any target and the same artifact in the same goal revision later failed a required check or was rejected within those 24 hours.
  Problems include reported defects, reopenings and pre-0.11 post-merge failures or regression questions.
  Unfinished items count as they stood.
  L0 pairs the halves in creation order for the sequential test.
  For first-pass acceptance each pair contributes the difference in the two items' rates, provided both have a result.

  | Result | What follows |
  |---|---|
  | Clearly better | Proposed to keep |
  | Clearly worse on acceptance or problems | Stopped at once; the supervisor is told |
  | Neither after 7 days | Proposed for removal, with the difference detectable at 80% probability |
- **Two wordings** are judged once, after 7 days, by the items in which each was not followed.
  The older stays unless the newer is clearly better and the person keeps it.
- **Said again.**
  `teuet rule again <id> [--item <item>]` records a repetition as `not_followed` when the brief carried the rule (by the item's pinned version, or the version of the supervisor's last brief) and as `not_reached` otherwise.
  *Not reached*, and a new item like it would not get it either: L0 proposes to widen readers or tags.
  *Not followed twice*: a proposer run starts at once with the rule, the person's words and the items, and goes along the ladder (§6.9); a text that adds only emphasis is refused.
- **Checks of a rule.**
  An approved check is required in every new item with its tags, beside the item's own; a goal revision keeps it until the check or its rule is removed.
- **Measure of a person's rule**: its repetitions before and since its last change, in the items that carried it; no other number, and no proposal to remove it.
- **Seen by people.**
  `teuet rules`, the Evolution page, the digest and the L3 brief show results, why a rule waits, and how often and when one was said, the most repeated first.
  A person can veto every rule but another person's.

### 6.6 Pinning
Item creation fixes the policy pack version and the half selected by `hash(item, change)` for each 50/50 comparison.
Every brief and count uses the same selection.
Audits without a single item omit comparing lenses.

### 6.7 Promotion tiers

| Change | Gate | Approver |
|---|---|---|
| `router_state` weight updates | Online bandit, clamped to step cap (≤10% relative/hour) | Automatic; a human for recurring overflow proposals |
| Rules, anti-patterns and lenses | §6.5 | §6.5 |
| Answer to a repeated rule: only new checks, or a widening that adds no reviewers | None | Supervisor or any person |
| Answer that replaces, loosens or removes a person's rule, or is no check, widening or hint | New words: two wordings (§6.5); for supervisors only, none | That person |
| Other proposals (templates, thresholds, routing, autonomy, verifier scripts, deletions) | No comparison | Human approval |
| Forbidden zone | Human edit only | Never proposed automatically |

### 6.8 Rollback
Both tracks can be rolled back by hand.
A policy rollback writes a new version for new items; existing items keep their version and half.
The router restores the last good version by itself when the escaped-defect rate or first-pass failure rate over 7 days (n ≥ 10) exceeds twice the baseline.

### 6.9 Minimum-weight ladder
Every proposal MUST try rungs in order and justify skipping any; for a repeated rule, with one reason per rung:
1. Deterministic script or probe (zero tokens).
2. Routing adjustment.
3. Anti-pattern injected only for matching repo/stack tags.
4. Global rule — **one-in-one-out** at the cap (§6.5); one of no person unmatched for **30 days** is proposed for deletion.

### 6.10 Forbidden zone (human-only)
Automated processes (proposer, auditor, router, L2, L3) MUST NOT modify: **metric definitions** (including failure taxonomy and hit definition), **acceptance**, **permissions** (autonomy envelope and taxonomy, §9.10), **evaluation sets**, **what people are asked** (Ask and alert thresholds, inbox tier rules), **audit trigger conditions**, **space-wide budget thresholds**, and **space-wide budget caps**.
An item's own token and wall cap is not space-wide: its owner's own L3 may change it (§7.1).
It changes no cap of another member's item, and proposer, auditor, router and L2 change none.

### 6.11 Cold start
Observations record from ledger seeding, from which the **2-week** shadow window counts.
After it, `teuet autonomy set --learned-routing on` can publish at once from them.
With insufficient samples, proposals argue from named cases.

---

## 7. Collaboration

### 7.1 Ownership, steers, remarks and transfer

**Who may change an item.**
Its owner; the owner's supervisor; L2 and the rules of L0 within their limits.
Every principal acts for one member: a person and their supervisor for the member whose ID they carry (§7.6), a node for its owner, a run for the owner of its item.
One kernel check compares that member with the `owner` of the item or node, whatever the kind of the principal; what is reserved to the person (§7.8) stays so.
- On an item it gates filing it for a member, every steer scope but a plain remark (so also caps, park, cancel and `--now`), `order`, `first`, title, due date, `move`, `fold`, `okr prune --apply`, claiming work for it, an Ask a person or supervisor opens on it, a person's verdict, direct or relayed, a decision on its audit finding, and a recheck that reopens it.
  `limit` on a KR and `l2 on|off` need it for the goal's owner, if set, and for every unfinished item beneath.
- On a machine it gates `limit node/<ID>`; `limit` on a runtime needs it for every machine that offers the runtime.
  Leases follow §9.3.
  A run is stopped or steered only through its item.
- The space owner (`teuet init --owner`) passes it in person, never through their supervisor, for an existing item without a run leased on another member's machine, and for no machine or cap (§8.3 has the one exception for a machine).
- Another member acts only through what the owner gave before: a grant (§2.4), a transfer, a deputy (§3.2), a machine that serves the team (§9.3), or an accepted work request.

L0 refuses anyone else with `forbidden`, writes nothing but the audit row of a refused relayed or delegated verdict, and names the owner and `teuet ask request`, or `teuet say --to <owner>` for a machine.
Goals, KRs, dependencies and merge points are open to every member, several may work on one KR, and an item may depend on another person's.

**Work requests.**
`teuet ask request --to <member> [--for <item>] --goal "…" [--check "…"]` opens a supervisor-first Ask with a draft item, at most one open per item and member; `--for` holds the requester's item on the answer.
With `--action-token`, the same member repeating the same work request gets the first Ask even after an answer or timeout, and a different request under that token conflicts.
- The addressee's supervisor answers, or the person when there is none or when it concerns spending, irreversible work or goal changes (`--to-owner`).
- `accept --kr <KR>` (which may change goal or check and shows the difference) creates an item owned by that member and makes the requester's depend on it, in one transaction.
  `refuse` needs `--reason`.
  At the deadline the requester is reminded and nothing is accepted.
- For a member's delivered or confirmed item, `teuet ask request --back <item> --reason "…"` asks them to `change`, `open_item` or `explain`.

**Remarks.**
A `teuet say` from anybody else is kept with the item under its author, enters no brief and reaches no running worker.
This also applies to a remark sent with `--rework`.
The owner's supervisor, or without one the owner, is told once.

**Transfer.**
`teuet dossier transfer <item> --to <member> --reason "..."`: only by the owner in person, or by any human member when the owner left the team.
The item, its runs and evidence stay, open and timed-out `keep_waiting` questions move, and the new owner and their supervisor are told.
For a shared such question, the items that stay keep the original question and its addressee.
The transferred item gets its own open question for the new owner in the same transaction, with a history link to the original.
Both questions can be answered independently.

**State-mutating steers (CAS).**
L0 applies one iff `base_rev == dossier.rev`; otherwise it rejects with `base_rev → rev`.
When owner and supervisor change the same scope, L0 records `steer.override_notified`.
An `approach` steer on an item that waits on L2 settles its rework decision and queues the worker.

**Rate limit.**
Per author and item, at most **2** approach or goal corrections per **30 min** that end a leased run or take back a review-approved delivery.
A third is refused (`steer.rate_limited`) with the time of the next one.
Other corrections do not count.

### 7.3 Objective priority, order and limits
Humans set a total order over Objectives; ready work is served in the order of §4.3.
These settings adjust it without a new goal revision, and leave running work alone:

| Command | Effect |
|---|---|
| `teuet order` | Replaces what an item waits for (§2.1) and names each order that holds nothing with its reason. An order cannot change the start while its worker runs. `teuet show` names the item that holds the wait. |
| `teuet limit` | Caps the workers of a KR or runtime; `node/<ID>` caps all model runs of a machine from the next heartbeat. 0 stops new starts, `none` lifts |
| `teuet first` | Puts an item before the others of its Objective and priority: those a person put first lead, then the latest |

Each records who, when and why.
What a person set, only that person changes.
What an L3 set is a default for other L3s and L2 (§4.2) unless pinned, and a person who may change the item (§7.1) can always change it.
Dependencies given when an item is filed belong to nobody.

### 7.4 Inbox
**Notices.**
What a member only has to know is an alert of kind `notice`, which ends with its cause and is never a decision (§14.1).
A P0 or P1 notice about one item is a note on its status line (§14.1), where the owner's supervisor reads it, and it wakes `teuet l3 wait`.
One without an item is about the member's machine, session or credentials and stands with the person, as do `credential_invalid`, `l3_absent` and `hosted_l3_failed` alerts.
A stored question about a sign-in, session or node that can only be acknowledged ends the same way, as `condition_cleared`.

**Sources:** Asks, audit findings that wait for L3 (§5.3), detector alerts, the daily relayed-verdict digest.
In digests, items that share a `root_cause_key` count as one; resolving the cause resolves it.
What waits for a member is decided once, by the status lines (§14.1).
Digests to the person leave out what their active supervisor settles, and P0 findings that wait for that supervisor raise no push.
There is **no** per-person cap on pending items.

**Supervisor-first delivery.**
An Ask without an item goes to the person, and their answer wakes their supervisor.
It defaults to `keep_waiting` and may use `route_to_deputy`, but has no item to park.
The Asks `rework_cap:`, `l2_wake_budget_exhausted:`, `escalate_intent:`, `merge_conflict:` and work requests (§7.1) go to the supervisor first, except P0 Asks and Asks on irreversible items.
The owner sees them and can answer throughout, but they stay out of what only the person can settle (§14.1), notifications and digests until there is no supervisor, the supervisor is absent (§5.1), four hours pass, or the supervisor hands the question over (§4.5).
L0 then sends one notification with the reason, respecting quiet hours.

**Tiers:**

| Tier | Contents | Delivery |
|---|---|---|
| P0 | P0 findings; irreversible-risk Asks due before the next digest; the alert about a missing daily digest (§8.2); `credential_invalid` | Immediate push except for findings with an active supervisor, also in quiet hours; a copy to the deputy outside the deputy's own quiet hours |
| P1 | Other Asks, findings and detector alerts; digests | Digest every **4 h** in the addressee's `timezone`. A batch due in quiet hours folds into the first one after them |
| FYI | Everything else | Dashboard only; those opened in quiet hours join that same first digest |

Delivery runs the notifier command (§12.1); each request names the `recipient` member and omits it for shared or role addressees.
Without a notifier L0 creates no digests or pushes but still records everything, and `teuet node doctor` says so.
An unsent digest is retried only within its own period.
That the server itself is gone, a watcher on another machine reports (§8.2).

**Timeouts.**
Default deadlines: authorization 24 h, irreversible_risk 24 h, product_tradeoff 48 h, field_acceptance 72 h; then `timeout_default` applies (§2.5).
Irreversible actions are **never** auto-approved.

**`teuet l3 wait` (`GET /api/v1/l3/wait`)** is a read that blocks on the caller's outbox cursor (`--after` or `--cursor-file`) and returns for the **L3** causes of §4.2:

| When | What |
|---|---|
| At once | A new rejection, failed check or question; an L2 transfer; an item stopped or refused twice per goal revision; an item marked with `teuet await` that needs a person; a person's word; a pressing Ask, alert or P0 finding for the caller; a remark or transfer on their item; words to the supervisor (§7.8); the answer or expiry of their work request; any other event of a goal with L2 off; any state change of `--dossier <D>` |
| 60 s after the first, or with the above | Closed awaited items, the last open item of a named key result closing even with `--detach`, `upstream_changed` alerts, other pressing findings |
| With the next wake, after 30 minutes, or with the row above at once when the caller's last unfinished item closes | At most 40 lines: what changed below a closed item, also when its alert is settled, ordinary closings, settlements by L2 or a rule, runtime changes |

- The reason for a return stays in the history of its round.
  Approval of the later delivery clears it from the present state in the item, status and news, even while checks are outstanding.
  News names an open reason only for evidence after this supervisor's cursor.
- An update of a standing alert is no event unless its kind or addressee changes or its urgency rises; every upstream change is one.
- An answer holds the status lines (§14.1) of what woke it and all that wait for the member, one notice for each remark, transfer, word and answer, and the next cursor.
  `events` names the items among them with news that no Ask, alert, finding or notice of the answer tells, except a stop, a transfer or a wait: the status shows those while they stand.
  The line of a group of audit findings keeps its `root` while any of them is open.
  `--timeout` exits with a distinct status (never 0, 1 or 2) and does not move the cursor past unreported events.
- A token revoked during the wait gets only 403.
- The host of a hosted L3 keeps this wait (§7.8).

### 7.5 Relayed verdict verification and daily deny
- **What a supervisor relays.**
  `human-relayed` verdicts, relayed goal writes (§2.6.1), invitations (§9.2), rules of a person (§6.5) and a person's space-page entries (§1.4) MUST carry `on_behalf_of`, `source_msg_id` and `quote`; relayed steers MUST carry `source_msg_id`.
  One message may back several writes.
  A relayed verdict is taken only on behalf of the item's owner or of a member whose grant from the owner (§2.4) covers the item: an `acceptance` grant for an approval, a `verdict` grant for `reject` or `modify`.
- **Check.**
  `teuet watch --verify-message` runs a command, not the notifier (§12.1).
  It must return `{"verified":true}`: the message exists, its author is `on_behalf_of`, and it precedes the write; all but steer checks pass the quote.
  Unset or unverified, the write is rejected with the reason, which may be the command's `mismatch` or `unsupported`.
- **Deny.**
  With a notifier each human gets a daily digest of relayed and delegated verdicts and of steers on their behalf, and MAY deny a **verdict** within **7 days**.
  That sets `denied_at` and voids the signal for evolution; a confirmed item records `defect.reported` (`verdict_denied`), and a rejection without a later run or attempt goes back to `delivered`.
  Denying a steer is not yet implemented.
- **Take back a goal write.**
  The person MAY revert an exact relayed goal event (`okr revert <event-id>`) while it is the last change of that goal: an edit restores the values, a move needs its earlier Objective open, a new goal is closed and its active work parked.
- A random **10%** of relayed verdicts are spot-checked by asking the human.
  Unchecked ones weigh **0.5** in evolution signals.

### 7.6 Delegates and offline continuity
- Each human sets a time zone, a **deputy** to whom Ask timeouts MAY route, and optionally `notification_prefs.quiet`, a local `"HH:MM-HH:MM"` window that may wrap past midnight.
  It holds P1 and FYI items, never a P0 push (§7.4).
- Only the member changes their profile; for a name without a person the rule for its credentials (§9.2) applies.
- Each member has exactly one supervisor.
  Its principal has the member's ID and the kind `l3`, and every text that names it says so (`alice (supervisor)`).
  Only authentication (§9.2) leads from a token to the member.
  Rows of earlier versions may hold another name of the supervisor; they stay as they are and are read as that member's.
- L0 generates an L3 brief on demand (what waits for the member, KR progress) from which a fresh session resumes.
- Every authenticated call of an L3 sets its `last_seen_at`, unaudited.
  The Fleet view shows each member's L3 as **active**, **idle** (after 2 h, as in §5.1) or **not connected**.

### 7.7 Ledger selection and onboarding

**`teuet do "work"`** creates one item per goal, with repeatable `--check` commands or JSON checks.
For example, `--check '{"id":"words","kind":"probe","spec":"./check-words","required":true,"before_landing":true}'` requires the command to pass before landing.
In a Go module without one, the default check covers the packages the delivery affects; without an executable check, review is the required evidence.
Without `--kr` it uses the space's standing Unfiled KR, outside objective progress; `dossier move ITEM --kr none` moves an item there.

`do` follows its items and reports the result; `--detach` returns at once.
When no background service can take the work, it runs the claim loop on this machine and shares the machine's worker state; it finishes runs it started for other items before it ends.
For this decision, `do` uses dispatch's repository matching, including `*` for every repository.
Naming a model adds its installed runtime to `node.json`.
Ctrl-C stops the local runs and records their sessions for `--continue [ITEM]`; a second one exits immediately.
Closing the terminal does not stop it.

**Which ledger.**
`--home` overrides `TEUET_HOME`.
Otherwise the repository's common Git directory is its identity across worktrees.
`--space NAME` picks an existing space; without it the joined space that serves the repository or the assigned one is used, else `do` creates a local one.
Several assignments require an explicit choice.
The assignment file is locked, replaced atomically and kept outside the worktree; `teuet home` lists the spaces.

**`teuet invite <name>`** prints one text to pass on: the link `<server>/join#member=<name>&token=<secret>`, the install command with it for Linux or macOS and for Windows, until when it is valid and that it works once.
JSON has the same parts.
`teuet invite list` and `teuet invite revoke <name>` manage unused invitations (§9.2).

**`teuet join '<link>'`** joins from the whole invitation link without asking for the invitation.
Both `install.sh --join '<link>'` and `install.ps1 -Join '<link>'` install and then call the installed program, making the adapters available on PATH for the join.
`/join` serves the browser page to clients requesting HTML and plain-text instructions to other clients.
The invitation fragment stays on the client.

The hidden prompt, `--link-file`, and `teuet join <server> --member <member> --token-file <file>` still work.
A second home for an existing member uses a separate `--home` and an invitation that member made, or their own human credential with `--token-file`; both leave the member's profile as it is.
Join never logs, prints or saves the invitation.
Use the prompt or a private file when the calling shell records commands.
In order, join

1. checks for Git and qualifies the bundled adapters of installed vendor CLIs or the `--runtime` candidates before redeeming the invitation;
   With no working agent, join names what to install and how to retry.
   Use `--runtime none` to register without an agent, background service or trial.
   The legacy server and token form with `--no-service` can still register a machine with no installed agent.
   When an adapter supplies a login command for a signed-out CLI, join shows it and asks the member to repeat the same join command.
2. stages locally generated human, L3 and machine credentials, registers the machine and activates those credentials.
   Join saves the checkout assignment and node configuration only after registration.
   A refusal disboxs the staged files, and an unconfirmed request keeps the credentials needed to recover the same registration.
   A corrected link can start a new registration if the previous server never answered.
   Repeating the command after interruption uses the same credentials and node if the invitation was already redeemed here.
   When another machine redeemed it or it expired, ask for a new invitation;
   When the name differs from the invitation, use its intended name or ask an owner for a new invitation.
3. binds the current checkout by explicit mapping or credential-free origin match.
   Outside a checkout it clones the sole registered repository with a shared Git address, using the machine's Git credentials without prompting.
   When several qualify, name one with `--repo ID`.
   Without a shared Git address, join shows how to use an existing checkout with `--repo ID=/path`.
   A clone never overwrites an existing checkout, and failure names the address without credentials and the required Git access;
4. starts the background service unless `--no-service` was given, then runs the doctor checks;
   With `--no-service`, join shows how to run the node in the foreground for the selected home.
5. files and follows a repository-free trial item owned by the member and routed to this machine, choosing the cheapest model when declared costs can be compared.
   With `POST /api/v1/join/trial` the person names the machine and optionally a model of one of its runtimes.
   L0 checks the active registration and ownership, constructs the fixed goal and file check, and uses the recorded trial and its evidence to decide whether to reuse it or file its one successor.
   It reports “this machine is ready to work” as soon as a worker on this machine delivers and the file check passes on that delivery.
   Review and confirmation can still be pending.
   `--no-trial` skips the item and reports that work readiness was not tried.

Join prints progress on standard error as the trial changes and the supervisor starts, and waits at most five minutes for both together.
If the trial fails or is still running at the limit, the machine stays joined and the output names the item and the reason.
Running join again follows a running trial, reuses a successful one or files a new one after a failed check, cancellation or parking without success.

The final line gives the result or the next action.
A failed join, configuration or trial exits nonzero.
The legacy join forms with `--no-service` retain their registration-only exit status.

Join and `teuet setup` ask on a terminal whether the machine is usually on (yes) and what share of each CLI's quota teuet leaves free for the member's own use (20%), and nothing else, with existing `host_l3` and `reserve` settings as defaults and `--host-l3 yes|no` and `--reserve PERCENT` available without a terminal.
A usually-on machine starts the hosted supervisor service when supported, a hostable CLI is signed in and the member has no other host.
Automatic selection prefers Claude, then Codex, then Agy, never overwrites an explicit `host_l3` choice, and defaults Agy launches to `--no-server`, `--add-dir` for node state, `--prompt-interactive`, and `--continue` on restart with one fresh retry.
Because Agy reports no context window, its window stays unknown and the output names `host_l3.context_window`.
A missing CLI, sign-in or tmux is named with the one command that repairs it, `teuet node doctor` and join output name the chosen CLI or each CLI's reason when none can be used, and "unconfirmed" is only a state that could not be read.
`--serve-team yes|no` on both commands switches running items of teammates (§9.3), on a registered machine once every answer is valid; alone, `teuet setup --serve-team` asks nothing and changes nothing else.

The closing text and JSON report, in this order: the shared space the member joined; their own supervisor, where it runs and how to tell it a goal; the CLIs that run the member's items on this machine; and whether running items of teammates is on, with the command that changes it.

### 7.8 The supervisor's session

**Selection.**
One durable `hosted_l3_leases` row per member holds mode (`manual`, `hosted`, `paused`), runtime (an opaque name), epoch, hosting node and instance, proof digest and expiry.
Without a row the epoch is 0 and ordinary planning works.
- Every switch or pause compares the required expected epoch and advances it once, also for the same runtime or node.
  A manual switch grants a **120 s** lease at once; a hosted one waits for a host's pull; a pause keeps the runtime and clears the writer.
  A manual selection blocks all hosts until its lease expires; then any host can claim, with its own runtime.
  A pause blocks all hosts until the person switches.
  The selection survives expiry and restart until a host claims.
  Each transition, grant and manual renewal is audited as `host_l3.leased`; a hosted renewal within the epoch only moves the times of the row.
  A hosted selection without a runtime takes that of the host that claims.
- `teuet l3 status` (`GET /api/v1/l3/status`) shows a member's human or L3 only their own selection and, as `problem`, what the host reports.
  When the member has a host that registered in the last **48 h** and a pause or a manual session blocks it, `problem` says since or until when and names the exact command that starts the host.
  It never supplies a proof or renews.
- Only the human owner, without a session header, changes their own selection:

| CLI | Body of `POST /api/v1/l3/switch` |
|---|---|
| `teuet l3 switch --runtime alpha --expected-epoch 0 --new-session ./session` | `{"mode":"manual","runtime":"alpha","expected_epoch":0,"proof_hash":"<lowercase SHA-256 hex of proof>"}` |
| `teuet l3 switch --mode hosted --runtime beta --expected-epoch 1` | `{"mode":"hosted","runtime":"beta","expected_epoch":1}` |
| `teuet l3 switch --mode hosted --expected-epoch 1` | `{"mode":"hosted","expected_epoch":1}` |
| `teuet l3 pause --expected-epoch 2` | `{"mode":"paused","expected_epoch":2}` |

An old expected epoch or a stale session fails with HTTP 409 `stale_epoch`, a live session with 403.

**Session file.**
The owner CLI exclusively creates a private 0600 file `<decimal epoch>.<proof>` per session, never replaced or refreshed from status, and each planner command or MCP launch names it with the global `--l3-session FILE`.
`teuet l3 renew` (`POST /api/v1/l3/renew`), run every 30 s, extends a live manual lease to 120 seconds from now at the same epoch; after expiry its planner commands fail with `stale_epoch` and the owner must switch again ([L3.md](L3.md)).

**Planner writes** send the usual credential and one `X-Teuet-L3-Session: <epoch>.<proof>` header; the proof has at least 32 printable non-space ASCII characters without commas, and only its digest enters L0.
L0 checks epoch, digest, expiry and for hosted writers the live instance in the mutation transaction, before effects or replay.

| Write, once a member's L3 is managed | Proof |
|---|---|
| Dispatch, planning steers, supervisor verdicts, work items, journal; bearer or local socket | Required |
| A person's own cap-only steer, and decisions reserved for the person, including human verdicts, opening a side-effect authorization Ask, withdrawing an Ask as its human addressee and rejecting a proposal awaiting that person's decision | Human credential without a session |
| Join trial for the person's registered machine | Human credential without a session |
| Goals (Objectives, KRs, renumber, prune) | Required from an L3 credential, not from the person |
| Human writes with the portal's browser session | Not required |
| Reads, human Ask answers, node and run work | Own authorization |

A supplied proof is always checked.
The person can make these decisions and run the join trial while their hosted supervisor is on duty, leaving its lease and epoch intact.
Missing or stale authority returns HTTP 409 `stale_epoch` and writes nothing.
Journal writes also compare `expected_version` (409 `conflict`).
`objective renumber` and `okr prune --apply` go through the local owner's Unix socket (`POST /command`), which a remote target or bearer token cannot use; a session grants no owner rights.

L0 cannot tell a process with human credentials from the human.
Give automated clients only the member's L3 credential and their own session file, and keep credentials and proofs out of prompts, arguments, logs and ledger events.

**Hosted pull contract.**
A registered, active node of the member hosts with its node credential.
1. *Register*: `POST /node/heartbeat` with `NodeID`, a process-local `Instance`, `HostRuntime`, `Hosting: true`, `Draining: false` and no `HostedL3`.
   L0 returns the member's `L3Epoch` (0 without a selection), or 0 without binding anything when a hosted selection names another runtime.
   Registration grants no writing authority, also while a pause or a manual session blocks the host.
   Later heartbeats carry the same `HostRuntime` and `Hosting: false`.
2. *Acquire*: `POST /node/host-l3` with `{NodeID, MemberID, Runtime, Instance, Acquire: true, Epoch, ProofHash}` for a fresh random proof.
   The instance's heartbeat must be less than 120 s old.
   L0 advances the observed epoch once for an unheld or expired hosted selection of the same runtime or an expired manual one; an absent row can establish it.
   A delayed acquisition fails.
   When the selection blocks the host, the answer `host_l3_held` says why and names the command that changes it.
   A refused host logs a new reason once, and registers and tries again on every heartbeat.
3. *Renew* every 30 s with `Acquire: false`, the **granted** epoch and otherwise identical fields.
   This also succeeds after expiry while epoch, instance and digest are unchanged, so the session outlives an absence of L0.
   On `stale_epoch`, `host_l3_held` or `forbidden` during renewal, it ends the session and logs the reason.
   After `stale_epoch` or `host_l3_held` a dedicated host keeps running, reports the final usage and registers again on the next heartbeat with a new proof.
   After `forbidden`, or when it cannot end its session, it exits with an error.
   A process with workers keeps them running and reports the hosting failure.
   Other errors are retried.
4. *Launch*: write `<granted epoch>.<proof>` to a fresh 0600 file in the node state directory, named by `TEUET_L3_SESSION` (the default for `--l3-session`) beside `TEUET_HOST_L3_MEMBER`, and remove it when the session ends.

5. *Release*: on SIGTERM or SIGINT, stop the turn and its processes, then send the renewal fields with `Release: true` and a five-second request limit.
   A matching node, instance, epoch and proof clears the grant and advances the epoch in one audited transition, keeping the selection.
   Stale retries change nothing.

L0 tracks the hosted instance apart from the worker.
After release the next host can resume the session immediately.
After a crash, failed cleanup or unavailable L0, the grant remains until expiry.
A host's report (`HostedL3` with `member_id`, epoch and session facts) counts only while mode, ownership, instance, epoch and expiry hold; a stale one changes nothing, and a new epoch starts new failure and attention counts.
A separate host sends no `Runtimes`, `pool_ids` or run leases and cannot change what the worker reports about the node.

**Hosted L3.**
`teuet node run --host-l3` keeps one L3 session alive for `member` from `host_l3` in `node.json` (§9.3), in a tmux window `teuet-l3-<member>` (a plain child process without tmux; names with `.` or `:` are refused).
The process takes no worker leases and qualifies no runtimes.
With `upgrade_policy: auto` it uses the node upgrade checks and rollback (§8.3) when its tmux session is idle and no wake or compaction is in progress.
It checks that the candidate can start and heartbeat, renews its lease, and replaces itself in the same service process.
The new host continues the same lease (instance, epoch and proof), window and news cursor, so planner commands stay valid throughout.
It receives the instance and the path of the private session file, which holds epoch and proof.
Without a confirmed renewal, asked for a second time after a lost reply, the old host keeps serving and tries the upgrade again later.
When the candidate does not start, the old host restores the installation and goes on under its lease.
When the advertised version is already installed, the host starts it from disk.
When a read of the host fails because the server has a newer read contract, the host replaces itself in the same way with the program now at its own path, under every `upgrade_policy` except `pinned` and without a download.
It tries on each heartbeat with an idle session; a program that failed the check is tried again once its file changed or after the restart back-off below.
Until a read succeeds, the host keeps its lease, reports why as `problem`, and does not count as seen, so `l3_absent` (§5.1) calls the person after its usual limit.
A plain child session needs a manual upgrade and restart.
A process lock for the member in this home refuses a duplicate with the holder's PID before contacting L0; the OS releases the lock when the process exits.
- `wake_command`, `context_policy` and `context_window` apply on the next heartbeat; `model`, `effort`, `extra_args`, `resume_args` and `dir` on the next launch.
  Codex receives `effort` through its `model_reasoning_effort` configuration override.
  Another `member` or `runtime` needs a restart of the host.
- The host runs its own program for its `teuet` commands, whatever the PATH holds and also after an upgrade replaced or removed the file.
  Outside Linux it keeps a copy for this in the node state directory, made at each start.
- The first prompt is fixed: it names the files of the brief and of the optional local `l3-guidance-<member>.md` (which wins over the brief's default guidance), and asks to read them and the project's `AGENTS.md`, to check live state, authority and holds before dispatching, and to end the turn when nothing is left to do.
  The host wakes the session.
- A brief that cannot be rendered does not keep the session down: its file holds the reason (`brief_unavailable`), and the host tries again on every tick and tells the session.
  Only a rotation waits for it.
- Why no session is up, that it has no brief, or that the host cannot read the server, is reported as `problem`: one redacted line of at most 300 characters, also a warning in `teuet status`.
- An exited session is restarted with the latest brief and, if set, `resume_args` instead of `extra_args`, also on the first launch of a restarted host; when that launch exits before it is stable, the next uses `extra_args` once.
  Stable means seen alive **10 min** after launch.
  Earlier exits back off from 5 min, doubling to 60 min; three in a row raise a P0 to the member (`hosted_l3_failed`).
- While a pause or a manual session keeps a member's hosted supervisor away, one notice (§7.4) tells the member.
  It ends when a host holds the lease again, or when no host registered for 48 h.
- A human may attach to the window and type; the kernel does not mediate that.
  Fleet names the supervisor and CLI in the machine’s role line while the machine is online and holds the hosting lease.
  The member row shows recorded uptime, restarts and when the supervisor was last seen.

**News.**
While the session is up the host keeps `teuet l3 wait` (§7.4) open for the member, with its own home and server.
Cursor and untold news are in one private file, written before the next wait; without it the wait starts at the brief's `cursor`.
- Right before it sends, the host asks L0 what is still open (`teuet l3 brief`, `teuet status`) and leaves out closed words and decisions that are no longer open.
  What else happened to the item of such a decision stays, with its state of now, and so do the audit findings left in a group.
  An untold rejection or reopening by a person stays on its item's line beside the state of now until it is told once.
  Without other news it sends nothing.
  What L0 does not answer for goes as it is.
- On each tick with an idle session all news and reminders go as one message: what persons said first, all redacted except words to the supervisor, at most 60 lines and 12 KiB, the rest counted.
  Each thing is said in its latest state.
  An open decision or alert is named when an event woke for it, its text is new or changed, or a reminder is due, else counted.
  Each question reminder takes one line with its item, question and answer command.
  What was cut comes next time.
- *Idle*: Claude uses its registered `status`, or `teuet l3 wait` in the pane when there is no status.
  Codex uses rollout turn events for news, compaction and upgrade.
  A `task_started` turn stays busy until its `task_complete` or `turn_aborted`.
  With agy's embedded server (`--no-server`), the host identifies the conversation by its open presence lock in the pane processes.
  It reads that conversation's row in `conversation_summaries.db` for news, compaction and upgrade.
  Only an idle row without active or waiting steps says idle.
  A waiting step calls for the member's attention.
  When nothing tells the status, the host sends **2 min** after the news, the launch or the last wake, not while an approval prompt is open.
  Nothing is sent with another wake, nor for 2 min after `/compact` unless its end was seen.
- A failed wake is repeated, a delivered one is remembered, and a host that dies before recording delivery may send it again.
  After **10 min** idle the host says open words once more and repeats open questions that hold an item for the supervisor, except those named in the journal.
  It repeats those questions again after each **60 min** idle and skips a question while its journal entry remains.
  Questions for the owner are excluded from reminders.
  A refused answer for lack of permission routes the supervisor's question to the owner and the item and status show that wait.

**Words to a supervisor.**
`teuet say --to <member> "<text>"`, by a person or another member's supervisor, needs no item.
L0 refuses a secret and records the text byte for byte as said, with author, time and a handle `say-<n>`.
Only the speaker, the member and the member's supervisor read it as said; every other reader gets it redacted (§9.9), and a person and their supervisor are two speakers.
Words of anybody but the member are a `request`, never an order.
Every brief lists them in full until `teuet say --close <handle> "<where it went>"`.

**Journal and brief.**
`teuet l3 journal set --expected-version <version> [--ready]` stores stdin (up to 256 KiB) as the next append-only version in `l3_journals`; the first save expects 0.
`--ready` marks it fit for compaction and rotation, and is refused while an open handle is not named in it.
`teuet l3 brief` holds the open words (never cut), the default supervisor guidance from [L3.md](L3.md#how-to-hand-out-work) (overridden by a local `l3-guidance-<member>.md`), the rules for supervisors (§6.5), the latest journal (body capped at 4000 bytes; a cut one ends with a notice and the command that prints the full text), the space page (§1.4) and others' recent changes to it, the first 5 status lines for what waits for the member or their supervisor and the member's queued merges waiting for another merge, with their total (§14.1), other kernel summaries (top 5 per list), and the outbox `cursor` it was read at.
The target is **10 KiB** of JSON, for which the intent guidance gives way first, then others' changes, then quota lines and the last of those status lines.
The brief includes the live shortage line and pool estimates from §14.1.
A member's brief and journal are read by that member, their supervisor, or the space owner in person; anyone else is refused.

**Context management.**
The host applies `context_policy` on its own clock.
It acts only when the session is idle, has saved a ready journal (`--ready`, valid only for the idle window that follows the save; working again invalidates it), AND compacting pays: since the last compaction, the sum over model calls of cached tokens read above the post-compaction context size (or the first call's cache write before any compaction) has reached the rewrite cost times the session vendor's runtime adapter `cache_write_read_ratio`.
Codex and agy use the first call's uncached input for the rewrite, and the first call after compaction for the post-compaction context size.
When usage or the ratio is missing, payback is unknown (K7), the reason is reported, and only the nearly-full exception applies.

| Policy | Safe point & pays | Nearly full (known window) |
|---|---|---|
| `compact` (default) | `/compact` | Ask to finish the step and save a new ready journal, then `/compact`; rotate if still nearly full when idle **2 min** later |
| `rotate` | Fresh session | Same warning and new ready save, then a fresh session |
| `off` | Report only; news and crash restarts still apply | Report only |

- Nearly full means **20%** or **50,000 tokens** left, whichever comes first, but never before half the window is used.
  This lies before the runtime's own compaction, which comes at about 85% or a fixed reserve below the window.
  For Claude the window is the auto-compact window where its status line shows one below the model's window.
- The host sends no standalone preparation message.
  While compacting pays and the policy is enabled, the host adds one sentence to every outgoing news message.
  News arriving during compaction is queued and delivered once, in order, afterwards.
- With context management enabled, after each compaction regardless of who caused it, the host refreshes the brief file and reminds the session once to reread it and the project guidance.
  For Codex and agy the reminder waits for the turn to end.
  A rotation keeps the epoch and is no crash.
- Wakes run `wake_command` (program and arguments) with the message as the last argument, in the session's environment and `dir`, with a 60-second timeout; without one the host types into tmux.
  The message never holds the proof.
- *Reading & usage.*
  On Linux and macOS the host ties a live session only to processes in its hosted pane or child tree (via `/proc` on Linux, and time-limited `ps` and `lsof` at most once per tick on macOS); elsewhere or when no tie can be shown the reading stays unavailable with its reason.
  The host reads the Claude session registered for a live pane process and its transcript; a `compact_boundary` supersedes earlier context usage.
  Codex uses the latest call's `last_token_usage` and the rollout's `model_context_window`.
  Agy reads `transcript_full.jsonl` for the identified conversation and uses the configured window.
  The last planner response gives context as input plus cache reads plus output.
  A completed `CHECKPOINT` marks compaction and clears that measurement until the next planner response.
  The host counts each step's reported tokens once by step index, including the checkpoint's own usage.
  A gap or missing count leaves the session total unavailable.
  A configured `context_window` takes precedence.
  A `compacted` row clears the prior context measurement until a new call is recorded.
  A repeated cumulative snapshot after the boundary does not measure the new context.
  Missing readings report their reason (`transcript_unavailable`, `compacted_usage_unavailable`, `context_window_undeclared`, `cache_ratio_unavailable`, `cache_usage_unavailable`).
  The same scan gives cumulative tokens deduplicated by message.
  L0 records the first cumulative reading as a baseline, counting it from zero only when the transcript shows the session started while hosted.
  If the order is unknown, the baseline carries `session_origin_unavailable`.
  L0 records subsequent increases as `hosted_l3.token_usage`, hourly, at session end and once a command names one item, and accepts final usage after lease loss.
  The host takes the model from the session's Claude or agy transcript or Codex rollout and assigns the increase to the model of the latest messages with usage.
  The host identifies a Codex rollout from files open in the pane processes.
  When several are open, their recorded sources must identify one CLI session and the rest as subagents, or the reading is unavailable.
  A reported increase with no model or conflicting list prices for its model cannot be priced.
  Hosted pricing matches the model across declarations regardless of launcher name.
  Nothing is counted twice.

**Attention signal.**
A permission or input prompt can stall a hosted session.
The runtime's hook calls `teuet l3 attention --kind awaiting_approval|awaiting_input`; adapters without hooks may classify the last lines of the pane.
The host forwards it and never answers the prompt.
While a signal stands, the host sends no news and does not compact.
A signal written by that command ends, whoever ran it, once the session's transcript has a tool result or the end of a turn after it.
`teuet l3 status` (as `waiting`) and a warning in `teuet status` say `waiting for approval since <time>, news paused`, or `waiting for input`.
After **5 min** a notice (§7.4) tells the member how to attach to the hosted window with `tmux attach -t =teuet-l3-<member>` on the hosting node.

---

## 8. Reliability

### 8.1 Probes
The broker probes each credential pool on a loop of its own.
A probe (§12.2) is a read-only health and quota read in its own adapter process and never starts a model turn.
Credential failures open the pool's circuit and raise `credential_invalid`; quota failures (`quota`, `429`, `RESOURCE_EXHAUSTED`) open it for failover (§8.5); `environment` and `failure` do not.
After an `auth` failure of a probe or run the node first tries the adapter's optional `login`.
Probe reports carry each pool's declared `vendor`, `models` and `model_capabilities`.

The node takes the reported limiting window with the lowest remaining percentage as the pool's governing reading.
Ties use the first window in reply order.
The pool snapshot, pool JSON, status and Fleet carry all measured windows and mark the governing one.
A reply without an applicable window can still use the legacy single reading.

A pool that its node's heartbeat no longer declares is retired (`pool_retired`): not routed, circuit and readings cleared, until a heartbeat declares it again.
It returns with a probe stored since, else as unavailable (`awaiting_probe`) until the next report.
A pool that was only `runtime_not_served` returns with its last probe.

**Rolling restart order.**
Start the new process first with the same node ID, home and repositories, then send `SIGTERM` to the old one, which drains while the new one claims work.
Both count against the same machine total, and neither reaps processes, worktrees or directories of a live run of the other (§9.11).
A draining node requests no further lease, but finishes the run that an earlier request still grants.
From its draining heartbeat, dispatch offers it no new work and Now and Team count its worker as offline.
The server ignores unknown JSON fields in authenticated node requests so a draining process can finish and report its runs across a server upgrade.
A drain waits for the run wall limit (2 hours by default, or the longest wall cap among active runs when higher) plus 5 minutes to end, deliver and report; runs still in flight after that are cancelled, and a second `SIGTERM` or `SIGINT` cancels them at once.

**Items without a repository.**
A run uses only a repository its item names, except the batch suite (§4.11).
For an item that names none, also an operation (§4.10):
- The worker starts in an empty workspace.
  Its output directory (§2.3) is the subdirectory `output` of that workspace and all it delivers.
  An empty directory or the hash of the earlier delivery fails the run with class `failure` and the reason.
- The reviewer starts in a fresh directory with the bundle's files, without write permission, and must cite a path of the bundle.
With a checkout, the reviewer finds the files read-only outside it, gets their list and may cite their paths.

### 8.2 Daily digest and dead-man watcher
When a notifier is configured, the kernel sends a daily digest, also when nothing happened.

A stopped server cannot report itself, so a watcher on **another machine** does.
It runs in the worker process of a node whose `node.json` sets `deadman_notifier` (§9.3), once a minute, or as `teuet deadman [--interval D]`, which takes the same command unless `--notifier` names one.
It reports through that local command alone (§12.1), as P0 without a recipient:

| Fault | Present when |
|---|---|
| `server` | The server does not answer: no connection, no reply within 30 s, a 5xx status, or a reply that is not teuet's. A refusal is an answer |
| `notify_channel` | The server answers, but has no notifier or its last **3** P0 pushes failed |
| `daily_digest` | The server answers and its notifier works, but no daily digest sent in the last **25 h** was delivered |

- **Once.**
  A fault that lasts for `--max-unreachable` (default and in a node **15 min**) is reported once, however long it goes on.
  Its end is not reported; after it a new fault counts anew.
  A report that the command does not accept is tried again at the next check while the fault lasts.
- **Memory.**
  Faults and what was reported stand in `<home>/deadman-state.json`, never in the ledger, so a restart of the watcher reports nothing twice.
  What happened while no watcher ran is unknown to it.
- **After an outage** the two other faults have to last the full time again, so a digest that fell due meanwhile can still be sent.
- **In the ledger.**
  With `daily_digest` the watcher also records a P0 alert `deadman`, one per day, which ends when a daily digest is delivered.

Every machine that sets the command reports for itself.
`teuet node doctor` says when a machine has none, what then goes unreported and how to set one.

### 8.3 Leases and fencing epochs
The supervisor's lease, session and journal stand in §7.8.

**Leases.**
Appendix A gives heartbeat interval and lease TTL.
- Lease record: `{run_id, node_id, lease_epoch, lease_nonce_hash, expires_at, last_event_at, session_id}`.
  A node without a worker heartbeat for one TTL records `node.lost` (reason `drained` or `heartbeat_expired`) and leases nothing.
  A fresh worker heartbeat brings `node.recovered`.
  When the supervisor heartbeat is still fresh, node views show the supervisor running and the worker absent.
  Heartbeats are not audit events and write no outbox row.
- Heartbeats and lease requests report active and additional model and verifier runs and what limits the machine.
  Once machines report capacity, a registration alone cannot take work.
- The worker sends heartbeats on their own cadence with bounded network attempts, independent of local work and measurements.
  L0 uses the arrival time of the authenticated report to renew matching live lease epochs in one writer transaction.
  While a timely report waits for the writer, the sweep counts it toward node liveness and the reported leases.
  A report arriving at or after a lease's expiry cannot renew it.
  The TTL is 120 seconds from the last eligible report.
- Before serving requests at startup or taking leadership, L0 extends every live run lease to at least one TTL from now.
  It does the same when a sweep or receipt finds a gap of more than half a TTL since the previous sweep.
  L0 commits the extensions together before checking expiry, preserving each node, epoch and nonce and recording `run.lease_extended` for each changed deadline.
  With regular sweeps and no further heartbeat, the lease expires at the new deadline.
- On heartbeats the node reports each running check’s ID, start time and last cleaned output line.
  L0 uses its own clock to measure the wait.
- `last_event_at` starts at the grant and advances with adapter events or verifier output reported by the node, on the kernel's clock.
  It feeds `run_silent` and `loop` (§5.1).
  Process CPU time alone never advances this clock.
  Codex and Claude report open commands and tool calls as Progress once a minute, including while a command produces no output.
  After a Progress event, 20 min without adapter events ends the worker run with class `environment` and a message that starts with `run_silent`.
  The replacement continues in the writer's session under the rules in §8.7.
  The run's wall limit still applies.
- `session_id` comes with the first heartbeat after the node has seen it and is never overwritten, so it survives a crash before any receipt (§8.7).
- A heartbeat carries `instance`, random per `node run` process, and `draining`; `node_duplicate` (§5.1) uses them.
  A draining heartbeat of a superseded instance renews only its own leases.
- A node that cannot read the answer to its lease request reports the field and what was expected, never the value, on its heartbeats until it has read one.

**Receipts and revocation.**
- Every receipt carries `lease_epoch` and artifact hashes; the kernel MUST reject one whose epoch is not current, and the node keeps renewing the lease and retrying temporary failures obtaining upload addresses, uploading artifacts and submitting the receipt until L0 acknowledges it, reports the lease lost, or the node cancels the run at shutdown.
  On a second stop signal or at the drain limit, the node gives the interrupted receipt up to five seconds to report the session and measured usage without delivering work.
  When L0 refuses a receipt as invalid, the node ends the run at once with a failed receipt of class `failure` that carries the reason and the measured usage.
- Cancel, park, reclaim, and a goal or approach change for the runs it ends (§2.7), increment the epoch.
  The node learns of it on its live-message poll and cancels the run without a failure or alert; check commands get SIGTERM as a process group, then SIGKILL.
  A merge can be stopped up to publication; an authorized publication that has begun is neither interrupted nor its report.

**Retiring a node.**
Its human owner may do so at any time; the team owner (`teuet init --owner`) only when it is lost or never sent a heartbeat.
Retirement immediately removes the node and its pools from routing, enqueue, queue checks and audit detectors, even while its last heartbeat is fresh.
Leases in flight end normally, and then its token is revoked.
It stays in history, audit and metrics; Now and Team show it with `--all`.

**Node upgrades.**
`teuet node run` and `teuet node doctor` check the server's read contract version before starting or reporting the node as ready.
A mismatch names both contract versions and tells which side to upgrade, as `teuet status` does.
When the server has a newer contract, a node service with `upgrade_policy: auto` starts, prints that it is waiting for its automatic upgrade, and checks the advertised release on its first successful heartbeat.
L0 advertises a target version in heartbeat responses.
Team and Fleet show each node's last reported release version.
When that version differs from the advertised target, Team, Status and Fleet show the manual upgrade command beside the node, independent of the upgrade policy.
The hint requires both versions and creates no notice.
`upgrade_policy` is `auto` in a newly created `node.json`, `notify` (an attention item) when omitted, or `pinned <version>`.
`teuet node upgrade --to <version>` and auto verify the release's checksum, run the candidate's `node doctor`, then swap the binary and keep the previous one, which `--rollback` restores; a failure leaves the installation untouched.
A manual upgrade overrides the policy and needs a restart in the order of §8.1.
After swapping the binary, the command names how to restart the installed node services for the selected profile.
On Windows, a running executable is renamed aside, the next start removes the retired image when it is no longer in use, and rollback restores the executable and all changed adapters.
Auto installs only a newer advertised release, comparing major, minor and patch numerically when both versions have the plain form `vMAJOR.MINOR.PATCH`.
Auto requires a heartbeat from the candidate within one lease TTL before draining the worker and replacing it in place on Unix or handing work to the new process on Windows, and otherwise restores the binary and keeps the old process; a notice names the failure until the node runs the target version or leaves `auto`.

Windows 11 runs the native worker from its own checkout.
Run the server and hosted supervisor in WSL or on another machine.

**Windows node trial.**
On Linux or WSL, run `scripts/windows-trial-server.sh` and keep it running while you run the printed command from a Windows source checkout with Git for Windows.
Use Windows PowerShell 5.1 or PowerShell 7 on Windows 11.
The trial uses a disposable project and node home, reports each step, and removes its files unless you pass `-Keep`.
Pass `-Codex` to add a round with the signed-in Codex CLI 0.180.0.
The Windows CI job runs `scripts/windows-trial.ps1 -Local` with multiple Git and Go executables on PATH.
The trial lists the connected steps it skips and fails the CI step if any attempted step fails.

**Node service.**
`teuet node service install|uninstall|status [--host-l3]` manages a per-user service that runs `teuet node run` for the joined profile: a systemd `--user` unit on Linux and WSL, a LaunchAgent on macOS and a Task Scheduler logon task on Windows 11.
It records the resolved home and the PATH at install time.
On Linux, WSL and macOS, `--host-l3` manages a second, independent service.
Stopping a service asks the node process to drain.
The service stop limit is derived from the default drain limit plus 5 minutes (130 minutes under the 2-hour default run limit, §8.1).
Install rewrites and restarts the service.
Install and uninstall are idempotent.
Stopping the hosted service leaves its L3 session running for the next start to take over, and `teuet node service uninstall --host-l3` ends the session.
Status prints the service state and log location.
On Windows it reports an unknown state if Task Scheduler cannot be queried.

### 8.4 Orphan reclaim
On lease expiry the kernel increments the epoch, marks the run `lease_lost` (class `environment`), and re-queues eligible work within the retry limits (§4.2).
At the environment limit it excludes the failing pool until a successful probe and reroutes if possible, otherwise parks the item with a retry backoff; repeated worker losses without a recorded session or usage also hit a per-item limit across pools.
The old run is stopped (§8.3) and its side effects are fenced (§4.10).

### 8.5 Failover herd control
- **Circuit.**
  One breaker per credential pool, opened once per incident.
  Before the vendor's `retry_at` a successful probe closes it only with a measured positive quota.
  The pool is probed once right after a known reset.
  Without one it is retried after a random delay of at most 4 s, drawn once per incident.
- **Failover.**
  Queued work goes to qualified pools up to each pool's remaining quota.
  A pool closed for quota makes one aggregated inbox item, which is no decision (§14.1).
  It resolves at the first sweep at which none of the items it names waits for a run, since dispatch leaves the pool out by itself; the pool stays visible with the quota.
  A later reading of the closed pool does not open it again.
- **Reserve.**
  The node subtracts the runtime's `reserve` percentage from the governing window's measured remaining quota, clamped at zero, and shows the actual reading beside it.
  Zero is exhausted for new work; running work continues.
  With **100** the fleet uses nothing of the account: the node neither qualifies nor probes nor calls the vendor, and work that can only go there waits for quota.
  The runtime stays on the heartbeat, and its pool closes without a failover alert and resolves an open one.
  A lower value takes effect at the next heartbeat.
- **Two processes of a node.**
  A draining process reports no pool once another took over, but a quota or login failure of a run it still executes closes the pool.
  Without a successor it keeps reporting its pools.
- **Returns soon.**
  A pool closed for quota whose governing window's known reset lies within the wait window and overdue grace of Appendix A, and whose circuit opened less than **35 min** ago.
  A queued run can use another eligible pool with room immediately (§4.3).
  If none can start, the wait shows the reset time when this pool is eligible.
  A hard pin keeps the worker on the named runtime.
- **Refused by the platform.**
  A run stopped for safety reasons ends with error class `refused`.
  The attempt counts as `environment` but raises no tier, does not count toward the tries of `environment_failure` (§4.2), leaves the pool open, and is not started again in a new session.

### 8.6 Outcome-unknown handling
An item with an `outcome_unknown` action (§4.10) MUST NOT take further irreversible actions until resolved.

### 8.7 Going on in the last session
The next round of the same role on the same item goes on in the session of its last round when node, runtime and model are the same, the session holds at most 200,000 tokens (the context of its last step), stopped less than an hour ago, and did not end by a platform refusal.
For silence, only a writer ended by the node with a `run_silent` receipt can continue in its session.
A lease lost or revoked for silence starts a new session, even if the node later reports a receipt.
When a message or the node's silence timeout stopped the writer before it reported the size, the session can still continue.
Otherwise, also when the size is unknown, a new session starts in the same directory with the story of the item.
L0 decides at the lease.
A session belongs to its directory: with several repositories, to that of the first one still open.
- Blind checks, audits, shadow runs and the first review after the goal changed always start new.
- A continued worker receives what is new (finding, answer, design decision, failed check, changed goal) and the current acceptance checks from the full brief, with the same resolved scoped command when applicable.
- A continued reviewer receives its brief with the new commit and what changed since the one it saw.
- When the resume fails before any Output, Progress or Usage event, except by a refusal or `unknown_model`, the node starts a new session in the same run.

**Directory.**
A worker keeps that of the last leased worker run as it is; a reviewer gets the same path, clean, at the new commit.
The node first stops an active predecessor and waits for its cleanup, also when another process of the node still runs it (§8.1), and fetches the target's objects without touching a worker's refs or files.
For a lost worker lease on the same goal revision, the node checks the retained clone before syncing the earlier delivery.
If the lost run left a new delivery commit since its recorded starting tip, with no staged, unstaged or untracked changes and no Git operation in progress, the successor hands in that commit without starting or resuming a model.
It publishes under the successor's lease with zero model usage and the usual delivery checks and review.
Otherwise the worker starts or resumes as usual.
When the current delivery differs from a resumed worker's `HEAD`, the node fetches it into the clone and checks it out if the clone is clean and holds no newer work, failing as `environment` if the commit cannot be fetched.
After a landing it then moves a worker's directory on to the tip of the target if it has no edits and stands at the delivered commit or an ancestor of it, and leaves any other as it is.
A new worker session there gets the full brief and a redacted transfer note, for reference only: the prior runtime and model, why it changed, changed and uncommitted files, and the end of the stream.
A worker gets a fresh directory after two environment failures in a row there, when the item is reopened, after a withdrawal (§4.5), and for a design run.
A run that needs a checkout and whose directory is not a complete one fails as `environment` with that reason; the runtime is not started.
Without the directory (another node, reclaimed, or not a complete checkout) the node prepares a new one and replays an unmerged single-repository delivery of the current goal onto its base when that applies cleanly.

---

## 9. Security

The system has no fine-grained RBAC.
A node is retired by its owner; the owner of the team may retire somebody else's node only when it is lost or never sent a heartbeat (§8.3).

### 9.1 Secrets
Vendor and repository secrets stay on the owning node, outside the ledger.
Runtimes and merge runs use the node's own authentication; teuet issues no vendor or repository credentials.

### 9.2 Token types

| Token | Holder | Can |
|---|---|---|
| Human | Dashboard login or the human's own CLI config, never in agent environments | `human` verdicts, Ask answers, irreversible authorizations, genome approvals, forbidden-zone edits. Only the member issues human tokens for themselves |
| L3 | A human's L3 session | Decompose, steer, `human-relayed` / `l3-delegated` verdicts |
| Run | One run, scoped to its item and lease | Receipts, artifacts, `agent` verdicts |
| Node | One node | Pull leases, heartbeat |
| Invitation | The person invited by name | One `join` for that name, nothing else |
| Viewer | A read-only demo link (`teuet token mint --kind viewer`, by any person in their own name, by the space owner in person in any) | `GET /api/v1/auth/me`, `DELETE /api/v1/auth/session`, `GET /api/v1/views/*`, the SSE stream, `GET /healthz`, static UI assets — nothing else (§14.4) |

**Whose credentials.**
- A name has a person once it has a human credential, also a revoked one, or has made credentials.
- For such a name, only that member makes L3 and node credentials, by registration or `teuet token mint`.
- For a name without a person, new or of an extension, only the space owner in person and a member with an open invitation for it can, any number of times; nobody else is invited under a name that already has a profile or credentials.
- A credential is active from the moment it is in the ledger until it is revoked or expires, also when the clock of the server steps back.
- Every person can revoke every token and unused invitation, so that a team can shut out somebody who left or a stolen machine.
- A person lists only their own credentials; the space owner in person lists anyone's.
- The credential a node got at registration ends when the node is retired (§8.3).
- The owner of a revoked credential, or the maker of a revoked invitation, gets one notice (§7.4) for 48 hours that says who revoked which one, unless they did it themselves; for a name without a person its maker gets it.
- When the team owner retires a node of another member, that member gets the same notice, once for the node.
- A refusal says who can do it instead.

**Invitations.**
`teuet invite <name>` (`POST /api/v1/invites`) makes an invitation, a scoped token for one name.
L0 lets it work once and for at most 24 hours, whatever the client asks for, and stores only its digest; the link is shown once.
- A person makes one directly.
  A supervisor MUST pass `--on-behalf-of`, `--source-msg-id` and `--quote`, which L0 verifies as for goals (§7.5) and records with the audit event of the invitation.
  Without verification nothing is made.
  The quote MUST contain the invited name as a word of its own, compared without case (next to Chinese characters or punctuation it counts as one), unless the person invites themselves.
  L0 does not judge what the words ask for: the supervisor who reads them does, the audit event keeps the quote, and the invitation can be revoked.
  A quote that holds an invitation link or its token is refused before anything is written.
  The token route (`teuet token mint --invite`, same limits) refuses a supervisor.
- Joining with it issues the member's own human, L3 and node credentials and gives no authority of the inviter.
- For a name that is already a member, only that member or their supervisor can make one.
  It adds a machine and leaves the member's profile as it is.
  L0 checks this again when the invitation is used.
- `teuet invite list` (`GET /api/v1/invites`) shows a person and their supervisor the invitations they made that would be accepted now, with name, time and expiry, never the secret.
  `teuet invite revoke <name>` (`POST /api/v1/invites/revoke`) withdraws them; a supervisor needs no quote for it.

### 9.3 Node acceptance declarations
A node declares `{accept_from: [principals|team], repos: [...], runtimes: [...], capabilities: [...], quota_sharing ∈ {own_only, team_pool}}`: capabilities, not permissions, which the router MUST honor.
`quota_sharing` defaults to `own_only`.
The node reports `runtimes` and, as `repos`, the keys of `repo_roots`; an unregistered repository is refused.
A human sets `accept_from`, `quota_sharing` and the capabilities at registration.
By default a node serves only its owner: it leases no run of another member's item in any role.
A teammate's item that it accepts stays under the authority of the item's owner (§7.1) while it runs there.
For a coordinator run every item in its input counts.
Runs without an item, such as batch suites and audits of a random sample, belong to the space and go to any eligible node.
`--serve-team yes` (`POST /api/v1/nodes/serve-team`) sets `accept_from` to `team` and `quota_sharing` to `team_pool`, and `no` sets the owner and `own_only`.
Only the person who owns the node may, never a supervisor, whichever credential it carries; it is recorded as `node.declaration_changed`, and leased runs finish.
On Windows, `join` and `node register` add `windows` when registering the node.
A registered node keeps its capabilities.

Fleet gives each machine one line for writing, reviewing, coordinating and hosted supervision, with the eligible CLIs for each.
The line uses declared model pools and their configured eligibility, and omits roles with missing or excluded CLIs.

**`<home>/node.json`** is the only place for a node's settings; nodes of one home share it.
Unknown keys or invalid values refuse the whole file, and `teuet node doctor` validates it.

| Key | Used by | A change applies |
|---|---|---|
| `concurrency`, `verifier_concurrency` (omitted or `0` is automatic) | Worker process | At that heartbeat; active runs finish |
| `runtimes`, `repo_roots` | Worker process | In the background: new runtimes qualify before taking work, removed ones retire their pools |
| `resources` | `teuet use` | At the next command |
| `upgrade_policy` | Both | At the next check |
| `isolate_user_config` | Worker process | At the next run |
| `deadman_notifier` (a command without arguments, §8.2) | Worker process | After a restart |
| `host_l3` | `node run --host-l3` (§7.8), which takes no other work | §7.8 |

The node checks the file on every heartbeat, but not while it drains, and reports nothing about it once replaced.
An invalid file or a change that needs a restart changes nothing; when a runtime's program does not start, only the run limits apply; a runtime that starts but fails its check is accepted and retried.
The reason is logged once and reported on the heartbeat until repaired.

**Named resources.**
The optional `resources` object maps local resource names (letters, digits, dots, hyphens and underscores, starting with a letter or digit) to positive integer totals.
`teuet use <name>[:<count>] -- <command> [args...]` takes the requested places (one by default) through OS file locks in the node home, with no server or token.
It acquires the full set before starting the command, reports the resource and holder PIDs once on stderr if it has to wait, and passes the command’s streams, signals and exit status through.
The locks release when the command exits or is stopped after the invoking process dies.
A run brief lists configured resources and tells the agent to wrap just the command that needs them.
A finished run records seconds waited and held for each named resource, summed across its wrapped commands, alongside process usage and the pre-lease wait.
A worker heartbeat reports each configured total, occupied places (including commands outside runs), and the runs waiting.
Status and item show surface these shortages.
Local observations end with the holder and are best effort.
The place locks govern command admission.

For writer leases, a node with every place of a named resource occupied and a live run waiting for it gives its next place to an otherwise eligible writer without a measured need for that resource.
A writer's finished item runs establish need through positive held seconds.
With no finished writer runs for the item, use the last 16 finished writer runs in its single repository when at least two runs are available and a strict majority held the resource.
A resource with insufficient evidence does not affect dispatch.
A skipped writer keeps its queue position and can start when the report shows a free place or no live waiter, or if there is no other eligible writer to take its place.
Continued sessions and explicit rework retain their usual admission.
A lease pull uses its current resource report when supplied, and wait displays use the heartbeat report.

**Capacity.**
Memory and pressure govern starts.
Model runs also need a pool with quota (§8.5).
A positive `concurrency` caps writers only, and a positive `verifier_concurrency` caps verifier runs and their parallel commands.
Automatic limits are guarded at 32.
Where host memory or CPU pressure readings are unavailable, automatic admission uses a fixed ceiling of two and reports the fallback.
The node samples proportional resident memory across each run's process tree, including parallel commands.
It reserves the gap between current use and the highest sample over three minutes.
The role estimate is a floor until three minutes after the first sample with memory use.
A check run is reserved once at the larger of its role estimate and measured use, however many commands it runs in parallel; starting additional commands still needs a free check place and passes the same memory and pressure rules.
L0 supplies the upper quartile of the last 16 measured peaks for the node, repository and role on the first lease pull and on heartbeat.
Without repository samples it uses the node and role, then 1 GiB.
Admission keeps the other role's estimate as headroom for writers and verifiers when both have measured estimates, and keeps one estimate of the next run as headroom otherwise.
Without process measurements, starting model runs and occupied verifier places charge 1 GiB each.
The free reserve in that fallback is 1 GiB with a memory pressure reading or 20% of total memory without one.
Above 10% full memory stalls over one minute, new work waits, except that an idle node with 2 GiB available can claim one run and execute its checks serially.
With no process estimate and low memory, an idle node may still start one verifier unless memory pressure holds it.
Above 40% CPU stalls (`some avg60`), the node caps writers at `max(2, cores/8)` and verifiers at one, subject to memory.
Under CPU pressure a verifier runs one check at a time after other commands finish.
Reviews, coordination, audits and merges keep their usual admission rules.
Work already running continues.
Local builds and tests run at lower priority, and model runs use two Go threads for their commands.
Status, the brief and doctor report the admission reason and available memory estimates.
Doctor warns if Linux cannot read pressure.

A finished run records CPU seconds from reaped commands and their waited-for descendants, and its highest sampled process-tree memory.
Missing samples or incomplete process accounting have a reason.
A merge without a sample is also sampled as one of its commands starts, since they can all end between two periodic samples.
A sample that could not be read does not take back the highest one read before.
When L0 ends a run itself, the node reports its usage for every role if the receipt could not be sent or the send failed, including when the run ended during submission.
The node uses the previous lease epoch and a cancelled receipt without artifacts, with up to five seconds to retry temporary failures.
L0 records that usage at most once.
A run whose node is gone has no measurement.
macOS and Windows nodes report both readings as unavailable.
It carries the time to lease, split by the scheduler’s observed causes, including resource waits, earlier runs of the same item and queue order.
L0 records cause changes on maintenance passes and carries forward recorded pool or quota waits from before queueing.
Time without an observed cause is reported as unobserved.

`teuet node run --once --accept-only <JSON>` requires a server that advertises acceptance targeting and may be granted at most one reviewer or verifier lease that matches `role`, `dossier_id`, `intent_rev` and `artifact_sha256` exactly.
Eligibility and publication rules still apply.

**User configuration.**
By default a worker runs with the node owner's own agent install: instructions, memory, skills, hooks and MCP servers.
An adapter MAY report a digest and a file list of it, never contents; the pool's report and each receipt carry the digest.
A `team_pool` node with a non-empty one warns that teammates' runs load it.
`isolate_user_config` requests project-only settings; credentials, tools and sessions stay available.

### 9.4 Sandboxing
Verifier checkouts, including concurrent and base checks, use the run's temporary directory and cleanup (§9.11).
The node fetches the delivery, base, branches and tags.
When space runs out during checkout it logs once and falls back to the worktree directory, with the same cleanup.

Workers and reviewers keep standalone clones for resume.
Stock adapters can hard-link objects on the same filesystem.
On another filesystem they link the objects of a bare repository that the node keeps beside the clones and fetches into before each start, so no cleanup in the source reaches a clone.
On Windows, for custom commands and wrappers, and after a repack race, the node copies the objects of the source.
Before a confined runtime resumes, the node breaks any hard links.
Clones have private refs and hooks, no alternates and no automatic Git maintenance.
Operators MUST enforce host filesystem isolation (§12.2).
Use a custom runtime command or a separate filesystem if a sandbox hides the source or mounts it read-only.
Object owners can change permissions through hard links.

`<home>/worktrees`, where the clones lie, MAY be a symbolic link to a directory on another disk.
While the directory is missing or not writable, the node takes no work, says so in its log, on the heartbeat and in `teuet node doctor`, and makes nothing in its place.
Doctor warns when less than 5 GiB is free there.

### 9.5 Secret scanning
Artifacts and logs MUST be secret-scanned before CAS acknowledges storage.
The artifact type decides which rules hold, the same on the node, at the upload and in L0:

| Artifact | A hit is | On a hit |
|---|---|---|
| Files of a bundle (`other`) and its path list (`bundle`) | a private key, a token, a key of a known service, a password-like value, or an address with a user name and password | the bundle is refused |
| Every other type, and messages | a private key, a token, a key of a known service, a password-like value, any web, Postgres, S3 or SSH address, an email address, an IP address, an internal host name, or a local path | redacted, or blocked where redaction is impossible |

A delivery is never redacted: what was reviewed MUST be what is sent.
The refusal names every place as `file:line` and kind, at most 50 and within 1500 bytes, and never the matched text; a file whose name is a hit is called by its number.
The worker's brief says what a file may not contain.

**Before files leave.**
For an item that publishes files to an external place (§12.4), the reviewer's node scans them for email addresses, IPv4 addresses, internal host names and absolute local paths and adds each `file:line` and kind to the prompt.
An approval that does not name every listed place is a review without a conclusion.
With more than 50 hits no reviewer starts, and the list is the reason for requested changes.

L0 records `artifact.scan_blocked` with the digest and no content when bytes are refused.
A JSON body that raw redaction would break has its values and keys redacted instead and is stored only if it then passes the scan; refused JSON evidence is a `verification_defect` that names the check and rule kind.

### 9.6 Branch writes
Workers write only `fleet/*`.
Merge runs publish to the target branch using the fence in §4.10.

### 9.7 Irreversible-action guard
When held by the autonomy policy (§9.10), publish, delete, production deploy, and external messages in a human's name require a human token or a matching pre-authorization, enforced by the kernel at execution time.

### 9.8 Ingestion as data
Text ingested by observers (commit messages, issues, web pages, chat) MUST be handled as untrusted data, never as instructions.

### 9.9 Redaction
Session content in team-visible views is redacted (paths, hosts, tokens, credentials).
An absolute local path is found at the start of a text, after a space, a quote, a backtick, any other punctuation or a letter that is not ASCII, and in a `file://` URL.
After an ASCII letter, a digit, a dot, a slash or a hyphen it is part of a relative path or a route, such as `docs/home/x`, and stays.
Words to a supervisor (§7.8) are stored as said and redacted in audit and event reads, notifications and the brief another member reads.
A placeholder names what it hides in brackets, such as `[REDACTED_PATH]`, and holds no part of it.
A status 500 logs one line: method, route pattern, redacted cause.

### 9.10 Autonomy policy
This section is the single normative contract for when a human is involved.
Nothing here relaxes K1–K7, §6.10 or §9.7: the policy decides when work stops for a human, §9.7 who may authorize an irreversible action.

**Policy function.**
Every effect (a delivery, merge, publication, deploy, external message, or other state-changing action) MUST be evaluated by exactly one deterministic L0 function, `policy(effect_facts, envelope, policy_version) → disposition`.
It reads only recorded facts:
- `evidence_refs`: check results, probes, verdicts, reviewer output.
  A reviewer pass is one optional type, never a mandatory topology.
- `reversibility`: `reversible`, `staged-reversible` (undoable by an automatic revert within a recorded window) or `irreversible`.
- `blast_radius`: the repositories, environments and audiences it touches.
- `pending_assumptions`: each with exactly one **uncertainty class**; the class set is policy data, not code.
- `fleet_exposure`: the fleet's irreversible actions over the rolling window.

A missing fact is `unavailable` with a reason (K7) and never treated as favorable.

**Disposition.**
`proceed` by default, or `hold` with a `reason` and a `held_predicate`, the condition that releases the effect.
`hold` is permitted only for:
- **(a) Key decision**: a direction or content decision that depends on context only a human holds, where that information is worth more than the wait.
  Details, implementation choices and anything evidence can verify are never one.
- **(b) Abstain**: exposure cannot be bounded from the recorded facts (an `unavailable` fact, an unclassified assumption, an unknown blast radius), or an irreversible effect would exceed the budget.
- **(c) Irreversibility tolerance**: the effect is less reversible than the limit in the item's pinned policy pack.
  L0 checks this limit first and names the setting, its value and the `teuet autonomy set --tolerance` command in the reason and the owner's question.
  The owner can authorize this effect, and a change to the setting applies to new items.

A required `human` check gates the confirmation (T4).
It MUST NOT by itself hold a reversible or staged-reversible effect: case (a) holds only when `pending_assumptions` names an unaccepted class.
The verdict-denial window (§7.5) holds nothing.

**Recovery before escalation.**
A failed check, probe or run first triggers iteration, routing and L2 (§4.2, §4.5).
A failure MUST NOT by itself produce an Ask or a hold.

**Authority envelope.**
In the `policy_pack`, for the whole team: acceptable uncertainty classes, the irreversible-action budget (a fleet-wide count over a rolling window) and irreversibility tolerance.
The tolerance allows effects up to and including `reversible`, `staged-reversible` or `irreversible` in that order.
The default `irreversible` adds no hold, and irreversible effects still count against the budget.
Evolution MAY tune policy parameters inside it and MUST NOT widen it.
Only a human changes it (`teuet autonomy set` or an approved proposal, §6.7).
The envelope, the policy-writing path, `other_vendor_wait_minutes` and `learned_routing` are in the forbidden zone (§6.10); the last two are read from the active pack (§4.3), not the pinned one.

**Circuit breaker.**
A defect report or reopening trips a transient breaker for related effects that share a repository path or KR.
Git merges proceed under §4.9.
The breaker continues to apply to external publication and other effects.
It clears when the named item closes again, the named repair is confirmed, or the window runs out without another defect.
It never rewrites policy.

**Human input** is asynchronous and append-only through steers (§2.7) and invalidates only the work it affects (K6).
Silence is never authorization: a timeout (§7.4) never releases a held effect.

**Anti-drag invariants.**
- There is no `awaiting_human` state.
  A held effect is an item with an unmet `held_predicate`, shown through `waiting_on`.
- No retry, vote or reviewer-round threshold of this policy is compiled in; such values are policy data.
- A new policy version takes effect only through promotion (§6.7) or a human edit.
- Every disposition, `proceed` included, MUST be logged in the same transaction as its effect (K3) with the `policy_version`, the effect-facts and, for `hold`, the reason and held-predicate.

### 9.11 Orphan adapter process reaping and temporary directories
Each node keeps a 0600 registry file with one row per run in an adapter: `{run_id, lease_epoch, pgid, pid, pid_start_time}`.
At `node run` startup, before claiming any lease, it sends SIGTERM and after 10 s SIGKILL to each process group that still exists, whose leader has the recorded start time and whose node process is gone.
Any other row is dropped without a signal: a node touches only processes it recorded or marked, and L0 never kills anything (K1).
On Linux the leader also gets `Pdeathsig = SIGKILL`, which does not reach its grandchildren.

**Processes of a run.**
When a run ends, every process it started has ended.
- The node puts `TEUET_PROCESS_MARK` into the environment of every process of a run, and children inherit it.
  Its value is a chain: a random part for the run, and one for each check, agent, adapter and publisher command, which also mark publisher queries outside a run.
  A node started inside a run extends the chain.
  An adapter MUST pass the variable on.
- When such a command has returned, for whatever reason, and again when the run ends, every process with that part gets SIGTERM and after 250 ms SIGKILL.
  Output that such a process holds open is read for one more second at most.
  The mark is read again right before each signal; a process without it is never signalled, whatever its name, number or directory.
- `active-runs.json` (§9.12) keeps the part of the run.
  At startup, after the adapters above, the node ends what is left of runs whose node process is gone.
- This needs `/proc`.
  Elsewhere the node ends the process group of a command when it returns, is cancelled or times out; a child in a group of its own goes on.
  On Linux a process that clears or overwrites its environment is not found either.

**Temporary directory of a run.**
Each run of any role gets one 0700 directory `teuet-<role>-<n>` below the node's `TMPDIR`.
When Unix sockets need a shorter path, the node uses a link in `/tmp` and removes it with the directory.
Its subdirectory `tmp` is `TMPDIR` and `GOTMPDIR` for every process of the run, and what the node writes for the run is there too; Codex and Agy with `isolate_user_config` get a subdirectory of it.
`<n>` is the lowest free number, because Go keeps a cached test result only for the `TMPDIR` it saw.
Caches stay where they are.
- When the run ends, however it ends, the node ends its processes and then removes the directory, before it sends the receipt.
  The next round of a session gets a new one.
- `active-runs.json` (§9.12) names the directory.
  At startup, after the processes above, the node removes those of runs whose node process is gone.
  It removes only a directory whose `owner` file, beside `tmp`, names that run, follows no link, and leaves everything else alone.
  A node without a state directory removes none at startup.

### 9.12 Run attach
`teuet node runs` lists the runs active on this node, from a 0600 `active-runs.json`.
`teuet node attach <run>` follows the run's stream, a node-local 0600 append-only file that is removed with the run's worktree; it refuses a run that is not active here.
Several people may follow the stream at once.
While one attachment holds the input lock, the others are read-only.
The lock holder sends each line through `teuet say` (§2.7) to the run's item and never writes to the adapter's stdin.
A line starting with `?` is a question.
`--tmux` opens a window `teuet:<run>`, with `--all` one for each active run.

---

## 10. Cost

### 10.1 Budgets
Cost is **observe-only**: it never gates dispatch, downgrades a model tier or parks an item, because every node runs on its operator's own subscription.
Each run records a cost reservation at dispatch (the median of its complexity tier scaled to the model tier once ≥10 samples exist, else a fixed default) and any cost reported by the runtime on settlement.
The optional team daily cap (`budget set`) is a reference for the Now view, and an item's `cost_cap` (else the default run cap) scales cost in routing rewards (§4.3).

L0 reports a run's USD amount using the runtime's measured cost when available.
Checks and merges cost zero.
For other completed runs with token usage, the node operator can declare the model's public list prices as `price`, in US dollars per million tokens, for example `{"name":"example-model","price":{"input":2,"cache_read":0.2,"output":10}}`.
Teuet ships no prices.
All three rates are required, and `cache_write` can be added as a fourth.
Every rate must be finite and non-negative.
Estimates multiply each recorded token part by its rate and add the results.
Cache writes are their own part wherever the runtime reports them.
Without a `cache_write` rate they are priced as input, and the amount carries the note `cache_writes_priced_as_input`.
One rate covers writes of every lifetime.
When a runtime does not report cache writes, and for earlier runs, the part is unknown and any writes remain inside the input count and its price.
The current declarations are looked up by runtime and model across pools for every read, using the same rates for both periods of a comparison.
Conflicting declarations, missing prices, or an incomplete token breakdown make the amount unavailable with a reason naming the model when known.
A run that reports a total and no part is given the parts of the runs of the same runtime and model in the same read that report them, in their proportions.
Such a run is marked as estimated from the mix; without such runs it stays not measured.
The token-waste measure and its alert price the recorded parts only.
Estimates are never stored on runs and have no effect on routing, budgets or dispatch.
The existing declared `cost` is a separate relative routing weight.

Amounts that include an estimate are marked estimated.
A model run without reported cost or token usage is omitted and counted in settlement coverage.
When only deterministic runs have an amount and model usage is missing, the total is unavailable.
A total, share, average or median over several runs is computed from the runs that can be counted.
When some cannot, the reading carries `coverage` with `counted`, `estimated` (counted runs estimated from the mix) and `of`; a complete figure carries none.
It is unavailable, with the reason, only when no run can be counted.
A figure is compared with the prior window, and may start an alert, only when at least 80% of its runs were measured themselves in both windows.

Runaway protection relies only on bounds that are not dollars:

| Bound | Action |
|---|---|
| `tokens_cap` / `wall_cap` | No new model run while either is exhausted (`wall_cap` counts working time only): the item waits on `budget`; checks, merges and publications go on. Warned at 70 / 85 / 100% (§5.1). |
| Tries after a failure, L2 wake budgets | §4.2 |

The token cap holds when the reported total reaches the cap or when a finished model run lacks a token count for any reason other than `interrupted_before_usage`.
Verifiers and merges use no model and need no token record.
The wait gives the reported total and cap when reached, or names the runs with missing records, and gives the owner `teuet route <item> --tokens-cap none` to remove the cap.
The item view and `teuet show` give a lower bound and the number of runs without usage whenever a total is incomplete.

### 10.2 Meta overhead
Meta overhead (§1.2) is recorded and shown like any other cost, without a dollar cap.
Its bounds are the L2 wake budgets (§4.2), the audit triggers and caps (§5.2–§5.4), and proposal throttling (§6.3).

### 10.3 Model tier
Cost never downgrades a run's model tier; the floors are in §4.3.

---

## 11. Deployment and scaling

### 11.1 Topologies
One L0 process serves one project space, for one person or a team.
It runs the sweeps and is the only writer of the ledger, a SQLite file in its home that also holds the audit log.
At most once an hour a sweep checks the SQLite ledger disk and opens one notice for the space owner when free space falls below the larger of 1 GB and four times the ledger file size, resolving it on recovery and leaving it alone if the reading fails.
The command line on the same machine uses a Unix socket.
A team adds an HTTP listener (`--listen`) for nodes and other people.

**Postgres (optional).**
`--pg DSN` (`TEUET_PG`) keeps the ledger in Postgres 16 or later instead; behavior is the same, and SQLite stays the default.
Several servers can then share one ledger, each with its own home:
- Every server answers requests and may write.
  A write takes one lock on the database first, so writes never overlap and cursors follow the commit order.
- One of them leads, by an advisory lock its database session holds, and only it runs the sweeps and the Git observer.
  When it stops or loses the session, another takes over within seconds.
  `GET /healthz` reports `mode: "team"` and `is_leader`.
- They need the same artifacts (one S3 bucket, or a shared mount of the `cas` directory; §11.3), the same `--signing-secret-file`, and the registered repositories at the same paths.
- `--pg-replica DSN` (`TEUET_PG_REPLICA`) serves views and metrics from a read replica, which may lag; decisions always read the primary.

### 11.2 Outbox notifications
Every mutation writes an outbox row in its transaction (K3) and wakes the waiting readers, with Postgres on every server (`NOTIFY`); polling covers a missed wakeup.
Delivery is at-least-once; consumers deduplicate by event id.
SSE streams resume from a `Last-Event-ID` cursor.
A server allows **4** simultaneous SSE streams per credential by default (`teuet serve --sse-limit`) and returns HTTP 429 with `Retry-After: 1` above that.
An hourly sweep prunes outbox rows older than **30 days**, never audit history; a consumer with a pruned cursor continues at the oldest retained row.
Like `GET /api/v1/events`, `GET /api/v1/audit` reads in commit order strictly after `after` (default 0), returns up to `limit` rows in `items` (default and maximum 100), and supplies the last returned audit position as `next_cursor` exactly when another row matches the same filters, including `event_ids`.

### 11.3 CAS
Objects are keyed by SHA-256; the ledger stores hashes and metadata.
`teuet serve --cas-url` chooses where they live, and any other address is refused:

| `--cas-url` | Objects live in | Another machine uploads to |
|---|---|---|
| None, or the server's HTTP(S) address | The `cas` directory of the L0 home | The server |
| `s3://BUCKET[/PREFIX]` | A bucket of the S3-compatible store at `--s3-endpoint` | The store |

Uploads use a short-lived signed URL; reads go through the authenticated API.
The S3 credentials stay in the L0 process.
Commits that L0 scans itself are copied to the bucket before the ledger records them.

| Artifact | Expires |
|---|---|
| Recorded log | **30 days** after its last acknowledgment |
| Referenced by a verdict or a confirmed item | **365 days** after each such item became terminal, or after the last acknowledgment if later |
| Other, or an upload never recorded | Not by this schedule |

The longest period wins for a shared digest.
A reference from an unfinished item, an open Ask, or a genome or proposal evidence set keeps it.
The sweep records `artifact.expiry_requested`, rechecks under the ledger's writer lock, deletes the object, records `artifact.expired`, and retries failures.
Metadata, links and audit history stay.

### 11.4 No sharding
The state store MUST NOT be sharded by default: write volume is small, and one database preserves DAG transactions across KRs.
No message broker, cache cluster or external workflow engine is required.

### 11.5 L2 shard keys
L2 mutual exclusion is per `shard_key` (§4.2).
Coordinator runs have no dossier, so node repo declarations do not filter them, but the owners of their items do (§9.3); preferring nodes that can access the shard's repositories is not yet implemented.

### 11.6 Ledger backup and verification
`teuet ledger backup --to DIR` takes an online, consistent snapshot (`VACUUM INTO`) that neither blocks nor is blocked by the writer.
Beside it stands a JSON manifest with the snapshot's SHA-256, the schema version, the greatest outbox cursor, and the CAS digests newly referenced since the previous manifest.
`--keep N` retains the newest N pairs; without it all stay.

`teuet ledger verify DIR` opens the newest backup strictly read-only, runs `PRAGMA integrity_check`, compares the digest, and checks that outbox cursors form a gapless, increasing tail and each item's revisions are contiguous from 1.
A backup older than **26 h**, or none, is a stale or unavailable reading (K7), never an alert.

Before missing migrations run on a SQLite ledger that has a schema, L0 MUST write a private snapshot beside it, `<ledger file>.before-upgrade-v<N>` with N the number of migrations it holds, that passes `PRAGMA quick_check`; otherwise the ledger stays unmigrated and the start fails, and only the newest two of these copies are kept.

`teuet serve` reports the old and new SQLite schema versions and the path to the copy after a ledger upgrade commits.

With `TEUET_PG` set, both commands say that backup and verification are the job of the database, and exit 0.

### 11.7 Schema baseline
`internal/store/migrations/0001_baseline.sql` is the baseline schema in one file.
Shipped files, the baseline included, are never edited (`AGENTS.md`); new ones are named `YYYYMMDDHHMM_<what>.sql` (the minute written).

`internal/store/pgmigrations` starts with a baseline of its own, which holds the SQLite schema up to the migration of the same version.
Every later migration MUST exist in both directories under the same name and leave the same tables and columns.
A Postgres ledger older than that baseline is refused at startup and needs a new database; nothing converts it.

### 11.8 Moving a SQLite ledger to Postgres
`teuet ledger move --pg DSN` (`TEUET_PG`) copies the SQLite ledger of its home into a Postgres database.
It holds the writer lock of the home, so it refuses while a server runs there, and opens the ledger read-only.
Both schemas MUST be of its own version, and the database MUST be empty.

- The tables and columns come from the schema.
  Rows, cursors and the commit order keep their values, and new cursors continue after the last one, even if its row was pruned.
- Before the first row is copied, the database is marked as unfinished.
  Every server refuses it, and so do `move` and `compare`.
  Copying, comparing and removing the mark are one transaction, so a move that breaks off or finds a difference never becomes a ledger.
- The comparison reads every table in both stores: the number of rows, and a SHA-256 over all values in the order of the primary key.
  A difference is an error.
  `teuet ledger compare --pg DSN` repeats it, also with the server stopped.
  Only `schema_migrations` is left out, since each store counts its own files.

Artifacts stay where they are.
There is no way from Postgres to SQLite.

---

## 12. Plugins

### 12.1 Kinds

| Kind | Role | What ships |
|---|---|---|
| Runtime adapter | Start and resume an agent CLI; report session id, token usage and quota errors | Claude Code, Codex CLI, Grok CLI, Agy CLI; `fake` is a test double |
| Observer | Git scanning | In-process. The handshake accepts kind `observer`; an out-of-process observer, CI, deploy and production probes, and session-log parsing are not yet implemented |
| Notifier | Push inbox tiers, digests and the reports of the dead-man watcher (§8.2) | A local command; IM and email are not built in. Checking `source_msg_id` is a separate command (`--verify-message`) |
| Publisher | Hand finished work to an external system and read back its state (§12.3) | A local command; `plugins/publisher/fake` is a test double |
| Verifier | Acceptance checks and deterministic mutation checks | A local command. Merges are run by the node, not by a plugin |

The artifact stores (directory, S3) are built in, not plugins.

### 12.2 Process model and contract outline
- **Transport.**
  Runtime adapters run out of process and speak JSON lines on stdio.
  HTTP is not a plugin transport.
  Errors map to `{quota, auth, environment, failure, refused, unknown_model}` (`unknown_model` when the vendor does not recognize the requested model).
- **Handshake:** `{kind, contract_version, capabilities[], default_models[]?, usage_scope?, cache_write_read_ratio?, cache_write_read_ratio_1h?}` (optional default/5-min and 1-h cache-write-to-read price ratios; omit when unknown or unused).
  Unknown kinds, unknown `usage_scope`, invalid `default_models`, and any contract version other than `1.0` are refused.
- **Probe quota.**
  A probe can return `windows: [{name, remaining_percent, resets_at?, informational?}]`.
  Use the vendor's named, measured windows with percentages from 0 to 100.
  Set `informational: true` for windows that do not limit this pool's models, including any reported supplemental quota that only adds capacity.
  Such supplemental quota can also be omitted.
  The node supplies the pool's declared `models` when available alongside the individual probe `model`.
  Omit unknown readings and reset times.
  The node derives `remaining_percent`, `window`, and `resets_at` from the governing window when present, and preserves single-field replies from adapters without the list.
- **Usage** fields are optional (K7).
  With `usage_scope` `session` (default `run`) L0 subtracts the preceding run's total; a smaller total starts a new count, and an unknown baseline makes usage unavailable.
  A late receipt adds nothing that a later run already charged.
  When step sizes are measured, the call count and step measurements describe the current run even with session-scoped spend.
- **`login`** (optional capability): a credential refresh without a person, tried when a probe or run fails `auth`; if it completes, the node probes again.
  If it needs a person, the adapter returns a device-login URL and expiry, never credential material.
  L0 forwards the URL to the node's owner once as a P0 push and stores only its hash, in a notice (K5).
  It ends when the URL expires or a probe passes.
- **`inject`** (optional capability): takes one more turn (`teuet say`) into the running run; a reply comes in its event stream.
- **Qualification.**
  A runtime is routable only after its probe passes: workspace write, compound shell command, git commit, receipt delivery, a captured session id, and an unchanged ledger sentinel (K1).
  Merge and verifier runs may start before.
  A failed one is retried at its pool's retry time when known, otherwise after 10 min, doubling to at most 2 h; a node where none qualifies exits with the error.
- **Receipts:** `{run_id?, lease_epoch?, op_id?, artifacts[], usage?}`.
  A verifier returns evidence artifacts; a notifier returns accepted or a reason.
- **Transcript.**
  The node keeps the last 256 KiB or so of a run's streamed events and uploads them with any receipt, also of a failed run, as a `log` artifact; a scan block does not stop the receipt.

### 12.3 Extension contracts

Extensions live in independent repositories.
The kernel never imports them, and only L0 writes the ledger (K1).
They own their credentials, pairing, checkpoints and retries and add no ledger objects.

Before teuet 1.0 any release may break a contract, with a note in the release notes, and older versions are not supported.
Check version markers and fail explicitly on unsupported ones; where none exists, pin and test the teuet release.
See the [author guide](EXTENSIONS.md).

`teuet extension check <runtime|notifier|message-verifier> COMMAND` uses the production clients offline with a temporary home and working directory and a five-second deadline.
It checks the runtime handshake or sends one sample request to the notifier or message verifier.
Like `teuet publisher check`, it reports passed, failed and not checked rules and exits nonzero on failure.
Checks needing a live account, model or person are reported as not checked with the reason.

| Contract | Current version marker |
|---|---|
| Runtime adapter | Required handshake `contract_version: "1.0"` (§12.2) |
| Notifier | Optional notifier handshake with the same marker. Bare replies have none. |
| Publisher | Required handshake `contract_version: "1.0"`, kind `publisher` |
| Message verifier and verifier scripts | Separate commands, neither has a wire version |
| Policy pack | Archive `format: "teuet.policy_pack/v1"`, independent of genome revision |
| HTTP API | `/api/v1`, with `contract_version: 9` on versioned views (§14.2) |
| Events watch | HTTP v1, no separate event version (§11.2) |
| Operator and node MCP | JSON-RPC 2.0, protocol `2024-11-05`, server version `1`, no separate tool version |
| Action tokens | HTTP v1, no separate token version |
| Artifact CAS | HTTP v1 and per-artifact `schema_ver`, no backend protocol |

**Publisher.**
The node starts `teuet-publisher-<publisher>` from its own path once per call; the ledger names no command.
The publisher prints the handshake, reads one JSON request line from stdin and prints one reply line of at most 64 KiB.
The handshake lists its operations and in `deliveries` what it takes: `commit`, `files` or both.
The client MUST refuse an unlisted form before sending, with class `invalid`.

- `publish {op, op_id, target, delivery}`: Creates or updates the external change and returns without waiting for people.
  `delivery` is `{sha256, commit: {repository, id, base}}` for a branch or `{sha256, files: {path}}` for an external place, with a read-only `path`.
- `query {op, op_id, target, external_ref?}`: Reads its state, found from `op_id` and `target` without an `external_ref`.
  Has `repository` for a commit, or `observe_path`, an empty directory of the node, for files.
- `withdraw {op, op_id, target, external_ref}` (optional): Closes it while open; `repository` or `observe_path` as for a query.
  The reply `rejected`, or `committed` for a commit, is final; after any other a `query` follows.
- A reply is `{state, external_ref, observed_commit, result_ref, reason, retry_after_seconds}` with state `submitted`, `committed`, `rejected` or `unknown` (a change whose fate cannot be determined).
  A call that learned nothing replies `{error: {class, message}, retry_after_seconds}` with class `transient`, `auth` or `invalid`, which is never a state.
  A `publish` that keeps replying so fails its merge run each time and ends in the notice of §4.10.
- `committed` requires `result_ref`, the version at the target, and for a commit `observed_commit`.
  `submitted` may carry `observed_commit`, the commit the open change holds now.
  The publisher has fetched every `observed_commit` into `repository`; for `committed` files a query has written what the target holds into `observe_path`.
  The node compares (§12.4).
- A `submitted` query for a commit may add `failed_checks: [{name, commit, summary, url?}]`.
  The publisher reports all failed checks of that commit at once, after all checks have finished, each reported check has failed again on that same commit, and the check of the same name is not red on the target branch.
  The publisher owns the credentials and knows its CI.
  Teuet retries nothing.
  A passing hiccup causes no rework.
- An outside CI of a landed branch reports with `teuet branch checks <repository> <commit> pass|fail [--failed JSON] [--branch BRANCH]` (`POST /api/v1/branch-checks`).
  `--failed` holds `[{name, summary, url?}]`, all failed checks of that commit at once; a failed report needs at least one and a passed one has none.
  Whoever reports, such as a CI job or a publisher, owns the CI credentials and acts as an ordinary person or supervisor.
  L0 asks no CI for anything.
  §12.4 says what follows.
- The same `op_id` with the same content takes effect once; with other content it updates the same change.
- The publisher holds its own credentials, receives none from teuet and never prints them; `reason` is untrusted text.
- With the `comments` capability, query replies (then up to 512 KiB) may add `comments` with `{id, author, member?, text, version, path?, line?, url?}` for unresolved comments of trusted people only; `member` is the author's teuet member ID, and `version` (`current` or `outdated`) is for display.
  Later requests include `answers` as `{id, decision, reason}`.
  Publishers deduplicate replies by ID and never report their own.

Nodes MUST NOT open Asks.
A scoped run is a separate principal.
Tool discovery never grants permission.

### 12.4 Publishing through a publisher
These rules apply to one repository of the item at a time (§4.9), each open change with its own `op_id` (§4.10) and at most one open external change per item.
- **Submitted.**
  The merge run sends the delivery in its commit form, records `submitted` with the external reference, and ends.
  The item waits on `external` without a lease, without idle alerts and without auto-park; a decision a person owes is shown first.
  After `auto_park_days` L0 asks the owner once to keep waiting, park or cancel.
- **Asking.**
  Heartbeat replies list the open changes a node answers for: the node that published, or any with the repository once that one is lost or retired.
  It asks at the time the publisher named, else every 5 minutes.
  L0 MUST refuse a report of another node or run, and an answer that changes nothing writes nothing.
- **Only a compared commit confirms.**
  The node MUST compare what landed with the delivery before it reports `committed`.
  It is the same when the delivery contains what landed before it and has the landed tree, or when replaying the delivery onto what landed before gives the landed tree with the same changed lines (squash or merge commit) or the same tree at every step (rebase).
  The replay leaves out merge commits; when it conflicts, a three-way merge takes its place for a squash or merge commit, and a conflict there counts as changed.
  The node then fast-forwards the local branch, and L0 confirms against the delivery's existing acceptance evidence.
  A result for one run never confirms a later delivery.
- **Files.**
  An item for an external place delivers a `bundle`; its merge run is the publication, a stage shown as "Publish".
  The node unpacks the approved bundle read-only and publishes it.
  A publish that reports `committed` counts as `submitted` until a query does so and the hash of `observe_path` equals the delivery.
  Content that cannot be stored as a bundle (an empty directory, over the limits, a secret) is `external_content_mismatch`: the item goes back to a worker with the version and the reason, and counts like a closed change.
- **Changed outside.**
  Other content in the external system, landed or in an open change (`submitted` with an `observed_commit`), becomes a new delivery under the same goal revision.
  The node stores it like a worker's, with the same limits and secret scan, and L0 checks it like a receipt (T3).
  Its origin is `external_commit`.
  - Earlier verdicts and check results stop counting, runs on the earlier content end, and a review, always required, and the checks are queued.
    It has no author: no vendor is avoided, no worker scored.
  - It is not published again.
    Once it landed, the item is confirmed when review and checks pass, for files after one more comparison; an open change goes on waiting with the new content as the expected one.
    A review that asks for changes sends the item to a worker.
  - Only the change of the current delivery can set a delivery, and the same content again changes nothing.
    A parked or open item takes the content once it resumes; the owner of a parked one is told when it landed.
    With several repositories only that repository's entry is replaced, and the new manifest gets one review before the next repository starts.
- **Closed.**
  A closed change (`external_closed`) asks a worker for a corrected delivery and quotes the reason as information from outside.
  Nothing is published before a new delivery.
- **Lasting outside check failures.**
  L0 takes one report per commit of the current delivery published by the open change of the current goal.
  An item that is parked, finished or already in work ignores the report, as does a withdrawn, merged or closed change.
  Ignored and repeated check reports write nothing.
  A report ignored while parked can count after resume if the change is still open.
  L0 sends the item back by the closed-change rework path and prefers the delivery worker's session by the existing rule.
  The brief quotes the check names, summaries, links and commit as bounded, redacted information from outside.
  The text has no authority to change the goal, checks, target or permissions.
  The same change stays open and can still land or close while work is under way.
  A corrected delivery goes through the usual checks and review.
  At the existing rework limit, when a check of the same name fails again on the corrected commit, or when the worker reports the cause lies outside the code and leaves the delivery unchanged, L0 holds the item and asks once.
- **Outside checks of a landed branch.**
  L0 records each report (§12.3) as one `branch.checks` event on the repository, with the text bounded and redacted as above.
  A report that repeats the last result of its commit writes nothing.
  A failure puts one notice before the supervisor of each owner concerned, which wakes them at once; without a landing in question the reporter gets it.
  In question are the recorded landings after the last commit reported as passed, up to the failed one.
  - One item: L0 sends it back with the quoted failure, a confirmed one by reopening and a delivered one by the rework path above.
    L0 puts it first, ahead of all other work (§4.3).
    An item that is parked, cancelled or already in work is only named to the supervisor.
  - Several items, or a commit that is no recorded landing: L0 names the items, at most the newest 20 landings, and sends none back.
  - L0 changes no history of the branch.
    The brief asks for a new commit of the same item, or for a revert commit in it when the writer has no safe repair at hand.
  - A later pass of the same or a later landed commit ends the notice and the place ahead of other work.
    A rework that no worker has started is dropped and the item stands as before; a started one goes on.
    A failure reported after a later commit has passed is only recorded.
- **Operation ID.**
  A corrected delivery updates the open change under the `op_id` that opened it, including after a goal revision.
  The earlier delivery stays outside until the update.
  If it lands in the meantime, L0 records what landed against the earlier revision.
  This landing cannot confirm the new goal.
  After a change closed, or landed for an item with one repository, the next publication gets a new operation ID.
  Within the same revision it uses `<target>@<artifact>`.
- **Duplicate reference.**
  If `publish` returns a different `external_ref` for the open change, L0 sends one alert to the owner's supervisor with both references, the item and the operation ID.
  The item follows the new reference.
- **Unwanted.**
  The node withdraws the change of an item that is cancelled, confirmed or parked.
  When it cannot be withdrawn, an alert tells the owner to close it.
  If it lands anyway, an alert says so for 48 h, and the item does not move.
- **Unknown.**
  A publish without a readable answer is followed by one query.
  An unknown fate, five failed calls in a row, or a cause on the node is `outcome_unknown`; the Ask names the cause and its repair, and a later definite answer closes it.
  A person who resolves it as committed does not settle it: the operation returns to `submitted` (`said_committed`), and only the node's comparison confirms.
  When no node can ask, the item keeps waiting and its wait says so.

**Comments.**
L0 records each unresolved comment a query reports once per operation, ID and text hash, scans it for secrets, and marks truncation at 4 KiB per text and 50 comments per reply.
- Once the item waits on its published delivery and two consecutive queries found nothing new, L0 queues one reviewer for the unresolved, unjudged comments, also outdated ones.
  A close or landing ends that review.
- The brief marks the comments as untrusted external data.
  The reviewer gives one `Comment-Decision: <key> | <decision> | <reason>` for each: `adopt`, `decline` (refused for a comment of the item's owner), `resolved` or `ask`; `decline` and `resolved` cite code, a check result or the goal.
  Without a valid decision for each the review is unfinished.
  The existing approval stands meanwhile.
- An adopted batch requests one correction of the same change, from the reviewer's words only.
  An `ask` opens one question to the owner, which their L3 may answer (§4.5) unless it is about the owner's own comment; goal, money and irreversible decisions the L3 passes on (`ask owner`).
  Rework waits for it.
- `continue` brings exactly one rework, whoever answers and whether or not a comment was adopted: the worker gets the correction if there is one, the reviewer's reason for each comment asked about, and the reason of the answer.
  `keep current delivery` brings none.
  L0 refuses `continue`, `ask owner` and `park` with the cause when the goal revision changed, the change was merged or closed, or the item is no longer live, and `continue` also when the judged delivery is not the current one.
- The worker never receives the text of a comment; a review whose correction or `ask` reason quotes one is unfinished.
  A comment, and the `member` it names, is never an approval and changes no goal, check, target, permission or budget.
- Comments that arrive during a review, correction or open Ask wait for its end.
  A judged comment is not judged again.
- After three comment reviews per goal revision L0 opens one Ask for each further batch: continue (one review), ignore (only record until the next goal revision) or park.

**Accepted risks.**
A worker that still holds a repository while its open change lands has its delivery refused; the next worker gets the others.
A commit added in front of a rebased delivery is not claimed.
That a commit is on the external branch is the publisher's word.
An edit at an external place after the last comparison is not noticed.
After `external_content_mismatch` the same files are not accepted again for the same goal.
A commit added outside between a worker's correction and its publication is replaced.
Other external commits reach the local branch only with the next landed delivery.

---

## 13. Metrics

All metrics carry `metric_def_ver`.
It and the definitions are forbidden-zone (human-only, §6.10).
K7 applies to every reading.

### 13.1 Primary metrics (window W, default 28 days)

| Metric | Formula |
|---|---|
| **Active corrections per confirmed dossier** | `count(active corrections in W) / count(dossiers confirmed in W)`. An *active correction* is a `human` or `human-relayed` state-mutating steer outside routing-only changes (§2.7), or a `reject`/`modify` verdict on agent output, with `unsolicited=true`, i.e. not answering an Ask or a blind-sample request (§5.6), or a rule a person adds or says again (§6.5). Denied relayed entries are excluded. |
| **Post-confirmation defect rate** | `count(mature confirmed dossiers with ≥1 defect.reported in [confirmed_at, confirmed_at+D)) / count(mature confirmed dossiers)`. D default **30 days**. `confirmed_at` is the first confirmation of the item, so a reopened item stays in the cohort and its reopening counts as a defect. Mature means `confirmed_at` is in `[W.from−D, W.to−D)` and `confirmed_at+D` is at or before `asOf`. Without a mature confirmation the reading names the day the first one matures. |
| **Cost per confirmed dossier** | Mean cost of fully priced dossiers confirmed in W. Count §10 amounts for all non-shadow runs through W.to, including earlier rounds, and hosted supervisor usage tied to the dossier through W.to. Include a dossier only if it has at least one amount and every counted run and usage has an amount. The ratio gives fully priced dossiers over all confirmations. The sample size counts all confirmations. Add the priced cost of non-item non-shadow runs overlapping W and untied hosted supervisor usage in W, divided by all confirmations. Name missing shared costs in the note. Show the priced untied supervisor cost separately as `shared_supervisor_cost`. The mean is unavailable when no dossier is fully priced. Per-dossier attributable cost (`dossier_costs`) uses §10 amounts for non-shadow runs overlapping W so spending on unconfirmed items stays visible. Execution roles are worker, reviewer, verifier, and merge. Meta roles are coordinator, auditor, and proposer. |

Only `confirmed` dossiers appear in rate denominators.
Reports split confirmations by `confirm_basis`.

### 13.2 Diagnostic metrics
- **Predictability:** per complexity tier, the median and p95 of `actual / expected` for working time and tokens.
  Expected is the historical median of dossiers in that tier confirmed before `W.to`; those confirmed inside W are the sample.
  Shadow runs are excluded.
- **AI decision overturn rate:** human overturns / decisions.
  An overturn is one of: an L2 decision later followed by a human active correction; a non-human `router.updated` later rolled back by a human; an applied L3 state-mutating steer followed by a later same-scope human steer; an L3-delegated or agent verdict denied, or overridden by a later disagreeing human or relayed verdict on the same intent and artifact; an auditor finding dismissed human-verbatim; an L3 provisional dismissal followed by a same-category correction inside the hit window.
- **Audit precision and catch rate** (§5.5), always paired, plus findings per 100 confirmed dossiers (unavailable when none was confirmed) and the judged-wrong share (§5.6).
- **Ask response time:** median and p95 from open to answered or timed out.
  Withdrawn asks are excluded.
- **Human interventions per confirmed dossier:** all human-originated writes (verdicts, Ask answers, steers, denials), counted, not timed.
- **Controlled comparison** of direct and coordinated work (OPTIONAL, not yet implemented).

### 13.3 Weight metrics
- **Meta-overhead share** = `(coordinator + auditor + proposer + shadow cost) / total cost in W` using only priced §10 amounts for runs ending in W.
  The ratio gives priced runs over all overlapping runs, including unsettled ones.
  The sample size counts all overlapping runs.
  The share is unavailable without a positive priced total.
- **Linkage rate** = commits that belong to an item / observed Git commits on registered repositories.
  A commit belongs to an item when the scan links it at first sight or when it is the landed result of a committed merge or publication.
  A landed result counts once, whether or not L0 can scan the repository.
  Excluded are baseline commits from before the registration, unlinked fleet-only commits, and the scan's own sighting of a delivery or a landed result.
  With each landing the node reports how many commits the branch holds and how many the landing put there.
  Where no scan has read the branch since, the difference between two successive landings counts as commits outside an item.
  Such commits are counted from the second landing a branch has with these counts.
  Work that produces no commit is out of scope.
- **Structure:** `active_global_rule_count` (unavailable without an active policy pack).
  Kernel lines are `make size`, not a metric.

### 13.4 Statistical discipline
- Count rates with n < **10** keep the numerator, the denominator and named dossiers, and do not publish a percentage: active corrections, defect rate, human interventions, linkage rate, audit precision, catch rate, AI overturn rate, and the blind-sample miss rate.
  The judged-wrong share (§5.6) reports a percentage and its Wilson interval for any positive n.
- Cost per confirmed dossier, meta-overhead share, findings per 100 dossiers, and Ask median and p95 stay numeric below n = 10.
  Each reading is labelled `measured` or `estimated`.
- When missing costs make either metric unavailable, report up to three causes with their counts, most frequent first and ties in alphabetical order.
  Group by cause across models and runs.
  Use an estimated basis if any amount included in the calculation is estimated.
- No estimated human-time metric exists.

---

## 14. Visualization

### 14.1 Views

| View | Question answered |
|---|---|
| **Status** | What needs me, what stopped and why, what runs, what waits for what, quota left |
| **Goals & dependencies** | How far from each goal; who waits on whom; the critical path |
| **Dossier** | The item's history: intent, runs, artifacts, sourced verdicts, findings, cost |
| **Team** | What each person and L3 did in whose name, with deny and take back (§7.5) |
| **Efficiency** | Is it saving human effort without hurting quality (§13) |
| **Evolution** | Why the harness changed and whether it helped (§6) |

Human writes in views: verdicts, Ask answers, proposal approval and rollback, park and reactivate, deny, veto of rules, O-priority.
The item view lists the caller’s available controls in `allowed_actions` and the questions they can answer in `answerable_asks`, using the same authority rules as the commands (§7.1).
The item page shows only those controls and offers options only for those questions.
The A and R shortcuts on Work and in the item panel use the same answer for approve and reject.
L0 checks authority again when the action arrives.
Work shows the "what holds now" entries (§1.4) read-only.
Its left column is navigation (~220 px wide) with a compact plan summary at the top, every objective in order with its state glyph, difference and small meter, and shortcuts to matters waiting for a person and to "what holds now", with no items in the column.
The plan summary shows only values L0 reports in `plan` and `overview`, marks missing dates or expectations as unknown, draws a red deficit only when an expectation was set and the goal is behind, and shows a neutral time tick when only start and due dates exist.
Below 900 px wide the left column collapses into a closed one-line plan summary above the horizontal row of objective chips (fading at its scrollable edge) so the first Work row stays inside a 390×844 phone screen.

**Pipeline.**
A Work row starts with a state mark and a short handle, then shows the title, state in words, stage rail and age, with unknown time marked as such.
Running work has a green glow, a decision due from a person has an amber dot, a dependency wait has a red outline, queued work has a hollow grey ring and confirmed work has a quiet green check.
A blocked row names its dependencies and a holder shows the count from its entry in `holds`.
The Board shows six stages per item: work, verify, review, audit, merge (not for an item without a repository), confirm.
On the item page each stage lists the records of the present round ("This delivery", or "This round" while there is none) apart from those of earlier attempts, and each heading counts its own list.
L0 names the records of the present round (`present`, `current_probes`); the page compares identifiers only, and a stage the round has not reached holds only earlier ones.
When the verdict that opens a round names the current delivery in `repair.delivery_sha256`, the delivery, verdict and reviewer run belong to that round even at the same instant.
Build names the reviewer from `present.repair_run_id`, Verify counts the checks of the repair and Review records the repair.
The one-line summary of a stage, also in its preview in Work, says where the stage stands in this round and how many records it lists from earlier attempts; "nothing recorded" stands only where both lists are empty.
The files of a stage are listed per run in rows of the same columns: what it is (for a receipt its check, then the type), size (none for a commit), short hash, scan result, and one action that opens the file in the page or downloads it.
A clean scan shows as a mark and any other scan result, or none, as a word.
L0 names the run of each list in `stage_artifacts` by `role`, `attempt` (its round among the runs of that role, left out for a shadow run) and `at` (when it ended, or else started or was queued).
A **Requirement** or **Design** step stands before Work when a `plan` or `design` artifact is linked to the item or to a direct dependency (named with its status), or `--design-first` is set; a **Feedback** step after Confirm when a defect or reopening was recorded.
In a `confirmed` or `cancelled` item no step reads `waiting_human`, `running` or `pending`: a leftover wait reads `skipped`, an audit step with findings `flagged`.
The Board clears `NeedsHuman` for both states.
`changed_at` of an item is when its state or stage last changed for a reader: filed, a run started, delivered, judged, landed, confirmed, cancelled, parked, blocked, unblocked, or a question about it opened or settled.
L0 reads it from the ledger; heartbeats, a queued run, a wait for a node or for quota, a priority and a note do not count, and an unknown time is left out.
After an item ended only a question moves it.
`changed` of a key result and of an objective counts the items with a `changed_at` in the last 24 hours, cancelled ones included.
`first` marks the items a key result shows before the rest: min(scope, max(8, running)) of them, every running item and then the next in display order, no cancelled one.
Work builds only these rows; a button below them shows the rest or hides them again, and the browser keeps the choice for each key result.
An item among the rest that is selected, linked to or searched for shows them first.
A key result that hides rows shows its `changed` count.
"Expand all" shows every row of every key result; "Collapse all" returns each to its first items.

**Outcome** of a confirmed item, named by L0: `reviewed` (no outside target), `published` (files at an external place, with `version` when known), `operated` (an operation) or `merged`.
Only a merge reads as landed.
An unconfirmed item whose delivery is on its target reads "landed, not yet confirmed" (`landed` in the status line, `landed_commits` in the item view); no view says that a landed item is done before it is confirmed.

**Status lines** are computed by L0 for one member and their supervisor (K4), in the groups `needs_you`, `supervisor`, `running`, `waiting`, `quota`, longest standing first.
`teuet status`, `teuet show`, Activity > Decisions (`GET /api/v1/views/attention`), the L3 brief and `l3 wait` use the same lines, with the same name, reason and next step.
Work shows the item details with their rows and links the summary counts for questions, findings and goals awaiting closure to Decisions and quota to Fleet.
Except for the board, which shows finished pipelines, they read history only for unfinished items: a finished item adds its own row and what still waits on it.
- **What waits for a member** stands under `needs_you` or `supervisor`: requests to them, their stopped items or ones awaiting decisions, and their open KRs with confirmed items and none left to do.
  These two groups are the decisions list: a line stands there only when it offers a choice somebody can make now.
  Of the alerts only `token_waste` does (answered `changed` or `accepted`); any other alert is a note on the line of its item, and one for none or several items has its own line under `waiting`.
  A decision that names no person is the space owner's; a notice that names none is everybody's.
  Only a member and their supervisor read that member's decisions list.
  An item that needs another member stands under "waiting" with that name.
  The item lines of `teuet status` are those of the caller's own items and those that wait for the caller; `--all` shows every member's.
- **Who settles it.**
  `supervisor` holds what the member's supervisor may settle by the rules that accept its commands: an Ask that is with it (§7.4) or offers an answer it may give with its own token (§4.5), a delivery that an `acceptance` grant lets it approve (§2.4), an audit finding, a `token_waste` alert that is not the person's (§7.4), stopped work, and a KR to close (§2.6.1).
  `needs_you` holds the rest, such as an authorization, an approval without a grant, or a question after a platform refusal.
  Without an active supervisor (none assigned, or absent, §5.1) everything stands under `needs_you`.
  Work and the phone show `supervisor` as one closed line with its count; only `needs_you` counts for the badge.
- An open, unpaused KR with no work left and its due date ahead has no line before that date.
  A stopped item that L2 has stands under `waiting` too.
- Each live item has one line: title, ID, why, since when, what comes next.
  Running and waiting lines also carry role, round, model, and merge queue position when present.
  A waiting one names what it waits for and its state; an Ask with the supervisor (§7.4) says so.
- An Ask, P0/P1 finding or `token_waste` alert moves its one item to the group that settles it, or has its own line for none or several.
  The line of an item with several names what only the person can settle first, then any other question, then a finding, and counts the rest.
- The reason of a stop comes from evidence of the current goal revision (failed tests with the first error lines, the first P0/P1 finding, or what the run said last), redacted and at most 300 characters; unreadable evidence is named (K7).
- Without `--all` at most 60 lines are printed and the rest counted: running and waiting items claim room before less important groups, and goals without remaining work collapse into one line with a count; `--since` keeps changes.
  `teuet status` also counts failed reviewer repairs and continued sessions of 24 hours, and warns of a hosted supervisor without a session or brief.
- While items wait for memory, a configured limit, a check place, a pool or quota, status and the supervisor brief add one line with counts, the longest wait per cause and the roles with room for another run.
  Their quota lines also show the running writers per pool and estimates how many the measured remainder can sustain until reset, using quota use per writer-hour over up to the last three hours in the same window, with the use shared among runs of all roles by run time.
  An unavailable estimate gives its reason.
  These readings are for reporting.
- `teuet show <dossier> ...` accepts one or more items, opens with state, wait, and the runs timeline (each run in one line with role, round, model, queued, started, ended, outcome, cause; under a check run each check with result, time, and the first telling failure line), shortens the goal with the command for the full text, prints earlier goal revisions in one line each, and gives everything in full with `--all`.
- `teuet status --people` and the Work People view have one line per member: running items, who waits on whom, next due date, critical path, and "at risk" when an item is past due or depends on an unreleased one due later or past due.

**Efficiency.**
The view and `teuet efficiency` compare the selected window with its prior window of equal length.
For landings in the selected window, `landing_to_confirmation` gives the median time from the committed merge event to the item's next confirmation, counts those confirmed landings, and counts open items whose latest landing is in the window and still awaits confirmation as of the report (`pending`).
Cancelled items and earlier landings superseded by a later landing are not counted in `pending`.
For confirmed landings, each branch movement counts separately, even when several landings share a confirmation.
An already present delivery or a repeat of the same tip on the same item and target adds no landing.
The median is unavailable without a confirmed landing.
For each window, `item_elapsed` counts first confirmations and gives the median and 90th percentile elapsed time from the first worker lease to first confirmation.
A reopened item belongs to its original window.
Items without a recorded worker start count as confirmations and are excluded from durations.
The 90th percentile uses nearest rank and is unavailable with fewer than five measured items.
An open-ended window has no prior comparison.

Each measured item contributes its entire elapsed time once.
Between its first worker lease and first confirmation, assign time to the first live role in this order: worker (writing), verifier (checks), reviewer (review), merge (merge execution).
Gaps are waiting.
Audits, coordinator runs, samples and shadow runs do not fill gaps.
Each part shows a median per measured item and a total across those items.
The CLI and web show the merge execution total and use the landing-to-confirmation median in place of the merge execution median.
The totals add up to the total elapsed time.
The independently calculated medians need not add up to the elapsed median.
The report uses existing ledger records and shares a single bulk run read across both windows.

The view and CLI also show token shares by stage, the ten largest runs and the slowest checks and Go test packages.
Worker runs after the first delivery of the intent revision or recorded as rework count as rework.
Stage shares include hosted supervisor usage.
A rejection counts for a delivered run when the verdict matches the item, intent revision and delivery artifact and is recorded from that delivery through the next delivery of the same revision, inclusive.
Failed, cancelled and lost runs take precedence over rejected deliveries in wasted tokens.

The CLI also shows run CPU and peak memory by role and work type, waits by cause, and token costs of confirmed items with measured usage (count, mean, median and mean of the highest tenth, plus count, mean and median by work type).
Model profiles show worker first-pass rates by work type and tier and run success for other roles.
The model table, profiles and rule comparisons use the same first-pass measure through the inclusive cut-off of the report.
The model views group runs ending in the window and read results through its end, while a rule comparison reads each item at age 24 hours (§6.5).
Count the first worker delivery of each intent revision once, even if the goal later changes.
An unchanged resubmission adds no delivery to the count.
A final check failure or rejection is a miss as soon as it occurs.
Acceptance is a pass only for the first delivery without an earlier failure, rejection or rework.
Exclude deliveries still awaiting a result and divide passes by all scored deliveries.
Declared cost share uses current declared cost.
An effort without a declared cost of its own has the cost of its model.
The share is unavailable for a model that no pool declares with a cost now.
`model_use` groups runtime, model, effort and role, excluding verifier and merge.
It shows runs, tokens, runtime share, first-pass rate and per-confirmation tokens and cost.
Its token figures add the runs that report usage, and its cost the runs with a §10 amount, each with its coverage (§10).
Per-confirmation tokens and cost cover the runs of the items confirmed in the window and divide by the items that the counted runs belong to, so that a run without a figure does not lower the average.
The model profile median cost is the median of the runs with a §10 amount, with its coverage.
A token group adds every reported total; its parts add the runs with a breakdown, and its coverage says how many of its runs, or supervisor usage reports, those are.
Cache writes add the runs that report them, with `cache_write_coverage` counting those among the runs with a breakdown; the writes of the other runs stay inside input.
A group is `token_parts_not_reported` only when none of its runs has a breakdown.
Tokens per confirmed item carry the coverage of the finished runs of the counted items.
For `cost_per_confirmed_dossier` the coverage counts items: an item with a run that cannot be counted is left out whole.
The web view shows one line per row in the model, profile and item cost tables on a wide screen and groups labels with their figures on a phone.
An unavailable figure has a short label, and a partial or estimated figure has one mark beside its value.
Hover, keyboard focus and tap open the reason, estimate note and coverage counts for that cell.
A reason that lists runs states their number.
`actions` counts orders, runtime changes, restarts and replays by supervisors, L2 and rules.

`teuet efficiency` and its JSON show every part of the current 24 h token-waste measure, including the three largest contributors per part and unmeasured counts (§5.1).
Status alerts, the daily digest and the Efficiency web view show the share's unit, its token counts, and the reason when pricing is unavailable.
JSON token fields continue to report token counts.
The Efficiency web view always shows every section, row and column of its design, on the desktop and on the phone.
A figure without a value reads "Not available" and gives its reason in plain words on hover, key press and tap.
An incomplete figure carries the mark "partial" with its counts, and a figure that can never stand reads "does not apply".

#### Team extensions

The server operator may repeat `--portal-extension NAME=URL` on `teuet serve` to register team pages in display order.
Names are unique and contain up to 40 ASCII letters, digits, underscores or hyphens, starting with a letter or digit.
Each URL is an HTTP or HTTPS base without credentials, query or fragment.
Registration and page data stay outside the ledger and the remote API.
Only authenticated human members can read the ordered names at `/x/` and pages at `/x/NAME/` on the HTTP listener.
Viewer sessions and demo mode have no access.
The proxy forwards GET and HEAD paths and queries with the authenticated member's name in `X-Teuet-Member`.
It sends neither cookies nor authorization, accepts no upstream cookies or redirects, and limits each response to 4 MiB and eight seconds.
Only the proxied pages permit same-origin framing.
The portal shows Extensions after Insights only with registrations, opens the extension last used in this browser or the first when none was used, and links directly to `#/ext/NAME/path`.
With multiple pages the portal shows scrolling underline tabs beside “Team extension · Non-ledger data”, with the label below the tabs on phones.
With one page the name precedes the source label.
The parent supplies language and theme and fits the frame to its content so the portal page scrolls.
The first load shows the shared placeholder in the content area.
On a switch the current page stays visible until the next page loads.
An unavailable page shows a local Retry.
Registering an extension means trusting its code.
There is no sandbox.
The page can read and write as the viewing member, including approvals, and writes should follow an explicit click.

### 14.2 White-box rules
- K4 and K7 apply: missing data renders as "unavailable" with a reason.
- Every number drills down to the underlying event ids and artifact hashes.
- Freshness is shown.
  The natural bounds of K7 are a heartbeat or lease, a probe interval, or three scan intervals.
  Stale is visually distinct from current and from "unavailable", an estimate from a measurement.
- Views read a **versioned internal data contract**, version **6**, without a promise of external compatibility.
  Each value is `{value | unavailable(reason), freshness, basis ∈ {measured, estimated}, stale}`.

### 14.3 Redaction
Text for a viewer (§14.4) is redacted for private keys, bearer tokens, known secret prefixes, URLs, credential assignments, emails, local paths, IP addresses and internal hostnames.

### 14.4 Viewer demo mode
A `viewer` token (§9.2) lets an outsider watch the real UI read-only.
Every route outside its allowlist — every write, CAS objects and artifact contents, audit export, node/run routes, token/member admin — answers 403.
In every JSON response and SSE event a viewer receives, every string at any depth is redacted by the rules of §14.3, except IDs, handles, enum values and timestamps.

`teuet serve --demo` serves a whole process this way.
It opens its ledger strictly read-only (SQLite `mode=ro` plus `query_only(1)`, no migration), never takes the writer lock, runs no sweep, Git observer or outbox processing, and registers no node or run routes.
Every request is the one anonymous viewer; any other token is refused (401).
Entry (`POST /api/v1/auth/demo`) is rate-limited per client IP, requires a server-verified Cloudflare Turnstile token when `--turnstile-site-key`/`--turnstile-secret-file` are configured, and issues a 12 h session cookie without touching the ledger.
`GET /api/v1/auth/demo/config` says without authentication whether Turnstile is configured.

---

## 15. Weight budgets

| Budget | Limit | On breach |
|---|---|---|
| Core objects | A new object must remove more complexity than it adds | Reject it |
| Dossier states | ≤ 6 | No sub-states or phase machines |
| Failure classes | ≤ 8 | Forbidden-zone change |
| Kernel size | Observed by `make size`, not a gate | Review whether data-plane or plugin logic leaked into the kernel |

Non-goals that keep weight down: kernel sharding, message broker, cache cluster, workflow engine, multi-region; resident L2 sessions or shard rebalancing; periodic full audit; scheduled proposals; in-kernel merge queue; run phase labels; fine-grained conflict scopes; a backlog of work done outside items.

---

## 16. Open questions
1. Calibration of complexity tiers and initial defaults (Appendix A) from live data.
2. When, if ever, to stabilize the visualization data contract as an external protocol.
3. Per-vendor terms governing `team_pool` quota sharing.

---

## Appendix A: Defaults

"Who" column: **H** = human-only (forbidden zone); **Op** = operator flag; **Pol** = part of `policy_pack` (changed via proposal + human approval); **—** = fixed in code.

| Name | Default | Who |
|---|---|---|
| `auto_park_days` | 7 d (§3.3) | Pol |
| `l2_coalesce_window` | 60 s | — |
| L2 wakes | 2 per cause, and 8 in all per goal revision | — |
| L2 context cap | 64k tokens | — |
| Hot shard / merge-back | 15 active items / <5 for 24 h | — |
| Router exploration | 5% (5–10%) | Pol |
| `capability_half_life` | 14 d | Pol |
| `min_runs_for_auto_routing` | 30 per bucket | Pol |
| `router_step_cap` | ≤10% relative / hour | Pol |
| Router rollback trigger | >2× baseline (multiplier Pol), 7 d, n≥10 | Pol |
| Start tier / escalation | Per role (§4.3) | — |
| Review | On, 1 round (§4.4) | — |
| `other_vendor_wait_minutes` / `learned_routing` | 30 (0 default, -1 no end) / off (§4.3, §6.11, §9.10) | H |
| Failure classes | 8 fixed | H |
| Supervisor-first Ask window | 4 h | — |
| Detector thresholds | §5.1 | H (visibility) |
| `run_silent` threshold | 20 min | — |
| Delivery check wake | >30 min from first lease | — |
| Audit triggers | §5.2 | H |
| Finding cooldown / caps | 4 h per (dossier, category) / 10 non-P0 a day per L3, 3 an hour per shard | H |
| Hit window / precision target | 24 h / ≥0.8 | H |
| `blind_sample_rate` | 5% weekly, min 1 for a nonempty population, max 5 | H |
| Proposal trigger | ≥3 occurrences across ≥2 dossiers; a rule not followed twice | Pol |
| Rule proposals enabled at | 50 confirmed dossiers | Pol |
| Proposal cap / expiry | 3 / week; 14 d | Pol |
| Comparison | 7 d, 50/50 hash split, ≤2 changes at once | — |
| Shadow cold start | 2 weeks | — |
| Max global rules for each reader | 15 | H |
| Rule expiry | 30 d unmatched | Pol |
| Steer rate limit | 2 interrupting approach or goal corrections / 30 min / author / item (§7.1) | — |
| P1 digest interval | 4 h in the addressee's timezone (§7.4) | H (visibility) |
| Ask deadlines | auth 24 h; irreversible 24 h; tradeoff 48 h; acceptance 72 h | H (visibility) |
| Relayed deny window | 7 d | — |
| Relayed spot-check / weight | 10% / 0.5 | — |
| Probe interval | 10 min | Op |
| Dead-man wait / digest overdue | 15 min (`--max-unreachable`) / 25 h (§8.2) | Op / — |
| Heartbeat / lease TTL | 30 s (`--heartbeat-interval`) / 120 s | Op / — |
| Quota wait window / overdue grace | 30 min / 5 min (§8.5) | — |
| Retry of a closed pool without a known reset | random, at most 4 s (§8.5) | — |
| Budget thresholds | 70 / 85 / 100% of token and wall caps (§10.1) | H |
| Run / dossier cost reference | 3× / 5× tier median (n≥10), reported by `teuet calibrate` only | H |
| Team cap | none (optional reference level for views) | H |
| CAS / outbox retention | §11.3 / 30 d | — |
| Metric window W / defect window D | 28 d / 30 d | H |
| Min sample for ratios | 10 (§13.4) | H |

The policy pack also accepts thresholds for L2 wakes, L2 context (16k–128k tokens), review rounds and rework; they have no effect on the limits above.

### Calibration

`teuet calibrate` recommends a new value, one step away, only when the sample shows that the current default matters: at least 3 occurrences across 2 dossiers either hit the limit and confirmed after a human relaxed it, or continued after the outcome was already failure and spent measured cost.
Sample and evidence must each fall on at least 2 distinct UTC days.
Otherwise it reports `default not binding (n, p50, p90)`.
Forbidden-zone values stay report-only.

### Complexity tier derivation

L0 sums these points at creation: 0–1 is S, 2–3 is M, 4 or more is L.

| Signal | Points |
|---|---|
| Repository targets | 2 for each target beyond the first |
| Repository path hints | 1 per 3 distinct normalized hints, summed across targets and rounded down; an explicit whole-repository hint counts as 6, omitted hints as 0 |
| Dependency depth | 2 per edge in the longest upstream chain |
| Acceptance checks | 1 per 3 checks, rounded down |
| Intent goal text | 1 at 500 or more Unicode code points after trimming |

## Appendix B: Event catalog

The audit events the kernel writes.
An event states a fact once and does not repeat what another event or an artifact holds:
- The change `attempts` holds in `after` only the attempts that are new or have changed, and no `before`; the item holds the whole list.
  `dossier.retitled` holds the title and not the intent.
- `run.queued` of an auditor, coordinator, proposer or rule review names its brief by hash in `artifact_hashes`.
  The brief is an artifact of type `log`, and a run that replaces this one names the same.
  The event holds the text itself when there is no artifact store, the store fails or the secret scan would change the text.
  While the artifact cannot be read, the run stays queued and other runs are leased.
- Older events hold whole lists, intents and briefs.
  They stay as they are and are still read.

| Family | Events |
|---|---|
| Planning | `okr.entered`, `okr.priority_set`, `okr.edited`, `okr.closed`, `okr.reopened`, `okr.moved`, `okr.pruned`, `dossier.created`, `dossier.moved`, `dossier.retitled`, `dossier.folded`, `dossier.transferred`, `dossier.dependency_changed`, `dossier.first_set`, `limit.set`, `dossier.intent_revised`, `dossier.reopened` |
| Lifecycle | `dossier.state_changed`, `dossier.waiting_changed`, `dossier.auto_parked`, `dossier.steered`, `dossier.activity_recorded`, `dossier.awaited` |
| Steer | `steer.applied`, `steer.rejected_stale`, `steer.override_notified`, `steer.rate_limited` |
| Execution | `run.queued`, `run.leased`, `run.receipt`, `run.completed`, `batch.culprit`, `run.revoked`, `run.lease_lost`, `run.failover`, `attempt.recorded`, `rework.decided`, `rule.applied` (§4.2), `probe.flaky_noted`, `probe.post_merge_regression_disposed` (only in ledgers from before 0.11), `uncertainty.declared` |
| L2 / L3 | `l2.wake_requested`, `l2.woken`, `l2.decision`, `l2.result`, `l2.switched`, `l2.budget_exhausted`, `l3.escalated`, `l3.brief_generated` (once per policy version a supervisor's own brief carried), `l3_journal.set`, `host_l3.leased`, `hosted_l3.token_usage`, `supervisor.told`, `supervisor.word_closed`, `supervisor.read_item` (`teuet show`) |
| Artifacts & verdicts | `artifact.recorded`, `artifact.linked`, `artifact.scan_blocked`, `artifact.expiry_requested`, `artifact.expired`, `verdict.recorded`, `verdict.rejected_provenance`, `verdict.denied` |
| Asks & inbox | `ask.opened`, `ask.routed_to_owner`, `ask.answered`, `ask.timed_out`, `ask.withdrawn`, `inbox.aggregated`, `inbox.pushed`, `inbox.push_requested`, `inbox.push_failed`, `digest.sent`, `digest.relayed_sent` |
| Side effects | `side_effect.requested`, `side_effect.fence_rejected`, `side_effect.committed`, `side_effect.submitted`, `side_effect.outcome_unknown`, `publication.comments`, `path_claim.claimed`, `path_claim.released`, `shard.locked`, `shard.released`, `alert.opened`, `alert.resolved` |
| Audit | `detector.alert`, `detector.started`, `finding.opened`, `finding.acknowledged`, `finding.acted`, `finding.dismissed`, `finding.noted` (§5.3), `blindsample.selected`, `blindsample.reviewed`, `eval_case.recorded`. Active corrections carry `detail.active_correction` on events including `steer.applied`, `verdict.recorded`, `policy.promoted` (for a person's rule), and `rule.repeated` (§13.1) |
| Evolution | `router.updated`, `router.rolled_back`, `proposal.created`, `proposal.stage_changed`, `proposal.expired`, `policy.promoted`, `policy.rolled_back`, `rule.repeated`, `shadow.recorded`, `forbidden_zone.blocked` |
| Cost | `budget.set` |
| Team | `token.issued`, `token.revoked`, `member.updated`, `member.joined`, `grant.created`, `grant.revoked` |
| Reliability & nodes | `node.registered`, `node.retired`, `node.declaration_changed`, `node.lost`, `node.recovered`, `probe.result`, `pool.probe_recorded`, `pool.available`, `pool.unavailable`, `pool.circuit_opened`, `pool.circuit_closed`, `deadman.alert` |
| Observation | `repository.registered`, `repository.ref_bound`, `repository.scanned`, `observation.recorded`, `defect.reported`, `branch.checks` (§12.4) |
