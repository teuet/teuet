# `teuet` Specification

| | |
|---|---|
| **Status** | Draft — companion to `DESIGN.md` |
| **Scope** | Normative behavior of the `teuet` kernel, its loops, and its contracts |
| **Project name** | `teuet` |
| **License** | Apache-2.0 |

`DESIGN.md` explains *why* the system is shaped the way it is, with figures. This document records *what* a conforming implementation does: objects and fields, state transitions, protocols, algorithms, invariants, and every default. Where the two disagree, this document is authoritative for behavior and `DESIGN.md` for intent.

---

## 0. Status and conventions

### 0.1 Normative language
The key words **MUST**, **MUST NOT**, **REQUIRED**, **SHALL**, **SHALL NOT**, **SHOULD**, **SHOULD NOT**, **RECOMMENDED**, **MAY**, and **OPTIONAL** are to be interpreted as described in RFC 2119 and RFC 8174 when, and only when, they appear in all capitals.

### 0.2 Conventions
- Field schemas are logical, not DDL. Types: `id` (opaque string), `ts` (UTC timestamp), `dur` (duration), `sha256` (lowercase hex content hash), `enum{…}`, `ref<Obj>` (id of another object), `[]T` (list), `T?` (nullable).
- Every numeric threshold in this document is a **default** unless stated otherwise. All defaults are collected in **Appendix A** together with who may change them. Values marked *forbidden zone* (§6.10) MUST NOT be changed by any automated process.
- "Kernel" always means the L0 platform layer (§1.1). "Agent" means any model-driven actor (L1, L2, L3 sessions, auditor, proposer).
- Section references like §4.3 are internal to this document.

### 0.3 Conformance
An implementation conforms if it implements the five core objects (§2), the dossier lifecycle (§3), the kernel invariants (§1.3), the side-effect fencing protocol (§4.10), the conflict protocol (§7.1), the forbidden zone (§6.10), and the metric definitions (§13). Everything else is RECOMMENDED behavior with configurable defaults. A statement marked "(not yet implemented)" is outside conformance until it ships.

---

## 1. Concepts and glossary

### 1.1 Layers

| Layer | Who / what | Model calls | Responsibility |
|---|---|---|---|
| **Human** | A team member | — | Enters Objectives and Key Results (OKRs), sets Objective priority, answers Asks, issues verdicts and corrections. |
| **L3 supervisor** | Each human's *own* agent session, usually; a node may also host one for a member under an epoch-fenced lease (§8.3) | Yes | Decomposes KRs into dossiers and their DAG; handles escalations, audit summaries, and conflicts; relays the human's verdicts with message references. |
| **L2 coordinator** | Stateless wake function keyed by an O/KR shard | Yes, budgeted | Handles rework routing, ambiguity, and cross-dossier coordination. Off the fast path. |
| **L1 worker / reviewer** | One run in one sandbox | Yes | Workers produce artifacts and reviewers critique them. |
| **L0 kernel** | Deterministic service | **Never** | Sole state writer: objects, scheduling, leases, budgets, conflict checks, inbox routing, detectors, genome distribution. |

L0–L3 are responsibility labels. Every action is attributed to a concrete **principal** (a human, an L3 session, a run, a node) via its token (§9.2).

### 1.2 Glossary

| Term | Definition |
|---|---|
| **Objective (O) / Key Result (KR)** | Human-entered planning records forming a tree. Not core objects. Each O carries an **Objective priority** (O-priority) rank used under resource contention (§7.3) and an **`emergency`** flag (bool, default false, human-only) marking P0 work for humans. Emergency work is dispatched ahead of every ranked Objective (§7.3). Every O, KR, and Dossier also carries a creation **ordinal** (monotonic within its parent scope, never reused) and an L0-derived **handle** `O{n}` / `O{n}.KR{m}` / `O{n}.KR{m}.W{k}` that priority reordering never changes (only a move below does), plus an optional owner-set lowercase **alias**; the raw ID stays the key and the CLI accepts a handle or alias wherever it takes an ID. |
| **Dossier** | The unit of work: one work item = one dossier, owned by exactly one KR. |
| **Run** | One execution by one actor in one role. |
| **Artifact** | Content-addressed output (design, commit, receipt, plan, log). |
| **Verdict** | Approve / reject / modify judgement on an artifact hash, with provenance. |
| **Ask** | A request that requires a human. Exactly four kinds (§2.5). |
| **Steer** | An *event* (not an object) by which a human or L3 directs a dossier (§2.7). |
| **Genome** | Versioned configuration (not an object): `router_state` + `policy_pack` (§6.1). |
| **Fast path** | Ready dossier → kernel dispatch → node → verifier/merge → probe → `confirmed`, with no L2 involvement. |
| **Confirmed** | The only completion state that counts in metrics. |
| **Active correction** | A human-originated intervention that was *not* solicited by an Ask (§13.1). |
| **Shard key** | `O:<id>` or `KR:<id>` (optionally `#<bucket>`), the unit of L2 mutual exclusion. |
| **Lease epoch** | Monotonic fencing token issued with each lease (§8.3). |
| **Meta overhead** | Cost of L2 + audit + harness evolution, as a share of total cost. |
| **L3 brief** | Kernel-generated, deterministic summary that lets a human resume their L3 in a fresh session. |

### 1.3 Kernel invariants
- **K1 — Single writer.** All state mutations go through the kernel. No other component writes state tables.
- **K2 — Determinism.** The kernel MUST NOT call a model. Every kernel decision is reproducible from stored state and configuration.
- **K3 — Transactional audit.** Each state mutation, its audit row, and its outbox row MUST commit in the same transaction.
- **K4 — State is computed once.** Dashboards, CLI, and plugins MUST NOT derive object state; they read kernel-computed state.
- **K5 — No secrets.** The kernel MUST NOT store vendor or repository secrets (§9.1).
- **K6 — Stale writes are rejected.** Any receipt or mutation carrying a stale lease epoch or stale `base_rev` MUST be rejected (§7.1, §8.3).
- **K7 — Missing is not zero.** A missing measurement MUST be represented as unavailable with a reason, never as `0`. A measurement that exists but is older than its reading's natural freshness bound (a heartbeat/lease TTL, probe interval, or similar existing interval; §14.2) MUST be marked stale rather than shown as current; a reading with no such bound is never stale.

### 1.4 Context model
Durable memory lives in the ledger (dossiers, attempts, artifacts, verdicts), never in a model's context window. Each layer's context therefore follows the shape of its work:

| Actor | Context lifetime | Context size | Model choice |
|---|---|---|---|
| L0 kernel | — | — | No model |
| L1 worker / reviewer | One run | Sized to the task: brief + attempt summary + workspace | Router-selected per task (§4.3) |
| L2 coordinator | One wake; rebuilt from the ledger every time | **Short and hard-capped** (§4.2) | Router-selected per the model-role tier policy (§4.3), short context. Wakes are rare and high-leverage, so per-wake quality beats per-wake cost; cost is bounded by wake budgets and the context cap, not by a weak tier. |
| L3 supervisor | Long-lived (the human's own session) | Kept small by consuming kernel-generated summaries and L3 briefs, never the raw event stream; the session can be replaced at any time via a fresh brief (§7.6) | The human's choice |
| Auditor | One audit run | Bounded to the triggering dossier and its direct dependencies | Different vendor from the audited work |
| Proposer | One offline batch | Bounded to the signal cluster | Router-selected |

A long context window is therefore never a design requirement. Any actor whose context grows with fleet size or elapsed time indicates a design defect.

---

## 2. Data model

Exactly five core objects exist. Adding a sixth REQUIRES removing one (§15).

### 2.1 Dossier

| Field | Type | Notes |
|---|---|---|
| `id` | id | |
| `kr_id` | ref<KR> | Exactly one. |
| `owner` | principal (human) | Resolves contested steers (§7.1). When an L3 with a registered token owner creates a dossier, L0 sets `owner` to that human regardless of the requested owner; an L3 without a registered token owner keeps the requested owner. Delegated approvals also cover older dossiers whose `owner` is the grant's grantee. |
| `rev` | int | Monotonic; incremented by every state-mutating change. Target of `base_rev` CAS. |
| `intent` | object | `{intent_rev:int, goal:text, acceptance:[]Check, sha256}`. A change creates a new `intent_rev` and hash; no approval is required. |
| `acceptance[].Check` | object | `{id, kind:enum{probe,mutation,human}, spec, required:bool, fail_on_base:bool}`. `mutation` is opt-in, requires exactly one repository and a parseable spec, and a required mutation passes like a probe. The kind `spot_check` was removed and is refused; an older list that carries one is still shown, and a required one needs human approval. `fail_on_base` is valid only on a `probe` check of an item with exactly one repository; before the merge the verifier runs the probe on both the protected branch and the delivery, passing only when base fails and delivery passes — a base that already passes fails verification with a reason, and a base commit the verifier cannot obtain is inconclusive, never pass. After the merge there is no base: the probe runs on the merged commit alone and that result decides. Absent, it defaults to `false` and the probe checks only the delivery (§4.11). |
| `complexity_tier` | enum{S, M, L}? | L0 stores the creator's tier when supplied and derives it otherwise (Appendix A). Routing (§4.3) and predictability (§13.2) use it. Older dossiers may lack a tier. |
| `task_type` | string? | Routing context (§4.3). `requirement` and `design` mark an item filed so another item can depend on its plan/design note (§14.1); no other value is structured. |
| `tags` | []string | Routing context (§4.3). |
| `depends_on` | []ref<Dossier> | DAG; MAY cross KRs, Os, and repositories. A cycle MUST be refused with its path. A dependency holds the start, or only the merge (`merge_after`), until the named item is `confirmed`. The wait names the dependency and its state, in `secondary_detail` beside a more urgent one. |
| `repo_targets` | []{repo_id, branch?, paths_hint?, place?, publishes?} | MAY list multiple repositories. Every supplied `repo_id` must name a registered repository. `branch` is the branch the item lands on in that repository; a short name means `refs/heads/<name>`, and any number of items can name the same one. L0 refuses a fleet branch, a branch on an external place, and a branch missing from the repository's target list (§4.10). When that list is empty, L0 refuses a branch that the last scan did not find; before the first scan it accepts any. An item that names a branch never lands on main instead. An item keeps its branch: no steer changes it. When the list is absent at creation, L0 sets it to the only registered repository with a checkout, refuses the item when several have one, and leaves it empty when none has; a claimed commit names its own repository. An explicit empty list (`--no-repo`) means the item has no outside target: it delivers a `bundle` (§2.3), ends with its review and checks, and the item view reports `no_target`. `fail_on_base` and `mutation` checks are refused for it, because they need a base. An external place (§4.10) is the only target of its item, which delivers a `bundle` under the same limits. L0 sets `place` to its name and `publishes` when the place has a publisher; without one the item is an operation. |
| `min_model_tier` | enum{low, mid, high, strong}? | Floor for worker model tier (§4.3). |
| `required_capabilities` | []string | Hard filter (§4.3). An entry is a node capability, a runtime name (`codex`), a runtime and model (`codex/gpt-6.2-sol`), or either runtime form with a leading `not:` (`not:codex`, `not:codex/gpt-6.2-sol`). A list that contradicts itself (`codex` with `not:codex`) or has an empty part is refused at creation and on a steer. A runtime name is not a vendor: two runtimes can serve models of one vendor, so `not:` exclusions keep naming runtimes, while review and audit vendor checks compare each pool's declared `vendor` (defaulting to its runtime name), judging the author by the pool of the run that made the reviewed delivery or by its runtime name if that pool is gone. A `goal_acceptance` steer may replace or clear it. |
| `state` | enum{open, running, delivered, confirmed, parked, cancelled} | §3. |
| `waiting_on` | enum{none, deps, node, quota, budget, l2, l3, human, time, external}? | Derived by kernel for visibility. |
| `attempts` | []Attempt | Structured attempt history (§4.6). |
| `rework_count` | int | Counts only budget-consuming failures (§4.5). |
| `approach` | text? | Current hypothesis. A redesign or patch brief replaces it (§4.5). |
| `priority` | int? | Dossier steer priority (non-negative; lower numbers come first within the Objective, §7.3). Distinct from Objective priority. |
| `policy_pack_ver` | version | **Pinned at creation** (§6.6). |
| `budget` | {tokens_cap, cost_cap, wall_cap} | Dossier caps (§10.1): an exhausted `tokens_cap` or `wall_cap` holds new runs, so L0 refuses one that is not greater than 0 at creation; `cost_cap` is an observed reference only. |
| `park_reason` | {kind, text, reactivate_when?}? | Required when `state=parked`. |
| `delivery` | {artifact_sha256, intent_rev, delivered_at}? | Set at T3. |
| `confirmed_at` | ts? | Set at T4. |
| `confirm_basis` | enum{probe, human}? | T4 records `probe` for verifier evidence alone and `human` for human approval (§3.4). |
| `created_by`, `created_at`, `last_event_at` | | `last_event_at` drives auto-park. |

A delivered item without a required check reports `human` with a reason once only a person's approval (T4) is left: after its review and, when it has one, its merge or publication.

A timed park reports `time` with the park reason and UTC reactivation instant. A park with kind `external` names an outstanding external check in its reason text. External checks report `external`. A known dependency, quota, or decision hold takes precedence and the wait view carries the outside cause in `secondary_detail`.

Invariants: **D1** a dossier belongs to exactly one KR. **D2** creation and changes to references reject unregistered repositories and nonexistent dependencies. **D3** `confirmed` and `cancelled` are terminal. **D4** a dossier never has phase states or phase labels; progress semantics live in `intent_rev` and `attempts`. **D5** a dossier is the one sub-task for one goal: every worker attempt, retry, and scope correction against that goal is an attempt or intent revision of the *same* dossier, never a new one; a `goal_acceptance` steer (§2.7) corrects targets, checks and dependencies in place in any non-terminal state. A new dossier is filed only for a different goal, or for post-confirmation follow-up work (linked via `depends_on`).

L0 computes the tier once at creation. The `dossier.created` audit event records `complexity_basis` in `detail.changes` as `declared` or `derived`.

### 2.2 Run

| Field | Type | Notes |
|---|---|---|
| `id`, `dossier_id?` | | `dossier_id` is null only for system-scoped runs (auditor sampling, proposer). |
| `role` | enum{worker, reviewer, coordinator, auditor, proposer, verifier, merge} | `verifier` and `merge` are deterministic (no model). |
| `runtime`, `model`, `model_tier`, `pool_id` | | Chosen when a node leases the run (§4.3); a queued run has none of them. The selected effort supplies the run tier when present. A `verifier` or `merge` run has none of them after the lease either. |
| `node_id` | ref | |
| `lease_epoch` | int | §8.3. |
| `router_state_ver`, `policy_pack_ver` | version | Actual exposure, recorded per run (§6.6). |
| `intent_rev` | int | Intent revision the run was briefed on. |
| `tokens`, `cost`, `cost_basis` | | `cost_basis ∈ {measured, estimated}`. |
| `started_at`, `ended_at` | ts | |
| `outcome` | enum{succeeded, failed, cancelled, lease_lost, outcome_unknown} | |
| `failover_from?` | ref<Run> | The run this one replaces after a quota, auth or environment failure. The lease reads the pool and node to avoid from it. |
| `provenance?` | enum{audit, steer, rework, scheduled} | Why this run exists; `audit` blocks re-audit loops (§5.4). |
| `session_id` | string | Set outside the audit log by the first heartbeat that carries it, or prefilled as a resume hint (§8.7); the adapter's actual runtime session once confirmed by receipt. |
| `resume_node_id?`, `resume_run_id?`, `resume_brief_delta?` | | A resume hint copied from a predecessor run (§8.7); empty means no hint. |

Invariant **R1**: a run carries no phase label. **R2**: L2 and auditors are runs and are accounted like any other run.

### 2.3 Artifact

| Field | Type | Notes |
|---|---|---|
| `sha256` | sha256 | Computed over `<type>\0<schema_ver>\0<body>`; excludes ids and timestamps. Primary key. |
| `type` | enum{plan, design, patch, commit, test_receipt, bundle, acceptance_receipt, review, log, contract, other} | A `bundle` is the delivery of work that produces no commit: its body is the JSON list of its files sorted by path, each with `path`, `size`, `sha256` of the plain content and `artifact_sha256` of the stored `other` artifact. Files are stored unredacted or the bundle is refused. The same bundle counts as a new delivery only under T3 (§3.2). |
| `schema_ver` | int | |
| link | record | An artifact has no `run_id` or `dossier_id` column. Association is a separate link (`artifact_sha256`, `dossier_id`, `intent_rev`, `run_id?`, `observation_id?`). Unclaimed observed content has no link until claimed (§4.8). |
| `cas_ref` | uri | Location in CAS (§11.3); the kernel stores only hash and metadata. |
| `size`, `retention_class` | | |
| `secret_scan` | enum{clean, redacted, blocked} | MUST be `clean` or `redacted` before storage is acknowledged (§9.5). |

Invariant **A1**: artifacts are immutable. There is no automatic invalidation chain between parent and child artifacts.

### 2.4 Verdict

| Field | Type | Notes |
|---|---|---|
| `id`, `artifact_sha256`, `dossier_id` | | |
| `decision` | enum{approve, reject, modify} | A reviewer’s receipt-bound verdict records its final disposition. A matching reviewer’s `modify` requests changes (§4.4). |
| `severity?` | enum{P0, P1, P2, P3} | For reviewer verdicts (§4.4). |
| `reason` | text | Free text. |
| `production_scenario?` | text | An advisory agent `reject` at `P0`/`P1` blocks only when this field is non-empty (§4.4). An absent scenario is recorded and does not block. |
| `provenance` | enum{human, human-relayed, l3-delegated, agent} | See below. |
| `principal` | principal | Token identity of the writer. |
| `source_msg_id?` | string | REQUIRED for `human-relayed`. |
| `quote?` | text | Human's verbatim words; REQUIRED for `human-relayed`. |
| `grant_ref?` | ref | Pre-authorization entry; REQUIRED for `l3-delegated`. |
| `spot_checked` | bool | Whether a relayed verdict was sampled and verified (§7.5). |
| `denied_at?` | ts | Set when the human denies a relayed/delegated verdict. |
| `idempotency_key` | string | |

Provenance kinds:

| Provenance | Written by | Requirements |
|---|---|---|
| `human` | Human token, via the dashboard or the CLI | — |
| `human-relayed` | L3 token | `source_msg_id` checked by `teuet watch --verify-message` before the write is accepted (§7.5, §12.1), and verbatim `quote`. The notifier does not verify messages. |
| `l3-delegated` | L3 token | `grant_ref` to a human-authored authorization grant covering the decision, repository, and item. Scope `verdict` or `verdict:<decision>` records a delegated verdict that never closes an item. Scope `acceptance` or `acceptance except <name>,<name>` lets an `l3-delegated` approve satisfy required `human` checks and close merged items, excluding listed task types or tags. |

Authorization grants are created and revoked only by a human; only a human can widen authority, and repository limits, expiry, and revocation apply to every scope. An `acceptance except <name>,<name>` grant rejects an empty or malformed exclusion list at creation. Whatever a grant says, items classified as `irreversible` by `DeriveRisk` (task types `deploy`, `migration`, `release`, `publish`, `purchase`, or an irreversible side effect) and `authorization` or `irreversible_risk` Asks always stay with the human. A delegated acceptance approval is recorded with `provenance=l3-delegated` and no `human_intervention` mark, names the L3 principal and grant in the item view and confirmation evidence, appears in the daily delegated-verdict digest, and remains deniable by the owner within 7 days (§7.5). The same grant conditions let the L3 close a post-merge regression Ask with `no_action` or `file_fix_forward`, or answer a `rework_cap` Ask with `retry` at most twice per goal revision (§4.5).
| `agent` | Run token | Reviewer, auditor, or verifier output. |

Invariant **V1**: only a human token can produce `provenance=human`. **V2**: a verdict whose provenance requirements are unmet MUST be rejected, not downgraded silently.

### 2.5 Ask

| Field | Type | Notes |
|---|---|---|
| `id`, `kind` | enum{authorization, irreversible_risk, product_tradeoff, field_acceptance} | No other kinds. |
| `addressee` | principal (human) | Dossier owner unless routed otherwise. |
| `dossier_ids` | []ref | Multiple when aggregated by root cause. |
| `root_cause_key?` | string | `(cause_kind, cause_ref)`; drives aggregation (§7.4). |
| `question`, `options` | | |
| `deadline` | ts | |
| `timeout_default` | enum{park, route_to_deputy, keep_waiting, take_fallback} | Opening an Ask accepts `park`, `keep_waiting`, or `route_to_deputy`. `take_fallback` is not accepted on open. A stored `take_fallback` times out by escalating to L3; it never approves and never executes an option. `approve` is not a timeout value. |
| `tier` | enum{P0, P1, FYI} | §7.4. |
| `state` | enum{open, answered, timed_out, withdrawn} | |
| `answer_verdict?` | ref<Verdict> | |

Invariant **Q1**: authorization and irreversible actions are never executed by timeout.

When an item is confirmed or cancelled, L0 withdraws in the same transaction, with reason `obsolete`, every open or timed-out Ask whose items have all ended, except a `relayed_spot_check:` Ask and an Ask about a side effect whose outcome is still unknown. The maintenance sweep applies the same rule to Asks opened before their items ended; an Ask opened afterwards stays.

Callers of `OpenAsk` (humans, L3s, and runs) may not open an Ask with a kernel-reserved `root_cause_key` prefix (`relayed_spot_check:`, `consolidate_intent_revision:`, `rework_cap:`, `l2_wake_budget_exhausted:`, `escalate_intent:`, `fix_forward_no_new_test:`, `platform_refused:`, `post_merge_regression:`, `outcome_unknown:`, `credential_invalid:`, `upgrade_available:`, `upgrade_rollback:`, `l3_attention:`, `merge_scope_rejected:`, `merge_retry_limit:`, `l2_unavailable:`); only L0 opens those Asks. The two exceptions are `human_context_escalation:` and `side_effect_authorization:`, which callers may open subject to escalation and authorization validation.

A supervisor-first Ask keeps its human addressee. The Ask projection exposes how long it has been with the supervisor (`supervisor_since`, the opening time) or why it went to the owner (`owner_reason`). L0 records the first route to the owner as `ask.routed_to_owner`; subsequent presence changes leave that route in place.

### 2.6 Relations
- O 1—n KR 1—n Dossier; Dossier n—n Dossier via `depends_on`.
- Dossier 1—n Run; Run 1—n Artifact; Artifact 1—n Verdict.
- Ask n—n Dossier; every steer attaches to exactly one dossier. A steer whose target is a KR (planning steers) is not yet implemented.
- Audit findings (§5.3) and unclaimed-work items (§4.8) are records attached to dossiers or to the observation stream; they are not core objects.

#### 2.6.1 OKR restructuring
Humans and L3 (never runs, nodes, or the kernel) may reorganise the tree; each command is one audited event written in the same transaction as the change (K3).
- `objective edit <O> --title`, `kr edit <KR> --title`: rename (`okr.edited`).
- `objective close|reopen <O>`, `kr close|reopen <KR>` (`okr.closed`, `okr.reopened`): a closed Objective, with its KRs, and a closed KR leave the active Goals and Board lists and appear in the `closed` group of the Goals view. Closing is rejected with a reason listing every open, running, or delivered dossier beneath it. New dossiers, moved KRs, and moved dossiers cannot target a closed Objective or KR.
- `kr move <KR> --objective <O>` (`okr.moved`): the KR takes the next KR ordinal under the target Objective, and its dossiers' handles follow.
- `okr prune [--apply]` (human or L3 only; `okr.pruned`): lists (default) or removes a closed Objective or Key Result that is otherwise permanently stuck in the `closed` group. A closed Key Result qualifies when every dossier it currently holds, if any, is `cancelled` and named by no open Ask, finding, or alert — a confirmed or delivered dossier always blocks it, and an open or running one already blocked closing the KR in the first place, so only all-`cancelled` (including none at all) ever qualifies. A closed Objective qualifies when every Key Result under it qualifies too, so removing both together never orphans a live Key Result. Removing such a Key Result also removes its cancelled dossiers and every row that exists only because of them — runs, probe results, artifact links, steers, side effects, and any already-closed Ask or finding that named only this dossier — so the delete needs no new schema beyond dropping the one foreign key (on `audit_events.dossier_id`/`outbox.rev_dossier_id`) that would otherwise block it; audit history is untouched (K3, §11.2), it simply stops resolving by dossier id, the same way a pruned Objective or Key Result's history already stops resolving by entity id. The removal's audit event carries the handle, the title, and the ids and titles of every dossier removed with it, so that history survives in the log even once every one of these records is gone; each removed dossier also gets its own paired removal event. This also prunes a shell whose dossiers were long ago moved to the current OKRs: the event also carries those dossiers' ids (from the `dossier.moved` trail), without needing any of them to still exist. Idempotent: a removed record cannot be found again, so a second run is a no-op.

Objectives and Key Results accept an optional member `owner` and calendar `due_on`.
Key Results also accept optional `target_value` and `current_value` as single-line text
of up to 120 characters. People set these fields, and a Key Result owner's L3 may
also update its current value. Changing or clearing a set owner or date requires a
reason. Existing create and edit events record the actor, time, changes and reason.

Items keep only their own date and otherwise read the current Key Result date.
L0 marks due dates through three calendar days ahead as due soon and dates before
today as overdue, using the effective owner's time zone or UTC without one.
A set Key Result owner takes precedence over the owner derived from its open items.
Closed goals and finished items carry no due status. Maintenance keeps one open
overdue alert per ID and resolves it when the date moves, the item ends or the goal
closes. Inheriting items rely on the Key Result alert, which reports its open item
count. Alerts for overdue records without an owner go to `operator`.
Work shows configured owners, dates and values on goal headers and effective dates
on item rows and pages. It displays L0's due status in words and labels inherited
item dates. Unset fields add nothing to the view.

#### 2.6.2 Display state (KRState and ObjectiveStatus)
Progress and status are L0-computed read-model fields, never stored, derived fresh on every read (K4):
- `KRState ∈ {achieved, paused, in_progress, landed_open, no_work}` (`BoardKR.State`). First match wins: a closed
  KR is `achieved`; else a paused KR is `paused`; else a KR with no non-cancelled dossier is `no_work`; else a KR
  whose landed count equals its scope is `landed_open` (every item landed, the KR itself not yet closed); else
  `in_progress`.
- `ObjectiveStatus ∈ {in_progress, idle, next, done}` (`BoardLane.Status`, `ObjectiveProgress.Status`). A closed
  Objective is `archived` regardless of its Key Results. Of the open ones: `done` holds at least one Key Result
  and every one is achieved; `in_progress` has a dossier open, running, or delivered; `idle` has nothing in
  flight but at least one non-cancelled dossier (work landed, no Key Result closed yet — distinct from "not
  started"); `next` has nothing in flight and no non-cancelled dossier at all. Board lanes sort `in_progress`,
  `idle`, `next`, `done`.
- `dossier add --title "…"` sets an optional title (at most 80 runes) on the intent; row titles use it, else L0 derives one from the goal (first markdown heading, else the first short line that does not open with a `(` or `[` context prefix). `dossier retitle <D> --title "…"` (human/L3, `dossier.retitled`, same transaction) changes it without a new intent revision: title is presentation, not acceptance, and is not part of the intent hash.
- `dossier move <D> --kr <KR> [--base-rev N]` (`dossier.moved`, bumps the revision; stale `base_rev` is rejected, K6): rebinds a dossier in any state to another KR; it takes the next W ordinal there. Leases, path claims, runs, and evidence are untouched. The dossier view lists each move (`moves`: from, to, when, who).
- Every handle replaced by a move stays in `former_handles` and keeps resolving to its entity, so old links and notes stay valid. Ordinals are monotonic per parent and never reissued, including ones vacated by a move. Goals, Board, Now, Mine, and Team read the current binding, so KR progress counts follow a move.
- HTTP (planner principals): `POST /api/v1/objectives/{id}/edit|closed`, `POST /api/v1/key-results/{id}/edit|closed|move`, `POST /api/v1/dossiers/{id}/move`.

### 2.7 Steer (event schema)

| Field | Type | Notes |
|---|---|---|
| `steer_id` | id | |
| `dossier_id` | ref | |
| `author` | principal | Human or L3 session. |
| `on_behalf_of?` | principal (human) | When an L3 relays a human. |
| `source_msg_id?` | string | As for verdicts. |
| `kind` | enum{append_only, state_mutating} | |
| `scope` | enum{info, goal_acceptance, approach, priority, park, cancel, reactivate} | `info` ⇔ `append_only`; all others are `state_mutating`. |
| `base_rev` | int | REQUIRED for `state_mutating`. |
| `overrides?` | []steer_id | Set when knowingly superseding another author's mutation (§7.1). |
| `payload` | object | Scope-selected; see §2.1. A `goal_acceptance` payload carries the new `intent` (goal and `acceptance` checks; the title is kept unless given), or omits it to keep goal and checks and change only `min_model_tier` or `required_capabilities`. A payload with routing fields and without `intent`, `repo_targets`, or `depends_on` changes routing only. L0 keeps the intent revision, delivery, and evidence. A payload that carries both intent and routing remains a goal steer. A `goal_acceptance` payload MAY also carry `repo_targets`, replacing the dossier's current repository targets and `paths_hint` in the same revision (§2.1, D5), `min_model_tier`, which sets the worker tier floor to `low`, `mid`, `high`, or `strong`, clears it with `none`, and preserves it when omitted, and `required_capabilities`, which replaces the required capability list, clears it with an empty list, and preserves it when omitted. It MAY also carry `depends_on`, which replaces the dependency list under the rules of §7.3, clears it with an empty list, and preserves it when omitted. A change to the goal text clears the approach in the same revision. A `priority` payload sets the dossier's non-negative integer `priority` (lower numbers come first within the Objective, §7.3). |
| `unsolicited` | bool | Computed by the kernel. Default true. False only when the steer cites an open Ask addressed to the author, inside that Ask's window, whose dossiers include this one. Feeds *active correction* (§13.1). |
| `live?` | bool | `info`-only: `teuet say <dossier> <text>` (the same ledger write a node attach input uses) marks the note for live delivery rather than history only. `target_run_id` names the dossier's active worker run at send time, or nothing if there is none. Delivery, any reply, and `delivered_at`/`reply` are unaudited, like a run's `last_event_at` (§8.3): a node pulls its active leases' pending notes on its own heartbeat cadence and hands each to its runtime adapter's optional `inject` operation (§12.2) when the adapter declared it; otherwise, or once the run ends first, L0 folds the note into the dossier's next run brief and marks it delivered itself. Either way the reply (if the adapter gives one) rides the ordinary run stream and shows beside its message in the dossier's Detail view. |

`teuet route <item> [<entry>...] [--tier <tier>|none]` uses the same payload. The supplied entries replace the list, and a single `none` clears it. Omitted entries and tier retain their current values. The command reads the item revision and retries once after a stale response if routing is unchanged. It reports the old and current routing.

Routing changes replace incompatible queued bindings immediately. Unbound queued runs use the new routing at lease time. Leased runs finish the round by default and their deliveries count on the current intent revision. A goal revision replaces outdated queued work and immediately ends outdated reviews. A leased worker can finish its round, and its receipt settles the run without delivering on the new revision. The next worker resumes the prior session or worktree when available, with the changes between intent revisions in its brief. Use `--now` with `teuet route` or `teuet steer` to end affected leased runs immediately. Both commands report ended runs and runs continuing through their current round. Platform refusal, account failure, cancel, and park still end affected work immediately.

---

## 3. Dossier lifecycle

### 3.1 States
`open`, `running`, `delivered`, `confirmed` (main path); `parked`, `cancelled` (side states). There is no phase state machine.

### 3.2 Transition table

| # | From | To | Trigger | Guards |
|---|---|---|---|---|
| T1 | — | open | Dossier created (L3 decomposition, human, or claimed unclaimed work) | Valid KR; DAG acyclic; `policy_pack_ver` pinned. |
| T2 | open | running | Kernel dispatch | No dependency holds the start; the dossier's token and wall-time caps have headroom (§10.1); at least one eligible node/runtime (§4.3); KR/shard not paused. |
| T3 | running | delivered | Delivery observed | A `commit` or `bundle` recorded by a run with a valid lease epoch, an observed `commit` that is claimed, or content changed on an external system (§4.10). A stale epoch is rejected. An item with a checkout takes only commits, one without (no target, or an external place, §4.10) only bundles: L0 rebuilds the manifest from the receipt's `bundle_files`, and refuses a different hash, a file missing from the receipt's artifacts, and a bundle already delivered on this `intent_rev`, whose old evidence would count again. An approval belongs to the content: a bundle that was approved, never rejected, and replaced by another delivery since is accepted again and gets a new review. An observed commit does not deliver an item without a repository. |
| T4 | delivered | confirmed | Acceptance satisfied | Required `probe` and `mutation` checks pass on the current `intent_rev` (verifier evidence). A required `human` check, or a delivery with no required check, needs a `human` or `human-relayed` approve on the delivery artifact, or an `l3-delegated` approve under a valid `acceptance` grant covering the item (not excluded, not `irreversible`, and with no open `authorization` or `irreversible_risk` Ask). An `l3-delegated` approve under `verdict` or `verdict:<decision>` does not confirm. Code and configuration, and anything `irreversible`, also need a required command check, which an approval cannot replace; a human's own commit is exempt. Files of an item without a checkout are no code, so an approval alone confirms them unless the task type or a side effect is `irreversible`. When only that check is missing, the item waits on `human`, and the answer to an approval names the command that adds it. |
| T5 | delivered | running | Acceptance failed | Before the merge, a required `probe` or `mutation` fails a second time on the delivery (the first failure only queues one more verification) or a scoped regression (§4.11); a `human` / `human-relayed` / `l3-delegated` reject; or an agent `P0`/`P1` reject with `production_scenario` (§4.4). Enters rework (§4.5, which also covers failures and rejects after the merge). An inconclusive probe stays `delivered` and wakes L2 (§4.2). |
| T6 | open, running, delivered | parked | Park steer; Ask timeout with `park`; auto-park (§3.3); environment circuit breaker (§4.5) | `park_reason` recorded. Active leases revoked (epoch++). |
| T7 | parked | open | `reactivate` steer, or `reactivate_when` condition met | Re-enters dispatch evaluation. |
| T8 | open, running, delivered, parked | cancelled | `cancel` steer (state-mutating, CAS), or `cancel` answered on a hold Ask (§4.5) | Active leases revoked. A later side-effect check rejects a parked, cancelled, or confirmed dossier (§4.10). |

Additional rules:
- An intent revision that changes the intent hash on a `delivered` dossier ordinarily moves it to `running`. Run handling follows §2.7. Acceptance evidence is scoped to the current `intent_rev`, so prior probes and verdicts do not carry forward.
- A `confirmed` dossier is never reopened. A defect found after confirmation is recorded as `defect.reported` (§13.1) and, if work is needed, a new follow-up dossier is created and linked.
- An escalation to L3 or an open Ask does **not** change state; it sets `waiting_on` and is surfaced by detectors (§5.1).

### 3.3 Auto-park
The kernel MUST transition a non-terminal dossier to `parked` when no event has been recorded on it for `auto_park_days` (default **7 days**), with `park_reason.kind=inactivity`. Heartbeats do not count as events. A dossier whose `waiting_on=deps` is exempt while at least one upstream dependency is itself active (not parked or cancelled); waiting on healthy upstream work is not inactivity. A dossier waiting on an open Ask is governed by the Ask deadline, not by auto-park.

### 3.4 Confirmation evidence
Each delivery is confirmed on its own evidence under T4. `confirm_basis` is `probe` when the required command checks are enough and `human` when the item needed a human approval. There is no confirmation by batch or by sample.

Every item follows the same rules, including one created by claiming unclaimed work. A request that names a `weight` is refused with a sentence that says it was removed. The ledger column of that name stays: every row is written as `standard`, and an older `light` row is read as an ordinary item. A policy pack that still carries `spot_check_rate` loads, and the value has no effect.

---

## 4. Execution

### 4.1 Fast path
1. A dossier becomes ready (T2 guards hold).
2. The kernel selects runtime/model via `router_state` and the broker's credential pools (§4.3) and enqueues a run.
3. A node pulls the lease (`SELECT … FOR UPDATE SKIP LOCKED` or equivalent), executes in a sandbox, uploads artifacts directly to CAS via pre-signed URL, and submits a receipt.
4. A deterministic verifier or merge run (§4.9) re-checks the lease epoch, delivers (T3), and runs acceptance probes (T4).

No L2 wake occurs on the fast path. The kernel MUST NOT require an L2 brief for dispatch; the default brief is rendered deterministically from the `policy_pack` template, the intent, and the attempt summary.

### 4.2 L2 wake protocol
**Wake triggers** (any): acceptance failure needing a rework decision; ambiguous delivery (verifier returned `inconclusive`); cross-dossier coordination request; review block; L3 request; and the causes with a rule below.

**Rules before a wake.** Five events have a rule that needs no model. L0 applies it in the transaction of the event. `domain.WakeRules` is the one table of cause, rule and what wakes L2.

| Cause | What L0 does by itself | What wakes L2 |
|---|---|---|
| `worker_stopped` | Has the commit the worker left behind checked. Without one, or when a check fails, resumes the session once (§4.5) | The second stop in a goal revision, or a commit whose node is gone |
| `run_silent` | Ends a worker run whose process is gone as lost and queues it again at once (§8.4) | A process that lives |
| `merge_conflict` | Replays the approved commit on the current main (§4.9) | The second conflict in a goal revision |
| `post_merge_failure` | Repeats the check once (§4.5) | The repetition fails too, before the owner is asked |
| `upstream_changed` | Records on each direct dependent that is not finished what changed: `new_goal`, `held`, `cancelled`, or `rework` after a delivery | Nothing yet |

An event about the same run or delivery counts once. Each step is a `rule.applied` event on the item with the reason `<cause>:<what was done>` and the run, delivery or item it is about. An end by a person or supervisor triggers no rule. A platform refusal, a quota or login failure, and an environment failure keep their own handling (§4.5, §8.5). An L2 wake for one of these causes uses the same four decisions as any other.

**Asking about a silent run.** Each lease heartbeat of a node says whether the runtime process of the run is gone. The sweep uses this answer when a worker run becomes silent (§5.1), before the detector raises its alert. Without an answer, for example just after a restart of L0, it waits for the next heartbeat. A `patch` or `redesign` ends a worker run that is still leased and continues its session with the new brief. When the run delivers before L2 decides, its wake ends.

**Protocol**
1. The kernel appends the trigger to the shard's pending set and starts a coalescing window (default **60 s**).
2. At window close it acquires the shard's unique lock (row lock keyed by `shard_key`, with its own lease epoch) and enqueues one `coordinator` run whose input is scoped to the **triggered dossiers and their direct dependencies only** (not the whole shard): intents, attempt summaries, open steers, budgets, and the event cursor range. If the scoped input would exceed the context cap, the kernel splits the batch into several runs rather than truncating. A single dossier larger than the cap is sent whole.
3. L2 rebuilds context **only** from that input; it holds no state between wakes. The dossier is the continuity document.
4. L2 outputs decisions as kernel events: `{dossier_id, decision ∈ {patch, redesign, escalate_intent, stop}, brief, base_rev, failure_class?, hypothesis?}`, using the failure taxonomy (§4.6) in the coordinator prompt and recording unrecognized failure classes as `other`. L2 MAY propose new or split dossiers **to L3 only**; it MUST NOT edit the DAG.
5. The lock releases; triggers that arrived during the run start a new window.

An applied approach steer resolves a dossier’s outstanding L2 wake as described in §7.1. Retries only reuse wake triggers from the dossier’s current intent revision.

A wake trigger follows its item. Moving an item to another key result moves its unconsumed triggers to the new shard in the same transaction. When a window closes, each pending trigger goes to the shard of the item’s current key result, and a trigger of a confirmed or cancelled item is dropped. L0 never queues a coordinator run for a shard whose key result or objective is closed: its triggers stay pending, so they follow the item if it moves and act normally if the goal is reopened; parked items are therefore not woken on a closed key result or objective. The sweep cancels a queued, never leased coordinator run whose key result or objective has closed, releases its shard, and puts the triggers of items that are not confirmed or cancelled back as pending.

**Budgets (hard)**

| Budget | Default |
|---|---|
| Wakes per dossier per `intent_rev` | 2 (a third would-be wake spends one automatic extra wake L0 grants per `intent_rev`, recorded in the audit trail; a fourth would-be wake for the same `intent_rev` becomes an L3 escalation) |
| Wakes for a cause with a rule | 2 per cause and `intent_rev`, and none once the item has had 8 wakes of any cause in that `intent_rev`; then L3. There is no extra wake, and these wakes do not count toward the row above |
| Context cap per wake | 64k tokens (allowed range 16k–128k) |
| Model | Model-role tier policy (§4.3) with short context (§1.4); never downgraded on cost (§10.3) |
| Aggregate | Recorded as meta overhead (§10.2); bounded by the wake budgets above, not by dollars |

When the per-dossier budget is spent, L0 grants one automatic extra wake for the dossier's current `intent_rev` instead of escalating immediately, so the owner is not asked to approve a retry L0 can decide on its own; this grant is recorded in the audit trail and is not renewed by an owner "retry" answer to an earlier hold. Only once that extra wake is also spent does the next trigger escalate to L3 instead of waking L2.

**Hot shards.** When a shard has more than `hot_shard_active_dossiers` (default **15**) dossiers that are not `confirmed` or `cancelled` (a parked dossier counts), the kernel MUST split it into sub-keys `KR:<id>#<n>` or `O:<id>#<n>` by hashing dossier id into `n` buckets (default `n = ceil(active/15)`); no data migration is needed. Buckets are merged when the shard stays under 5 such dossiers for 24 h.

### 4.3 Routing

A queued run belongs to no pool and no node. When a node with a free slot asks for work, L0 walks the queue in order, applies the filters to the whole fleet for each run, ranks all arms (node, pool, model, effort) that are left, and decides whether the asking node may take one. If not, it goes on to the next run, so a waiting run never blocks the queue.

| Step | Rule, in order | If nothing is left |
|---|---|---|
| Next run | other work before blind-sample reviews (§5.6); emergency Objective, Objective priority; coordinator runs, item priority, items without one; items put first (§7.3); merge, verifier, reviewer, item audit and continued worker runs, then first worker runs, then the rest; queue time; run ID | |
| Item filters | state; open Ask; dependency that holds the role; paused Key Result | none, human, deps, L3 |
| Pool filters | data policy; node acceptance (§9.3); capabilities and routing entries; quota circuit and capacity (§8.5); for workers the limits (§7.3) | node, node, node, quota, none |
| Caps and floor | token and wall cap (§10.1); tier floor (§10.3) | budget, node |
| Ranking | other vendor (reviews and audits, with and without learned scores); nearest tier; work tag match; resume node, its session runtime first (§8.7); not the failed pool, then not its node; below `min_runs_for_auto_routing`: cost then higher tier if all have a cost, otherwise nearest tier; healthy pool; more tag matches; exploration, then score; more remaining units; pool, node, model | |
| Taking | the four rules below | stays queued |

Enqueue applies the same item filters, pool filters, caps and floor, so an item no registered pool could run says so at once.

The asking node takes its best arm unless an arm ranked above it is a reason to wait:

1. Its node has room: the run is left for that node.
2. Its pool returns soon (§8.5): the run waits, also when the asking node is its own. An arm of such a pool is never leased and does not count at enqueue.
3. It keeps something the asking node cannot give, and the run was queued less than **30 min** ago: the run waits. That is the run's session or worktree, another vendor for a review or audit, or the stronger tier after a capability failure. For another vendor, `other_vendor_wait_minutes` replaces the 30 min (below).
4. Otherwise its node is full, and it is passed over.

An arm with the same runtime, model, effort and cost, and the same standing in rule 3, is never a reason to wait, so among several nodes of one runtime the first to ask takes the run. Hard filters never expire.

`other_vendor_wait_minutes` of the autonomy policy (§9.10) in the active policy pack sets how long a review or audit waits for a vendor other than the author's. Absent or 0 means 30 minutes, other negative values than -1 are refused. After a limited wait the author's vendor may review its own work, and a pool without a declared vendor counts by its runtime name. With **-1** the wait has no end: only a pool with a declared vendor other than the author's takes the run, also when none is registered. The value is read from the active pack, not the item's pin, so a change applies to runs already queued. A person ends the wait by changing the value with `teuet autonomy set --other-vendor-wait <minutes|-1>` or with a human verdict. Without a known author there is no vendor to avoid. Sample reviews (§5.6) keep the 30 minutes.

While this rule holds a review back, the wait of the delivered item, on the item and in Now, has `waiting_on=node` and the reason `waiting for a reviewer of another vendor than <vendor>`, computed by the function that decides the lease. A more specific wait of the item, such as an open Ask, takes precedence. An audit does not hold its item, so it adds no wait to it. On the Board, the review or audit step held back this way is pending and carries the vendor in `other_vendor_than`; the web page words it on the stage and on the row in the Work tree. The row's headline rests on the held step even while an earlier check is only queued; a running or failed stage comes first, and a held audit does not speak for a review that is only queued.

A node has room when its last ordinary pull found nothing and is at most **35 s** old: the longest pause of an idle node between two pulls (30 s) plus a margin of 5 s. A filled pull means full. Merge-only and acceptance pulls say nothing about room. L0 keeps this in memory as a hint, not as ledger state; after a restart the first node to ask wins, for at most one pause.

A lease names only the repositories of its item that have a checkout. For an item without one, a reviewer lease carries the bundle hash as its review artifact and the bundle's paths, and a verifier brief carries the same hash as `delivery_sha256` and `bundle_sha256`. A node reads the stored bytes of an artifact with `GET /node/artifacts/{sha256}` while it holds a live lease on an item the artifact is linked to; anything else is forbidden.

Verifier and merge runs use no model and no pool. Any live node that passes data policy, node acceptance and capabilities takes them, also while its pools are out of quota.

A plain entry of `required_capabilities` is satisfied by a matching node capability or a pool whose runtime name equals it. For worker runs, an entry naming a runtime restricts the item to that runtime's pools, and `runtime/model` restricts it to that model, so if that runtime is out of quota the item waits on quota and does not move to another runtime; for all other roles, such an entry is ignored while node capabilities remain enforced. An entry with a leading `not:` keeps every model run of the item (worker, reviewer, auditor and shadow runs) off that runtime or model; verifier and merge runs use no model and are not affected. A coordinator run belongs to a shard and a proposer run to no item, yet both read item content: a coordinator run is leased only to a runtime and model that none of the items behind its pack's wake triggers excludes (the union of their `not:` entries; if no pool is left, it waits with the capability reason, and a trigger that arrives after the lease waits for the next run), and the evidence of a proposer run leaves out every item that has a `not:` entry. The entries are parsed by one function in `internal/domain` and applied by the capability filter and the choice of a model. A runtime name is not a vendor: two runtimes can serve models of one vendor, so `not:` exclusions keep naming runtimes, while review and audit vendor checks compare each pool's declared `vendor` (defaulting to its runtime name), judging the author by the pool of the run that made the reviewed delivery or by its runtime name if that pool is gone. The author of a delivery is the worker that wrote the commit, identified by the earliest artifact link with the delivery hash whose worker run succeeded (ties by link ID); a later run that links, repeats, or delivers the same commit does not become the author. The minimum model tier remains the way to ask for strength. The author's vendor reviews only when no other vendor is eligible or the window of rule 3 has ended; such a review is marked `session_only`, and `teuet dossier show` and the item page state the routing in words (`worker: codex/gpt-6.2-sol, never: agy`) and mark such a review "same vendor as the author". An item whose rules leave no pool waits with the capability reason. A `goal_acceptance` steer may replace or clear `required_capabilities` on an existing item (§2.7). Within the selected tier band, prefer models whose tags intersect work tags (including task type). When no model matches, use the other eligible models in that band. Mechanical rebase workers add the `rebase` preference tag and alone can use models tagged only `rebase`. Reaching a token or wall cap waits on budget. When no offered model meets the tier floor, wait on node with `filter_model_tier`, naming the required tier and the offered models with their tiers. While no pool of a live node names a model, the item says `no node offers a model`.

A model run of an item avoids every runtime of a vendor whose platform refused that item in the same role (error class `refused`, §8.5), across goal revisions; L0 derives this from the recorded `run.completed` events, applies it like `not:` entries, and never resumes a refused session. Coordinator runs belong to a shard and stay bounded by the wake budget (§4.2) instead.

Runtime specs accept an optional `vendor` (a free word, defaulting to the runtime name) and model names or capability objects with `name`, `tier`, `efforts`, `tags` and `cost`. An undeclared model tier defaults to mid. An effort accepts a `score` or a hand-set `tier`, plus an optional `cost` that defaults to its model's cost. With neither score nor tier, the effort is low. The node derives scored tiers from the highest qualifying line in the runtime's increasing `tier_lines` (low, mid, high, strong). It drops efforts below low, sets the model tier to the highest remaining effort tier, and registers a model whose efforts were all dropped as low with only the `rebase` tag. Registration uses the existing pool fields. A runtime spec may declare `reserve` as a percentage from 0 inclusive to 100 exclusive, defaulting to 0.

Workers start at mid, or low for complexity S and mechanical rebases, with `min_model_tier` as a worker-only floor; capability failures on the current intent raise the worker target one tier each, up to strong. Reviewers start at mid (including for complexity S), or high when `DeriveRisk` classifies the item as `irreversible` or an earlier reviewer approval on the current goal was followed by a failed required or scoped check on that delivery, a combined failure, or a post-merge failure. Coordinator, auditor, and proposer runs stay at mid and are never raised. If no profile meets the target, use the highest available tier at or above the floor. Runs record the chosen effort and tier.

Owners may supply a `source` and `date` (YYYY-MM-DD). Node doctor shows each effort's score, cost and tier basis, marks profiles matched or beaten at no higher cost, and flags dates over 30 days old. Attention retains reminders for missing model costs and unchanged declarations over 30 days old. It also shows at most one comparison of worker profiles when both have at least 20 counted revisions and the cheaper declared profile has an equal or higher first-pass rate: either at the same complexity tier, or when one worker profile used more than half of its runtime's tokens in the last 7 days and a cheaper declared profile of that same runtime matches or beats its overall first-pass rate. The reminder names both profiles, their rates and declared costs (and the 7-day runtime token share when triggered by share), is addressed to L3, and does not change or block dispatch.

After `min_runs_for_auto_routing` (default 30) per context bucket (complexity, task type, repo tags, role), `router_state` scores arms by first-attempt acceptance penalized by normalized cost. Capability posteriors decay with a 14-day half-life and exploration defaults to 5% (bounded to 5–10%). The draw is seeded by the run ID and scored at the run's queue time, so every node that asks for a run sees the same one.

### 4.4 Review policy
- Every delivery gets one review round by default. Review is skipped for complexity S with a required command check and recorded file stats showing at most 200 changed lines. A resumed single-repository worker measures the complete delivery against the target commit resolved before execution. If the target cannot be resolved, the receipt contains no patch, file stats, or patch identity for that range.
- Maximum **1** review round per attempt.
- One reviewer run judges the whole delivery, also when it has several repositories. Its workspace is then a directory with one clone for each repository, named `<position in repo_targets>-<repository name>`, for example `1-app` and `2-web`. Each clone is detached at its delivered commit, has no remote, and carries the merge target ref of its branch. The lease sends these names in `RepoDirs`. The brief lists each directory with its repository and merge target, and the node adds the base commit of each, or says that the commit landed already. The changed paths and file stats of such a delivery start with the directory, and so does every file reference of the review: a path without it cites no file. If the changed paths or file stats of one repository are missing, those of the whole delivery count as unavailable. A delivery that repeats an entry (§4.9) has no changed paths, and its file stats cover only what its worker changed.
- The one verdict is bound to the delivery artifact, for several repositories the hash of the manifest. An approval of another manifest never counts, also when only one of the commits changed. Only a node and pool that serve every repository of the item get its runs. When there is none, the wait of the item names each node with the repositories it lacks.
- The reviewer must end its output with an explicit disposition line, `Review-Disposition: approve` or `Review-Disposition: request_changes`, after its review evidence. Repeated disposition lines are valid when they all agree and the last non-empty line is one of them. When a rejection repeats, its reason is the text between the last two disposition lines. The node checks out the pinned delivery commits, checks changed-file citations when available, and sends the typed disposition for the pinned delivery artifact in the lease receipt, with a redacted reason for `request_changes` and no reason for `approve`. The node redacts the full reason before limiting it to 4,000 characters, ending at the last line break that fits or clipping at 4,000 characters if the first line is longer. L0 records the decision as a run-scoped verdict in the same transaction as the successful receipt, with a link to that receipt’s review transcript or review artifact. L0 redacts a supplied rejection reason and carries it in the dossier’s Approach for rework. L2 includes every outstanding finding with its file and line directly in the next worker brief. Older receipts without a typed disposition cannot clear required review.
- Enqueue, merge lease, protected publication permit and confirmation require a current, non-denied approval from the successful live reviewer for that delivery whenever review is required. One finished reviewer run without a recorded conclusion for the current delivery—whether it succeeded or failed—decides nothing, leaves the delivery pending, and queues a fresh review in the same round. A second such run for the same delivery triggers acceptance rework if the delivery still lacks approval. An explicit rejection, a change request, a `P0`/`P1` blocking finding, or a denied or conflicting disposition enters acceptance rework immediately. Environment and lease failures follow the existing redispatch rules. A single-repository mechanical conflict rebase may retain approval when both receipts prove identical file changes by path, mode, and full before-and-after Git object IDs. Missing proof requires fresh review. Required command checks still apply.
- An authorized final change request blocks regardless of severity. Among advisory `reject` findings, only `P0`/`P1` findings with a non-empty `production_scenario` block. Other findings are recorded. A follow-up dossier is created by an explicit command; the kernel does not open one from the finding.

### 4.5 Iteration decision rules

A recorded approval that leaves the item open returns `open_reason`: the first thing acceptance still owes (the review, a named required check, the human check, or the merge), or the item's state and what it waits on when it is not delivered. A replayed approval returns the `open_reason` that holds at that moment, or empty if the item is confirmed or the approval was for an earlier delivery or goal revision.

| Situation | Decided by | Action | Consumes rework budget |
|---|---|---|---|
| Failure class `environment` or `quota` | Kernel | Re-dispatch (other node/pool), same brief | No |
| Lease lost / timeout / cancellation | Kernel | Reclaim and re-dispatch (§8.4) | No |
| Acceptance failure, rework attempts `< 2` | L2 (wake) or human/L3 (approach steer) | `patch` (same approach) or `redesign` | Yes |
| Acceptance failure, rework attempts `>= 2` | Kernel | Escalate to L3 (`waiting_on=l3`, reason `rework_cap`): revise intent, split, or accept gap. No further L2 wake. | No |
| Ambiguous intent at any point | L2 | `escalate_intent` to L3 / human | No |
| Dossier token or wall-time cap reached | Kernel | Hold new runs (`waiting_on=budget`); never park (§10.1) | No |

**Rework limit per goal revision.** The limit counts the rework attempts of the current goal revision: the recorded attempts of the current intent revision that count against the budget (`domain.ReworkAttempts`). A goal revision starts a fresh count, so after the L3 revises the goal the item has two more attempts. Later rejections at the limit go to the L3 and add no counted attempt. The stored `rework_count` is still written, and calibration, metrics and the snapshot read it unchanged; the limit and the audit trigger of §5.2 do not. Every surface that shows how hard an item went (the item page and `dossier show`) states instead how often it was delivered and how many goal revisions it had, for example "delivered 5 times, 3 goal revisions". Both numbers are derived from the item's recorded events: a delivery is a run receipt or an observed commit that delivers, and a mechanical rebase of an approved delivery (the delivery after a merge-conflict rework of a delivery that cleared review) does not count as another delivery.

**Merged.** An item is merged when every one of its repository targets carries its current delivery: a committed merge by a run leased for that delivery, at the delivery's intent revision. An item without a delivery or without repository targets is never merged. An earlier delivery that merged proves nothing about a later one, even of the same commit.

**Hold Asks.** Every L3 hold tells the item's owner why through one informational `product_tradeoff` Ask that L0 opens, with root cause `rework_cap:`, `l2_wake_budget_exhausted:` or `escalate_intent:` and the item ID, or `fix_forward_no_new_test:` with the item ID and the delivery. The last one follows a human or L3 rejection, or a `goal_acceptance` steer, of a merged delivery that adds no required check: another rework could prove nothing, so the item stays `delivered` and held. It offers an approval of the merge only while the delivery belongs to the current intent revision. Whatever ends the hold (a goal steer, an approval that releases the item, `retry`, confirmation, cancellation or a fold) withdraws every hold Ask of the item in the same transaction, without counting as an answer: the event names the verdict that ended the hold, otherwise it carries reason `obsolete`. `retry` runs one more attempt on the current approach and resets the wake budget (§4.2). `cancel` cancels the item, a parked one too, like the steer. `acknowledge` clears the hold and queues nothing. The `merge_scope_rejected:` and `merge_retry_limit:` questions, opened once per item and intent revision when a merge stops, keep blocking until a `goal_acceptance` steer that changes the intent withdraws them in its own transaction with reason `obsolete`; no other question is withdrawn by it.

**Platform refusals.** When a second vendor refuses an item in one role, or no other vendor can take it, L0 holds the item on L3 with a hold Ask `platform_refused:`, the role and the item ID, which names the vendors and offers `retry` and `cancel`; nobody rewrites the content to get past a refusal. Only `retry`, by the owner or by the owner's L3 under the conditions of a `rework_cap` Ask, lifts the avoidance (§4.3) for the refusals before the answer; a refused audit or shadow run holds nothing and asks nothing.

**Stopped worker.** A worker run that fails with class `failure` has stopped without a delivery receipt. When the node finds a new commit on the run's fleet branch, the failed receipt carries it as a commit artifact. L0 makes that commit the current delivery on trial: only its required command checks are queued, and no reviewer. If they pass, the delivery takes the usual path. If one fails, the first failure already sends the item back to `running`, without the repetition of a flaky check and without a charge to the rework budget, and one more run resumes the session with the failing checks and the worker's last message. Without a commit that run is queued at once with the last message. When no node can take it, it stays owed: the sweep queues the same continuation later, never an empty start.

A commit of a stopped worker exists only in the repository of its node, and L0 moves no Git objects between nodes. The checks on it and the run that continues it are leased to that node only. When that node is lost, retired, no longer eligible, or cannot run the checks (three inconclusive rounds), L0 starts a new run on any node, with the last message in its brief, and wakes L2. A session that cannot be resumed is no second stop (§8.7). The rule covers items with one repository; without a commit it covers every item except an operation on an outside place (§4.10), which L2 or the owner decides.

Because `environment` and `quota` re-dispatch without consuming rework budget, nothing else bounds a persistently broken environment. After **3** consecutive `environment` failures on a dossier the kernel trips a circuit breaker: instead of leasing another doomed retry it parks the dossier (park kind `environment`) with a backoff reactivation and raises a `loop` alert. The maintenance sweep reactivates it after the backoff, so a repaired environment recovers on its own.

**Post-merge regression.** A required probe that fails on a merged delivery gets one automatic re-run, which costs no rework budget. If the re-run fails too, the merge stands, the item stays `delivered`, and L0 wakes L2, once per delivery and for items with one repository. `patch` and `redesign` send the item to rework, and no Ask opens; the failed check stays on record, so the item does not return to `delivered` before a new delivery, or before an authorized person or L3 accepts it. `escalate_intent`, no decision within the wake budget, or no available coordinator leaves the item `delivered`; `stop` parks it with the reason, and an answer to the Ask reactivates it. In these cases, for a later failure on the same delivery, and for an item with several repositories, L0 opens one Ask for the owner with the options `rerun_check`, `file_fix_forward`, and `no_action`, keyed by the check, the delivery, and the failing probe receipt. `rerun_check` records no disposition and queues one more verification of the merged delivery, the way the automatic re-run does: a pass confirms the item as usual, and another failure opens a new Ask. The other two options record a disposition; `file_fix_forward` also files one follow-up item. Only the addressed human may answer an Ask, with exceptions for the L3 of the item's owner on a post-merge regression Ask or a `rework_cap` Ask. It may choose `rerun_check` on a post-merge regression Ask with its own token, because that only runs the check again and decides nothing. It may choose `no_action` or `file_fix_forward` on a post-merge regression Ask, or `retry` (at most twice per goal revision; `cancel` stays with the human) on a `rework_cap` Ask, only when one of its own active grants would let its approval confirm this item: the same conditions as a delegated acceptance approval (§7.5), checked by one shared function (grantee, owner, repositories, expiry, revocation, exclusions, no irreversible item, no open `authorization` or `irreversible_risk` Ask). The request need not name the grant. That answer must carry a `reason` (`teuet ask answer --reason`). It is recorded as an `ask.answered` event by the L3 with the grant ID and the reason and no `human_intervention` mark, it appears in the daily delegated-verdict digest, and without such a grant it is refused. The L3 of the addressed owner may also answer `retry` on an `escalate_intent:` or `l2_wake_budget_exhausted:` Ask with its own token and no grant or reason, because it can end that hold with a steer anyway; these retries share the twice-per-goal-revision count with `rework_cap`. Every other option and every other Ask stays with the human, through the API as well.

A refusal for a missing grant points to `--to-owner`. The addressed owner's L3 can use `teuet ask answer --ask <id> --to-owner --reason "<what was checked and what is left to decide>"` while the question is with the supervisor. The transfer records the reason and leaves the question open with all answer permissions intact.

**Repeating a post-merge check.** The first run after the merge tests the merged commit. Every repetition of a failed post-merge check, the automatic re-run and `rerun_check` alike, tests the head of the item's branch (§4.10) as the node sees it; the verifier brief carries `main_head` and names the branch in `base_ref` for this. The node confirms that the merged commit is an ancestor of that head. If it is not, or the head cannot be resolved, the result is `inconclusive`. An item with several repositories keeps the merged-commit behavior. On main the plain command of the check decides: a `fail_on_base` check does not run its base leg again, since that was proven before the merge. The receipt names the tested commit; L0 records it on the audit event of the probe result and shows it in `teuet dossier show` (`tested=`) and in the evidence of the confirmation. A pass on main is the item's post-merge result and confirms the item by the usual rules (it may come from a later commit that repaired the code or the test, and the recorded commit shows which). When a check passes, L0 withdraws every open `post_merge_regression` Ask of that item for that check with reason `obsolete`, not as an answer by the owner. One `rerun_check` runs every failed check of the item, so the Asks of other checks close when those checks pass. Such an Ask asks about a finished merge, so it never holds the verifier run that can answer it (enqueue and pull alike); it still holds every other role.

Every redesign or patch brief MUST include the summary of prior attempts and their root causes. A failing actor's own "lesson learned" is stored as a **hypothesis**, never as a rule.

A worker run has delivered when its final `HEAD` differs from the worktree's base, from the item's latest recorded delivery, and from any replayed earlier delivery. One that exits cleanly without doing so fails with class `failure`; when the worker left a non-empty final answer, the node appends the answer's last 1500 bytes (at a character boundary) to the error message so the coordinator's brief carries the worker's reason, and the coordinator escalates the intent (`escalate_intent`) when the worker stopped because the goal contradicts itself, repository rules, or the existing schema.

**One evaluation.** Every verdict, finding decision, Ask answer, receipt and sweep first records what happened and then evaluates the item once, from ledger facts alone. The evaluation takes the first matching row; after "continue" it goes on with the delivered rows. *Full approval* is an approval by the human, relayed from the human, or delegated under a valid `acceptance` grant (§7.5); *any approval* adds one delegated under a `verdict` grant. *Now* means that the decision was recorded in the same transaction: an old decision never acts again after later work. A decision on a delivered item also queues the work the delivery still owes.

| State | Facts | Next step |
|---|---|---|
| any | no delivery, or the delivery belongs to an older intent revision | nothing: a goal change voids all evidence |
| running | any approval now; a worker run is active | refuse with a conflict, record nothing |
| running | any approval now; waiting on L2 or L3; the review round ended without a conclusion and without a rejection; no worker leased since the delivery, in ledger order; no failed check before the merge | return to `delivered`, queue one fresh review (`review_reopened`) |
| running | merged; review cleared; human or relayed approval now | end its runs and confirm (`merged_rework_accepted`): the human waives the checks still open |
| running | merged; review cleared; a check failed twice after the merge; no full approval now | nothing: L2 sent it to rework |
| running | merged; review cleared; nothing failed; delegated full approval now, or the merge run has reported and no Ask blocks | end its runs, return to `delivered`, continue (`merged_rework_accepted` or `post_merge_invariant_repair`) |
| running | otherwise | nothing: the rework goes on |
| delivered | waiting on L3; full approval now, or an audit finding of the item dismissed now | release the hold, continue (`l3_accepted`) |
| delivered | the latest human or L3 decision is a rejection; merged | hold on L3 with the "no new test" Ask |
| delivered | rejected, review blocked, a check failed twice before the merge, or a scoped regression (§4.11) | rework, waking L2 or at the rework limit escalating to L3 |
| delivered | the commit of a stopped worker failed a check | resume the worker's session |
| delivered | a check failed once | queue one more verifier, continue |
| delivered | a check failed twice after the merge, no disposition | wake L2 once per delivery; when it left the failure open, open the regression Ask, stay |
| delivered | a review, check or human decision is owed, the delivery is not published, a dependency is open, or the KR is paused | stay |
| delivered | nothing owed | confirm |

An item that returns to `delivered` this way keeps its `rework_count`, and all its wakes end, including one a coordinator has claimed: whatever that coordinator reports later changes nothing. An approval allows the fresh review rather than replacing it. On a delivered item an approval waives no check, and it does not release a wait on L2, which is still deciding about a failed run. A dismissed finding confirms nothing by itself, so it leaves the hold Ask open.

The same human message may be relayed again with a new idempotency key while the intent revision and delivered artifact are unchanged, and then has the full effect of an approval. A relayed approval never carries over: it is rejected with a conflict when the requested intent revision or artifact is not current, or when the same source message already backed an approval of that item for another intent revision or artifact. One message may still approve several items.

### 4.6 Attempt history and failure taxonomy

`Attempt` fields: `attempt_no`, `intent_rev`, `approach` (hypothesis + method), `run_ids`, `artifact_hashes`, `verification {result ∈ {pass, fail, inconclusive}, evidence_refs}`, `failure_class?`, `root_cause_ref?` (artifact hash or event id), `learned_hypothesis?`, `counts_against_budget`, `router_state_ver`, `policy_pack_ver`, `decided_by` (kernel / L2 run id / L3).

Failure taxonomy (fixed; at most 8):

| Class | Meaning | Budget |
|---|---|---|
| `intent_unclear` | Goal or acceptance ambiguous | Yes |
| `wrong_approach` | Method could not satisfy acceptance | Yes |
| `capability` | Model/runtime insufficient | Yes |
| `verification_defect` | Probe or check itself wrong | Yes |
| `dependency` | Upstream not as assumed | Yes |
| `environment` | Infra, network, sandbox | No |
| `quota` | 402/429/auth exhaustion | No |
| `other` | Fallback; frequent use is itself a signal | Yes |

Changing the taxonomy is a metric-definition change (forbidden zone, §6.10).

### 4.7 Observation
- Hosted runs are bound to dossiers by environment variables and worktree hooks. Token usage comes from runtime adapter output.
- The observer that ships is in-process Git scanning (§12.1). It records commits. Parsing vendor session logs is not yet implemented.
- A repository's first scan, and each scan that records a commit, moves a tip, or suspends a binding, writes `repository.scanned`. An unchanged scan only refreshes the repository's scan freshness (§14.2). Like a heartbeat (§8.3), it writes no audit event and no outbox row.
- `teuet repo bind` gives a branch to an item for work a person does by hand: the scan links new commits on it to the item as its delivery. A branch has one binding, and L0 MUST refuse to take it from an item that is still open. The scan never delivers a commit on a branch with a publisher (§4.10), because the node moves that branch when a change landed outside and the scan can see it before the report. Such a commit is unclaimed work (§4.8), and a person who made it by hand claims it.
- CI, deploy, and production-probe observers are not yet implemented. Acceptance uses verifier evidence and human verdicts (§3.2 T4), not the worker's self-report.

### 4.8 Unclaimed work
- An observer that sees a commit not bound to any dossier MUST create an unclaimed-work item. Sessions are not collected (§13.3).
- Items can be claimed into an existing dossier or converted into a new dossier in one action.
- Unclaimed items expire after `unclaimed_ttl` (default **7 days**); expiry is counted in the bypass metric (§13.3).
- The unclaimed and Now views omit commits recorded as any delivery or as the landed result of a committed merge or publication.

### 4.9 Merge coordination and multi-repo
- The merge queue is **not** part of the kernel. A code-host native merge queue is not implemented. A node runs a deterministic `merge` run.
- An item without a target has no merge: its review and its checks start at once after the delivery, it is confirmed by T4, and the board and the item view show no merge stage. A merge requested for it is refused.
- Each leased brief is one candidate for one repository of that dossier. A dossier with several repositories publishes one repository at a time, in `repo_targets` order, each to the target of its own branch: a later repository is refused (`earlier_repository_not_landed`) until each earlier one landed. The one review of the manifest (§4.4) covers all of them. An external change ends the merge run, and the next one starts after the node compared what landed (§4.10). Confirmation is T4. A separate production probe is not yet implemented.
- **Landed is final.** For an item with several repositories, a repository that landed, locally or outside, stays landed for the goal revision. The state is derived from the delivery and the recorded operations.
  - A delivery is a manifest with one entry for each repository. A later one repeats the entry of each landed repository; L0 MUST refuse a manifest that changes it. The worker gets the other repositories only, starts from their earlier commits, and may leave one of them as it was. Nothing that landed is published again under this goal. Its target cannot change while the item is open.
  - A manifest is small enough to need no review (§4.4) only if the deliveries it repeats entries from are counted in, and never when one of them was changed outside.
  - Once every repository landed, a rejection queues no worker. The item waits for a new goal, or for an approval that accepts what landed.
  - Some repositories can have landed and others not, for as long as the item is open and also after it is cancelled: outside systems offer no transaction over several of them. When each part has to stand alone, use one item for each repository, tied by dependencies.
  - The item view has `repositories`, one line for each: `not_started`, `submitted` with the external reference, `landed` with the version, `closed` with the reason, or `outcome_unknown`.
- Two failed merges on the same dossier intent revision stop merge retries and open one product-tradeoff Ask for the owner. Pending authorizations, stale-base rejections, and speculative rejections do not count as failures, and neither do replay conflicts, which have their own rule: the first in a goal revision queues a mechanical rebase, a later one wakes L2 (§4.2); a stale base is reported as a failed merge and queued again. Acknowledging the Ask leaves the limit in place until the intent changes.
- The runner merges one candidate per call and never groups candidates. The run receipt reports the outcome, and the fence protocol records publication (Appendix B).
- Publication MUST fast-forward the protected ref and MUST NOT create a merge or wrapper commit. When the delivery commit descends from the current tip, the ref moves to that commit. Otherwise the node replays the delivery's commits onto the tip, keeping each commit's author and full message, trailers included, and moves the ref to the replayed head; merge commits inside the delivery are dropped. The committed side effect records the published commit. A replay conflict is never resolved automatically: it rejects the candidate like any failed apply. A tip that advances after the replay is a stale base.
- **Combined test.** Two items can pass alone and fail together, so a replayed delivery is tested before it is published. Nothing runs when the delivery descends from the tip, when the repository has no `go.mod` at its root, or when the delivery and the commits on main since the merge base affect no common package (§4.11 defines affected packages). Otherwise the node runs `go test` for the delivery's affected packages on the replayed tree in a scratch checkout, with the CPU share of a verifier run, while the merge lease stays heartbeated. Other merges of the same repository wait meanwhile. When main moves during the test, the existing rebuild runs, and the test runs again only if the commits added since the tested tip affect a common package; after the rebuild limit the stale-base result applies. A failure is judged package by package as in §4.11: a package that fails twice on the replayed tree, in the same test or in a run that names no test, and passes on the protected tip rejects the delivery with the reason `combined_failure`, recorded with the tested tip, the failing packages and their tests; a package that also fails on the tip is skipped, and one whose two runs share no failing test is unstable and does not reject. A test that cannot run is an environment failure, not a rejection. L0 sends the item back to its worker, at most twice per goal revision, and then holds it. The brief names the tip, the failing packages and tests, and says the change passed alone and fails together with main, so it has to be adapted on the current main. It is not a mechanical rebase and uses the item's normal tier.
- At most one merge run per repository is leased at a time; other queued merges of that repository wait in priority order until the leased merge ends or its lease expires (for an external publication, once submitted and ended). Path claims are still recorded for worker and merge runs without blocking any lease, and a rework claim does not inherit an earlier merge's paths.
- Worker git credentials can write only `fleet/*` branches; protected branches accept only merge-queue-issued credentials (§9.6).

### 4.10 Side-effect fencing and idempotency
Every external side effect (push, merge, deploy, publish, delete, message send on behalf of a human) MUST carry `{dossier_id, run_id, lease_epoch, op_id}` where `op_id = sha256(dossier_id, intent_rev, action, target)` is stable across retries.
1. **Fence:** immediately before acting, the caller MUST present the epoch and fresh nonce issued with its lease, and the kernel MUST reject a mismatch as stale ownership. For a protected-branch publish that caller is the node merge runner. A git push hook and a deploy proxy are not yet implemented. The kernel MUST store only the nonce hash on the lease and operation grant, and MUST check the nonce echoed in the side-effect receipt against that grant.
2. **Final check** for irreversible actions (§9.7): dossier not parked/cancelled, no open contested steer (§7.1), shard not paused, authorization valid, the dossier's token/wall caps not exhausted.
3. **Idempotency:** the external system SHOULD receive `op_id` as its idempotency key.
4. **Outcome unknown:** if a receipt is lost, the successor MUST first query the target by `op_id`. If the outcome cannot be determined, the action is suspended, the run outcome is `outcome_unknown`, and an `irreversible_risk` Ask is opened. Blind retry is forbidden.

**Held effects.** A held `merge` or `deploy` opens an `authorization` Ask to the item's owner. When the policy (§9.10) would hold a `publish`, `delete` or `message`, L0 MUST refuse the check as invalid, without recording a side effect. Before this rule is lifted for one of them, it MUST open that Ask too.

**Operations.** An item whose only target is an external place without a publisher is one operation on that place. The worker's run is the operation, its delivery is a `bundle` with the evidence, and there is no merge run. The side effect has `action = deploy` and the name of the place as `target`, so each goal revision allows one operation.
- **Authorization.** Before a worker is queued, L0 evaluates the policy for the operation. When it holds, L0 opens the `authorization` Ask, which names the item and the place, and queues no worker. `deny` parks the item; a resumed item is asked again. A new goal revision withdraws the question of the old one. An operation has no shadow run.
- **Permission.** Right before the runtime of a worker starts, the node MUST take the permission with the epoch and nonce of its lease. When it is refused, the run ends as an `environment` failure and the runtime is not started.
- **Committed.** A successful run records the operation as `committed` with the hash of its bundle, in the transaction of the receipt. L0 MUST refuse a bundle from a run that took no permission, unless the operation is already committed. A committed operation counts as delivered to its target.
- **Unknown.** After the permission, a run that ends in any other way, or loses its lease, leaves the operation `outcome_unknown` and opens its Ask. No worker is queued until a person answers: `resolved_not_applied` lets a new worker carry it out, `resolved_committed` lets a worker supply only the evidence, `park` parks the item and the question returns when it is resumed.
- **Rework.** After a review that asks for changes, a worker corrects the evidence under the same operation, starting from the earlier bundle. Its brief says that the operation must not be repeated.
- **View.** The item view reports `operation` with the place and one state: `not_started`, `authorization_required`, `requested`, `committed` or `outcome_unknown`. It is shown at the worker, and there is no merge stage.
- **Accepted risk.** L0 permits an operation and records what is reported; it cannot stop a worker from acting twice within its run, or from acting although its brief forbids it.

**External publication.** A repository has a list of targets, one per branch (`teuet repo add --target "<branch>:<publisher>=<external target>"` or `"<branch>:local"`). `branch` is a full ref. An item selects its branch by the `branch` of its repository target (§2.1), else by its ref binding (§4.7), else `refs/heads/main`. When that branch has a publisher, the publication is the item's merge with another target: `action = merge`, and every condition for a merge applies unchanged. With an empty list every branch merges locally.
- **The list is complete.** L0 MUST refuse a branch that is missing from a non-empty list, and never merges it locally instead: when an item is created for it, when an item is bound to it, when a target an open item uses is removed, and at the fence. The first three name the branch, the repository and the command that adds it. `--target` replaces the whole list; `--target none` clears it.
- **External place.** `teuet repo add --external <name>` registers a repository without a checkout: its root is `external:<name>`, it has no Git refs and at most one target, with an empty branch. Nothing scans it, a node serves it when `repo_roots` maps its ID to `""`, and L0 MUST refuse a Git merge into it. Creating an item for it names the place ("Outside target: notes").
- **Files.** An item for an external place with a publisher delivers a `bundle` (§2.3). Its workspace, receipt, review and checks are those of an item without a target; what counts is that there is no checkout. After the review and the required checks its merge run is the publication, and the board and the item view call that stage "Publish": L0 sends the name (`name`, `merge_name`) beside the stage `merge`.
  - The node unpacks the bundle the review approved into a fresh read-only directory and publishes `{"sha256", "files": {"path"}}` (§12.3). It uses no Git repository. Everything below about waiting, asking, closing, withdrawing and unknown outcomes applies unchanged.
  - A query gets an empty `observe_path`. When the publisher reports `committed`, the node computes the bundle hash of that directory. Equal to the delivery, the operation is `committed` and its `result_ref` is the version at the target. A publish that reports `committed` counts as `submitted` until such a query.
  - Any other content becomes a new delivery (see "Changed outside"). Content that cannot be stored as a bundle, that is an empty directory, one over the limits, or one with a secret (§9.5) in a file, is `external_content_mismatch` followed by why: the item goes back to a worker, who starts from the last bundle and is told the version that differs and the reason. It counts like a closed change, and the next bundle is a new change with its own review and checks.
- L0 MUST refuse the local branch and any other target for a branch with a publisher (`invalid_merge_target`). An item with several repositories publishes commits only: L0 MUST refuse an external place among them and name it. The external target may not contain `refs/heads/`, and no two targets share one. A target cannot change while an external change made under it is open, and the item of that change cannot be bound to another branch; other targets can change and publish.
- **Several repositories.** Every rule here applies to one repository of the item at a time, in the order of §4.9. Each publication is one operation with its own `op_id`, the publisher gets the commit of that repository as for an item with one, and at most one external change of the item is open. When a change is closed, conflicts or has an unknown outcome, the item stops at that repository: those before it stay landed, those after it are not started. Content changed outside replaces only the entry of its repository, and the new manifest gets one review of the whole and its own checks before the next repository starts. The version that was compared counts; a later edit outside belongs to nobody here. Cancelling withdraws the open change and nothing else.
- **Submitted.** For a branch the merge run sends the publisher the delivery in its commit form, `{"sha256", "commit": {"repository", "id", "base"}}` (§12.3), records `submitted` with the external reference, and ends. The item waits on `external` without a lease; a decision a person still owes is shown first. That wait raises no idle, `delivered_unconfirmed` or `zombie` alert and is not auto-parked. After `auto_park_days` L0 asks the owner once to keep waiting, or to park or cancel the item, which withdraws the change.
- **Asking.** Each heartbeat reply lists the open changes the node answers for: the node that published, or any node with the repository once that one is lost or retired. The node asks after the time the publisher named, otherwise every 5 minutes. A report names the operation and its run. L0 MUST refuse another node or another run, and an answer that changes nothing writes nothing.
- **Only a compared commit confirms.** The node MUST compare the landed commit with the delivery before it reports `committed`. The content is the same when the delivery contains what landed before it and has the landed tree; otherwise when replaying the delivery onto what landed before it gives the landed tree with the same changed lines (squash or merge commit), or the same tree at every step (rebase). The replay leaves out merge commits; when it conflicts, the tree of a three-way merge of what landed before and the delivery takes its place for a squash or merge commit, and content whose merge conflicts too counts as changed. The node then fast-forwards the local branch, unless that branch already contains the commit, and acceptance runs on the landed commit as after a local merge. A result for one run never confirms a later delivery.
- **Changed outside.** When the external system holds other content, that content becomes a new delivery of the item under the same goal revision and is reviewed directly; no worker delivers it again. This covers landed files, a landed commit, and an open change whose publisher reports `submitted` with an `observed_commit`; all use the comparison above. The node stores the content the way it stores a worker's delivery, with the same limits and secret scan, and sends it with the outcome: the commit or the bundle manifest as `observed_artifact`, and for a bundle its stored files as `observed_files` and its list as `bundle_files`. L0 checks them like a worker's receipt (T3) and MUST refuse a bundle for an item that delivers commits, and a commit for one that delivers files. L0 links the artifacts and records the delivery with the origin `external_commit`, the operation and the merge run that published it.
  - Earlier verdicts and check results stop counting, active runs for the earlier content end, and a review and the required checks are queued. The delivery has no author: no vendor is avoided or preferred for its review, and it is not scored for a worker. It always needs the review, also when the commit was observed on a local branch. The item view names its origin: "Changed on the external system".
  - The change is not published again. When it landed, the item is confirmed once the review and the checks pass: the local branch already contains a commit, and for files the operation stays `submitted` until the node has compared the place once more, now with the new delivery. While it is open, the item goes on waiting for it, with the new content as the expected one.
  - A review that asks for changes sends the item to a worker. After a landed change that is a further change with its own operation; for several repositories what landed is final (§4.9).
  - Only the change of the current delivery can set a delivery, and the same content reported again changes nothing. An item that is parked or open takes the content once it resumes; until then a landed change stays `submitted`, and the owner of a parked item is told.
- **Closed.** A closed change (`external_closed`) asks a worker for a corrected delivery and quotes the reason as information from outside. It counts toward the merge-conflict rework limit; at the limit the owner is asked and nothing is published again before a new delivery.
- **Operation.** A corrected delivery updates the open change under the same `op_id`. After a change closed, or landed for an item with one repository, the target becomes `<target>@<artifact>`, a new change.
- **Unwanted.** A change is unwanted when its item is cancelled, confirmed, parked or on another intent revision. The node withdraws it. It takes the reply when that is `rejected`, or `committed` for a commit, and queries otherwise, so a publisher may delete a withdrawn change. A new goal is published only after the old change is closed. When it cannot be withdrawn, L0 asks the owner once to close the named change. If it lands anyway, the outcome is recorded, the owner is told, and the item does not move.
- **Unknown.** A publish without a readable answer is followed by one query. An unknown fate, or five failed calls in a row (a comparison or branch update that fails is one), is `outcome_unknown`. The node keeps asking, and a definite answer closes the Ask.
- **Said to have landed.** A person who resolves an unknown publication as committed, by `side-effect resolve` or by answering `resolved_committed`, does not settle it, for commits and for files alike. The operation returns to `submitted` with the reason `said_committed`, a node asks the publisher at once, and only its comparison confirms. The version the person named is not recorded. When no node can ask, the item stays and its wait says so.
- **Comments.** An opted-in publisher reports unresolved comments on queries. L0 records them in the item audit once per operation, ID and text hash, scans outside text for secrets, and marks truncation at 4 KiB per text and 50 comments per reply. Once the item waits on its published delivery and two consecutive queries have found no new comments, L0 queues one reviewer for the unresolved, unjudged comments, including outdated ones. A close or landing records the reported comments and ends any running comment review.
  - The brief includes the goal, delivery, checks and comments explicitly marked as untrusted external data. The reviewer gives one overall assessment, then one `Comment-Decision: <key> | <decision> | <reason>` per comment and the usual disposition. Decisions are `adopt`, `decline`, `resolved`, or `ask`. Decline and resolved cite a code location, check result or sentence of the goal. Missing decisions or citations count as an unfinished review. The existing approval stands while comments are judged.
  - An adopted batch requests one correction of the same open change, using only the reviewer's own correction as feedback for the worker. An ask opens one question to the item's L3 or directly to the owner when no L3 is available. Goal, money and irreversible decisions stay with the owner. Rework waits for the answer. Comments cannot change the goal, checks, target or permissions.
  - Comments arriving during a review or correction wait for the corrected delivery if there is one, and otherwise become eligible on the current delivery after two quiet queries. Comments arriving while an Ask is open wait for its answer and follow the same rule. A judged comment never enters another review.
  - L0 starts at most three comment reviews automatically per goal revision, then opens one Ask for the pending batch. Continue authorizes one review of comments still unjudged and unresolved when queued, and another batch needs another Ask. Ignore keeps recording and displaying comments through that goal revision without starting reviews or Asks, park uses the normal park path, and a new goal revision starts a fresh automatic allowance.
- **Accepted risks.** A worker that still holds a repository while its open change lands has its delivery refused; the next worker gets the others. A commit added in front of a rebased delivery looks like any other landed commit; the item does not claim it, and the checks run on the result. That the commit is on the external branch is the publisher's word. An edit at an external place after its last comparison is not noticed. After `external_content_mismatch` the same files are not accepted again for the same goal, so a place with such content needs changed files or a new goal. A conflict resolved outside, or a reordered rebase, costs one more review. The local branch contains a landed commit before its review, as the external branch does. A commit added outside after a worker delivered a correction, and before that is published, is not taken; the publication replaces it. Other external commits reach the local branch only with the next landed delivery.

### 4.11 Verification that scales
Worker and verifier runs append `-trimpath` to `GOFLAGS` for build-cache reuse across worktrees. Mutation tests override it with `-trimpath=false` to locate assertion failures.

A node's verifier and merge execution stay bounded as team throughput grows, instead of a node running the full suite on every verifier lease and a merge run queuing behind whatever else is busy.

1. **Scoped verify.** On top of the item's own required probes, a pre-merge verifier run adds one `go test` probe scoped to the packages the delivery's changed `.go` files belong to and every package that depends on one of them, forward or transitively (discovered by running `go list -deps -test` package by package across the module), instead of a whole-suite command. Before the merge, the scoped check uses the merge base of the delivery and the protected tip as its base — for the list of changed files, for the rerun on the base, and for the list of packages broken on the base — while `fail_on_base` checks use the protected tip; after the merge there is no base, so no scoped probe is added. A delivery with no changed Go file, no module at the worktree root, or no merge base adds nothing; the item's own required checks run unchanged. A brief with `bundle_sha256` is such a delivery: the node unpacks the bundle into a fresh directory and runs the item's checks there, without a scoped probe or a base. The scoped probe's result is evidence, not one of the dossier's declared acceptance checks, and is never reused from a recorded result. The node judges a failed scoped probe package by package. It runs the failing packages once more on the delivery, then those that fail again on the base commit, the way `fail_on_base` does. The two delivery runs are compared by top-level test, taken from the `go test` output. A package fails twice when at least one test failed in both runs, or when a run failed without naming a test (build failure, panic, timeout, exit without a `--- FAIL` line). When both runs name tests and share none, the package is unstable: the stored evidence lists it and it does not fail the check. A real error that shows in a different test each time is therefore missed, which is accepted. A package that fails twice on the delivery and passes on the base, or that is new in the delivery and fails twice, is a regression. A package that also fails on the base, including one that does not compile or load there, is skipped without hiding another package's result, and the stored evidence lists the skipped packages. The verifier receipt also carries those packages as an optional sorted list of at most 20 package paths. L0 records a non-empty list on the audit event of that receipt, and records nothing for an item with several repositories. The list never changes the result of an item; an older node sends none. It feeds the `base_broken` alert (§5.1). A pass on the second run, a base that cannot be obtained or has no merge base, and a failure naming no package stay evidence. The merge run judges the combined test of §4.9 with the same function, against the protected tip instead of the item's base. A regression is reported in the receipt as a failed probe with check ID `scoped-go-test` (`domain.ScopedCheckID`); L0 accepts that one ID besides the declared checks, only with result `fail`, and treats it like a failed required check of the current delivery: the item goes to rework without a re-run, and a new delivery starts clean. A passing scoped probe is not reported. A single test unstable enough to fail twice on the delivery and pass on the base sends the item to rework once.
2. **Probe result reuse.** A plain probe check's result is keyed by `(tree, command)` — the Git tree the probe ran against and the exact check `spec` text. A later verify of the same key (the same pre-merge tree re-verified post-merge, or a re-verify after a no-op rebase) reuses the recorded result instead of re-running the command; the reused evidence's hash is recorded as `reused_from` on the receipt. Reuse is local to the node that ran the probe; it does not apply to `mutation` or `fail_on_base` checks, which run against two different trees, or to a bundle, which has no Git tree. Only a `pass` is stored and reused. A `fail` or `inconclusive` result is never reused, so the one re-run that a failed check is granted (§4.5) executes the command again, and a failure stored by an earlier version is ignored. A passing result of a script outside the repository is still reused for the same tree and command.
3. **Batch suite.** L0 tracks merges landed since its last batch-suite run. Once that count reaches a merge threshold (default **5**) or, with at least one merge still unverified, an idle window elapses since the last merge (default **15 min**), it schedules the full suite once against main's head: an ordinary `verifier` run (no new run kind), not tied to any one dossier, whose checks come from the policy pack's `verifier_scripts` (§6.1). The node runs it in a scratch checkout of main's head and returns the probe results; with no `verifier_scripts` in the policy pack, no batch run is scheduled. A batch result is never persisted as a dossier's `ProbeResult`, since it names no delivery; a failing check is reported to the team's notifier when configured (no dossier owner to address an inbox Ask to).
4. **Node-level verifier cap.** A node runs up to `verifier_concurrency` verifier runs at once on top of ordinary model runs: default `max(1, cores/8)` from the process's live CPU set, or `verifier_concurrency` in `node.json` (§9.3; omitted or `0` keeps the default; negative values are rejected). Ordinary worker runs exclude verifiers, so model runs do not delay verification and vice versa; excess queued verifier work stays queued for another node or this node's next free verifier capacity.
5. **Merge leases never wait for a model run.** A node keeps dedicated capacity for short, deterministic merge runs on top of worker concurrency, so queued merges run even when worker capacity is full.

---

## 5. Audit

### 5.1 Detector catalog (kernel, deterministic, zero tokens, real time)

| Detector | Condition (default) |
|---|---|
| `idle_wait` | Dossier `waiting_on ∈ {l2, l3, human}` with no event for 2 h (L2) / 8 h (L3). Human: past an open Ask deadline, or with no open Ask unless a delivered item awaits approval. L2 waits exclude a current coordinator run in an accepted provider retry window (§8.5) |
| `loop` | Same `failure_class` on two consecutive attempts, unless a current-intent worker or verifier has a live lease with recent progress (§8.3) |
| `loop` (repeated deliveries) | The fourth delivery under one goal revision, or the sixth delivery of the item (§4.5). Same alert kind and addressee as the loop above, raised once per revision and once per item; it stops nothing |
| `budget` | A dossier's token or wall-time cap crosses 70 / 85 / 100% (§10.1). Cost is never alerted |
| `delivered_unconfirmed` | `delivered` for more than 72 h |
| `zombie` | Approaching auto-park (2 days before `auto_park_days`) |
| `credential_invalid` | Probe failure on a credential pool (§8.1) |
| `ready_unrunnable` | Dossier ready for 15 min with no eligible node/runtime; alert MUST name the cause (invalid account, missing capability, declaration mismatch, model tier mismatch) |
| `dispatch_stall` | Run enqueued 15 min without a lease, one alert per role. Not raised while every pool that could take the run has a scheduled retry, or while one returns soon (§8.5) |
| `run_silent` | A leased, heartbeating run with no runtime event or verifier command output for 20 min (default; operator flag), unless its pool sits in an accepted RetryAt/backoff window (§8.5). Root cause `run_silent:<pool>`; resolves on the run's next event or on run end |
| `l3_absent` | An addressee who has ever had an L3 principal issued (any headless L3 counts) has not authenticated an API call for 2 h, while they have an open P0/P1 Ask addressed to them (§7.6, §8.3). A hosted L3 authenticates with the same human token as the member's own interactive L3, so neither ever advances an L3 principal's own heartbeat; a member counts as present instead while their `hosted_l3_heartbeats` row was seen within the same 2 h, carries no unavailable reason, and has a started session — the same rule the Team view's L3 presence uses (§7.6), so the two agree. An L3 that was never seen counts as absent only once the oldest of those Asks has been open for 2 h. Root cause `l3_absent:<addressee>`; resolves once the L3 (or hosted session) is seen again or the Ask closes. Always P0 to the owning human ("your L3 is not picking up work"); when the addressee is a registered member with a `deputy_id`, a second P1 copy (`l3_absent:<addressee>:deputy`) addresses the deputy |
| `node_lost` | A node has sat `node.lost` for >=10 min without its last heartbeat reporting it draining (§8.3, §9.3). Root cause `node_lost:<node>`; P1 to the node's owner; resolves on `node.recovered`. A drained node's final heartbeat (`draining=true`) logs `node.lost` reason `drained` and never reaches this detector, so a rolling restart (drain -> exit -> new instance) never pages |
| `node_flapping` | A node has gone `node.lost` 3 or more times within 1 h, for any reason (§8.3). Root cause `node_flapping:<node>`; P1 to the node's owner |
| `base_broken` | A verifier receipt of an item with one repository reported packages that also fail on the base commit within the last 24 h (§4.11). One alert per repository, root cause `base_broken:<repository id>`, FYI to the owner of the latest item that reported it; the message names the packages reported in the last 24 h. Not repeated while open; resolves once no receipt reported such a package for 24 h, so it stays open up to 24 h after a repair |
| `node_duplicate` | A node ID's heartbeat replacing one non-draining instance with another, by itself, is an ordinary restart without drain (crash, `kill`, `systemd restart`) and raises nothing: the first sighting of a new instance can't tell a dead old process from a live one. Raised once the superseded instance still sends a non-draining heartbeat while the current one is live (within one lease TTL of its last heartbeat) more than 5 min after the first instance change of the overlap: that lets a rolling restart start the new process before draining the old one (§8.1) while still catching two processes genuinely alternating (§8.3, §9.3). Root cause `node_duplicate:<node>`; P0 to the node's owner. Resolves on its own, reason `single_instance`, once one instance has heartbeated alone for a full lease TTL. A fresh instance replacing a draining one never raises this |

Detector alerts are routed through the inbox (§7.4) with root-cause aggregation.

### 5.2 Auditor
- An auditor is a run, preferably on a different vendor than the work it audits, reading the replica only.
- It judges **process semantics only**: deviation from OKR/intent, over-building, misprioritization. It does not review code and MUST NOT duplicate detector checks.
- **Triggers:** second rework begins; dossier enters `delivered`; dossier crosses 50% of its token or wall-time cap; random sample of active dossiers (default **5%** per day). There is no periodic full audit.
- Triggers are served in priority order: second rework → 50% budget → delivered → random.
- Auditors MUST NOT steer L1/L2. Findings attach to the dossier; L3 receives summaries and decides; `P0` findings also go directly to the human (§7.4).

### 5.3 Finding lifecycle
Fields: `id`, `dossier_id`, `category ∈ {intent_deviation, over_building, misprioritization}`, `severity ∈ {P0, P1, P2}`, `evidence_refs` (MUST be non-empty), `recommended_action` (MUST be actionable), `scope`, `expires_at`, `state`, `auditor_run_id`, `policy_pack_ver`.

States: `open → acknowledged → acted | dismissed`; `open|acknowledged → expired` after `finding_ttl` (default **72 h**) without a decision. An expired finding counts as a false positive unless it is also a hit, in which case it counts in `acted_or_hit` (§5.5). An L3 dismissal is a provisional label; dismissals traceable to a human's own words are reported separately.

A drafted `P2` `intent_deviation` whose only claim is about the delivery's own approach-report format or requirement traceability (for example a missing or malformed `Approach:` close-out line, or a gap mapping changes to numbered requirements) never enters this lifecycle: it is a presentation detail, not drift from intent, and it is the single largest source of false-positive findings, auto-acknowledged by an L3 script on sight with no owner decision made. L0 keeps it out of the finding table and records a `finding.noted` audit event in its place (dossier_id, category, `reason_code=approach_report_format`); it is never opened, decided, dismissed, or expired, so it cannot be back-filled into `acted_or_hit`, `dismissed`, or `expired` and the precision denominator stays honest. Findings stay for behavior or requirement gaps.

### 5.4 Dedupe, cooldown, quotas, anti-oscillation
- Dedupe key: `(dossier_id, category, evidence hash set)`.
- Cooldown: one finding per `(dossier, category)` per **4 h**.
- Per-L3 daily cap on non-P0 findings: default **10**; findings beyond the cap are ranked by severity and the rest are held in the dossier view only. P0 is never capped.
- Per-shard cap: default **3** non-P0 findings per hour; overflow is dropped, not held. P0 is never capped.
- Rework caused by a finding carries `provenance=audit`. While the latest execution run at the current intent has that provenance, no further audit is triggered. The same evidence hash also does not trigger another audit.

### 5.5 Hit definition, precision, catch rate
A **hit** pairs one finding with one human active correction (§13.1) when all hold: same dossier; same category; finding created before the correction and within **24 h** of it; finding actionable; finding not dismissed. Each finding and each correction matches at most once (greedy by earliest finding).

- `precision = acted_or_hit / (acted_or_hit + dismissed + expired)`; target ≥ **0.8** (i.e., false-positive share ≤ 20%).
- `catch_rate = hits / human_active_corrections`.
- Catch rate is **diagnostic only** and MUST always be displayed paired with precision and findings per 100 dossiers. Neither is an optimization target for automated evolution.

### 5.6 Blind sampling for misses

Each week L0 deterministically draws `blind_sample_rate` (default **5%**, minimum 1 when the population is nonempty) from all items confirmed in the last complete UTC ISO week, including items with findings. The draw is independent of confirmation order and time within the week.

Each open sample, including previously drawn samples, can have one live reviewer run with trigger kind `random_sample`. The run uses the confirmed delivery's worktree and is last in the fleet queue (§4.3). At most one sample review in the ledger holds a live lease at a time; the others stay queued and do not count toward `dispatch_stall` (§5.1). Vendors with any succeeded worker run on the item are ineligible across all intent revisions, including runs that performed rebases. Among the remaining pools, the scheduler prefers a vendor other than the latest approving reviewer’s vendor, if there was an approval, using the normal eligibility and quota rules (§4.3). If no pool qualifies, the sample stays open. A run waiting for quota stays queued. Any ended sample run delays the next one by six hours, whatever its outcome. The single-repository reviewer limit (§4.4) still applies. A sampled delivery that the reviewer cannot check out, including a multi-repository delivery, stays open until a person records its result with `teuet blind-sample review`. L3 cannot record the result.

The brief contains the goal, acceptance checks, changed files, and review rules. Earlier attempts, reviews, probe results, findings, notes, and the fact that this is a sample are omitted. The reviewer may request changes only for an unmet acceptance criterion, a wrong result in normal use, or a change to data that must stay unchanged. Style, naming, and rare edge cases do not qualify. A request for changes cites the file and line, gives a command or steps reproducing the error, and states in one sentence whether the current merge target still has it.

An approval records `reviewed_clean`. A request for changes records `missed_drift` with category `intent_deviation`, saves the reasoning in the sample notes, and opens one ordinary P1 finding with the same reasoning for L3 to act on or dismiss with a reason. A defect fixed after the sampled delivery still counts. Sample reviews leave item state, verdicts, rework count, and holds unchanged and do not merge or rework the item. They are excluded from the item’s token, wall-time, tier, and first-pass measurements. Sample findings are excluded from audit precision, catch rate, and findings per 100 items. Misses feed evolution signals (§6.2). Audit lenses and human-curated evaluation sets remain separate.

For samples reviewed in the reporting window, the efficiency view, page, and CLI report reviewed samples `n`, judged wrong `k`, L3 dismissals among those `m`, and `k/n` with a two-sided 95% Wilson interval. Only reviewed samples enter `n`. The report names and links the items judged wrong and keeps dismissals in `k`. The share and interval are available for any positive `n`. This number measures how often a reviewer of another vendor judges an item wrong. It gives no ground-truth determination.

### 5.7 Cold start
`EvaluateAuditColdStart` scores externally produced predictions against human-curated historical cases recorded on or after the split. A human or L0 can supply a lens ID for a policy pack or proposal to record lens-specific evidence. An active audit lens enters a live brief only after its exact ID, name, category, and prompt pass held-out precision ≥0.8. New or edited lenses without passing evidence stay out of live briefs. The regular audit triggers still run.

A human or L3 operator runs this gate with `teuet eval cold-start --lens <id> [--policy-pack <ver>|proposal:<id>] --split-at <time> --predictions <file|->` (`POST /api/v1/audit/cold-start` on a team server), supplying the externally produced predictions as a `{eval_case_id: category}` JSON file or stdin. The command prints the resulting `ColdStartEvalReport` (precision, catch rate, pass/fail, sample sizes).

---

## 6. Evolution (harness self-improvement)

Evolution changes the harness — routing, templates, lenses, rules — never model weights.

### 6.1 Genome structure and versioning

| Track | Contents | Attribution | Change path |
|---|---|---|---|
| `router_state` (fast) | Routing table, capability posteriors, reviewer weights | Per run | Online bandit, auto-applied within bounds, auto-rollback |
| `policy_pack` (slow) | Brief templates, review and audit lenses, rules (≤15), tag-scoped anti-patterns, non-forbidden thresholds, verifier scripts | Per dossier (pinned at creation) | Replay → shadow → canary → human one-click approval |

Each version: `{track, ver (monotonic), sha256, parent_ver, created_by (proposal id or human), created_at, diff}`. The team shares exactly one genome lineage; individuals MAY override only notification and authorization preferences. `policy_pack` versions SHOULD be exportable as shareable packages.

### 6.2 Signals
Verdicts (including relayed, weighted per §7.5), overturned AI decisions, active corrections, audit misses and false positives, recurring attempt failures, post-confirmation defects, `router_state` step-cap overflow (§6.7).

### 6.3 Proposal generation and throttling
- Proposals are signal-triggered, never scheduled. A proposal is generated only when the same failure pattern recurs **≥3 times across ≥2 dossiers**, or the equivalent count of corrections / audit misses accumulates. After a failed proposer run none is queued for one hour, whatever the evidence is.
- Rule-type proposals are disabled until **50** confirmed dossiers exist.
- At most **3** proposals per week; proposals expire after **14 days**; there is no "defer".
- Every proposal MUST name the historical failures (dossier ids) it would have blocked, and its ladder rung (§6.9). Stale-rule deletion triggers are the exception: they name the rule id and may omit dossier ids.

Proposal fields: `id`, `track`, `layer ∈ {routing, policy, audit}`, `ladder_rung`, `diff`, `named_failures[]`, `replay_report?`, `shadow_report?`, `canary_report?`, `state ∈ {draft, replaying, shadowing, canary, awaiting_approval, promoted, rejected, expired, rolled_back}`, `expires_at`.

### 6.4 Evidence channels (cheapest first)
1. **Offline replay** (primary filter): evaluate against the labelled set of historical corrections and escaped defects.
2. **Shadow run:** old and new policy run on the same dossier; only the old one's output takes effect. Paired design; measured on proximal metrics (first-pass acceptance, run-level cost, post-hoc confirmed P0/P1 rate).
3. **Online canary:** clustered by KR/shard, stratified by complexity tier and task type; **sequential non-inferiority** (§6.6).

### 6.5 Experiment isolation
- Three layers — routing, policy, audit — each with at most **one** active experiment.
- Execution and audit MUST NOT co-evolve in the same window: while testing execution, audit config is frozen, and vice versa.
- Promotion decisions use only external ground truth: confirmed rate, active corrections, escaped defects. AI-to-AI ratings MUST NOT be a primary metric.
- Compare arms within 24 h enrollment slots measured from experiment start. This blocks by time before dispatch selects a credential pool. Stop-loss can trip in any slot, and promotion requires evidence in every enrolled slot. The report includes all enrolled dossiers in the arm totals.

### 6.6 Assignment, pinning, and intention-to-treat
- New dossiers are randomized to arms at creation (cluster by KR/shard, stratify by tier and task type); initial canary share default **10%**.
- `policy_pack_ver` is pinned at dossier creation and stays for the dossier's lifetime. The observation cutoff is the experiment window end (default **14 days** from experiment start), not 14 days after each dossier becomes terminal.
- Each run records actual exposure (config, model, vendor switches, intent rev). An emergency policy rollback MAY rewrite non-terminal pins to the restored version and count those as `pin_deviation`. Analysis still uses the initial assignment.
- **Intention-to-treat:** both arms include all enrolled dossiers — parked, cancelled, unfinished. Report per arm: enrolled count, **activated count**, confirmed-within-window rate, unresolved count, cost, interventions. Analyzing only confirmed dossiers is forbidden because it rewards parking hard work.
- **Activation:** a dossier activates when a completed non-shadow run uses its assigned policy. Report `activated_count` per arm. If the sample is sufficient but no treatment dossier activated by window end, keep the baseline and report `uninformative`.
- **Instruction drift** blocks evaluation. In each canary arm, compare each pool and adapter’s reporting runs with its first reported digest in run start order. Shadow compares the two runs only within the same pool and adapter. Missing digests are reported as unavailable (K7) and remain eligible evidence.
- Before starting, each experiment MUST pre-register: minimum meaningful effect, observation window, stop-loss line, non-inferiority margins.
- Non-inferiority defaults: post-confirmation defect rate margin +2 percentage points (absolute); active corrections per confirmed dossier margin +10% (relative); one-sided α = 0.05 with an always-valid sequential test (e.g., mixture SPRT). Pass = guardrails non-inferior **and** cost lower or process simpler **and** the treatment arm activated. If evidence is insufficient at window end, the baseline is kept.

### 6.7 Promotion tiers

| Change | Gate | Approver |
|---|---|---|
| `router_state` weight updates | Online bandit. Each weight change is clamped to the step cap (default ≤10% relative per hour) and stays on this track | Automatic |
| `router_state` beyond the step cap | The excess is clamped, not applied, and the event records both the requested and the applied weight (below). Recurring excess on the same arm or reviewer pair becomes a `policy_pack` proposal through the normal funnel | Human one-click, via the proposal below |
| `policy_pack` (templates, lenses, rules, thresholds) | Replay pass → shadow and/or canary pass | Human one-click (directly or relayed with verifiable `source_msg_id`) |
| Forbidden zone | — | Human edit only; never proposed automatically |

**`router_state` overflow.** The step cap in the row above is never weakened: the online bandit always clamps first. Each `router.updated` event additionally carries a `router_overflow` evidence list whenever a weight was clamped, naming the affected arm (`arm:<bucket>|<runtime>|<model>`) or reviewer pair (`reviewer:<worker>|<reviewer>`) and its requested vs. applied weight. Collecting these events (§6.2) clusters recurring overflow by that same key; ≥3 occurrences across ≥2 dossiers triggers a ladder-rung-2 (routing) proposer trigger exactly like any other signal (§6.3). A proposal answering it carries a `router_weight_adjustment` diff: a narrow change naming exactly one arm or reviewer pair and its target weight. Unlike a full `router_overrides` payload (still available for a direct human reset, and still a full-payload replace), promotion merges one adjustment into the *current* `router_state` and leaves every other arm, reviewer weight, and tuning field untouched. The proposal still passes through replay, shadow, and/or canary and still requires human one-click approval (§6.4, §6.7); nothing here bypasses the step cap, the 2-week cold start (§6.11), or that approval. Automatic drafting of the adjustment's target weight from the evidence (rather than a human or proposer run choosing it) is not yet implemented.

### 6.8 Cooldown and rollback
- After a `policy_pack` promotion: **7-day** regression watch; no further promotion in the same layer during it.
- `router_state` auto-rollback to the last good version when, over a rolling 7-day window with n ≥ 10, the escaped-defect rate or first-pass failure rate exceeds baseline by more than 2×. Manual one-click rollback is always available for both tracks.

### 6.9 Minimum-weight ladder
Every proposal MUST try rungs in order and justify skipping any:
1. Deterministic script or probe (zero tokens).
2. Routing adjustment.
3. Anti-pattern injected only for matching repo/stack tags.
4. Global rule — at most **15** rules, **one-in-one-out**; a rule unmatched for **30 days** is proposed for deletion.

The Evolution view derives, for each in-flight proposal, one plain-language `blocked_on` headline (awaiting replay / shadow evidence / canary start, router cold start, layer cooldown, canary gathering samples, candidate not yet activated, canary window not elapsed, awaiting human approval) and a `top_blockers` rollup counting those reasons across proposals, most common first. Both are derived read-only in L0 from proposal state, the funnel locks, and the canary report; terminal proposals carry no blocker. This reuses the `waiting_on` idiom (§2.1) rather than a parallel vocabulary, so a stalled loop is visible at a glance.

### 6.10 Forbidden zone (human-only)
Automated processes (proposer, auditor, router, L2, L3) MUST NOT modify: **metric definitions** (including the failure taxonomy and hit definition), **evaluation sets**, **visibility thresholds** (Ask and alert thresholds, inbox tier rules), **audit trigger conditions**, and **budget caps**. Metric definitions carry `metric_def_ver` and are frozen during experiments. The autonomy envelope and the writing of autonomy policy (§9.10) are likewise human-only; no automated policy-writer exists.

### 6.11 Cold start
Run **2 weeks** in shadow mode before any auto-promotion. Auto-routing per bucket starts at 30 runs; rule proposals at 50 confirmed dossiers. With insufficient samples, proposals argue from named cases, not statistics.

### 6.12 Statistical power (illustrative calculation, not data)
For a two-arm comparison of proportions reducing an overturn rate from 0.30 to 0.20 at two-sided α = 0.05 and power 0.8: `n ≈ (1.96 + 0.84)² · (0.30·0.70 + 0.20·0.80) / 0.10² ≈ 290` dossiers per arm. Small teams rarely reach this quickly, which is why replay, shadow (paired), proximal metrics, and non-inferiority are the primary instruments and distal burden metrics serve only as version-level guardrails.

---

## 7. Collaboration

### 7.1 Multi-L3 conflict protocol
**Append-only steers** (`scope=info`) never conflict and are applied immediately.

**State-mutating steers:**
1. **CAS.** The kernel applies the steer iff `base_rev == dossier.rev`. If the author had already seen the intervening change (i.e., it cites it in `overrides`) it is an informed override: applied and recorded.
2. **Reject + delta.** Otherwise the kernel rejects with the delta `base_rev → rev`.
3. **Auto-rebase.** The rejected L3 re-evaluates against the delta and resubmits with the new `base_rev`; orthogonal changes resolve here. If the resubmission reverses another author's change, it MUST set `overrides`, and the overridden author is notified.
4. **Owner decides.** If the overridden author re-asserts (a counter-override), the steer is **contested**. If the owner is a party, the owner's position applies immediately; otherwise the latest applied value stands, irreversible side effects on the dossier are held, and a conflict item goes to the owner. The losing position is recorded as a dissent in the owner's inbox.
5. **Final check** before irreversible side effects (§4.10 step 2).

An applied `approach` steer on a dossier waiting on L2 resolves its rework decision. In the same transaction, the kernel consumes that dossier’s pending wake triggers, records the rework, clears the L2 wait, and submits the worker for enqueue with the steered approach under normal dispatch rules. Any coordinator already assigned that dossier has a stale base revision. Its decision cannot change the dossier or retry the resolved wake. Other dossiers in the shard keep their triggers.

Routing and goal are separate override positions within `goal_acceptance`. Reversing another author’s effective routing steer requires a routing citation. Reversing a goal steer requires a goal citation.

**Rate limits** apply to approach and goal steers per author per dossier, at most **2** per **30 min**. A third is refused. Routing-only steers consume no corrections and open no consolidation Ask. In the same transaction as `steer.rate_limited` with reason `consolidate_intent_revision`, the kernel opens a P1 `product_tradeoff` Ask to consolidate the corrections into one intent revision after the window clears. The Ask goes to the human author, the verified human represented by a relayed steer, or the L3 author's token owner. If the L3 has no registered token, the dossier owner receives it. The Ask is advisory and repeated attempts reuse the request while it is open or was opened in the last 30 min. Two mutual reversals between different authors within 30 min automatically mark the steer contested (step 4).

### 7.2 Owner resolution
The owner resolves a contested item by issuing a state-mutating steer (or verdict) that cites the conflict. Unresolved contests time out per the inbox rules (§7.4) with safe default `keep_waiting` for the held side effect; non-irreversible work continues.

### 7.3 Objective priority, order and limits
Humans set a total order over Os; ready work is served in the queue order of §4.3. Three settings adjust it without a new goal revision or a correction. `teuet order` replaces what an item waits for (§2.1); a start cannot be ordered while its worker runs. `teuet limit` caps the leased worker runs of a key result or runtime, and 0 lets none begin. `teuet first` puts an item before the others of its Objective and priority: those a person put first lead, then the latest. A change leaves running work alone.

Each setting records who, when and why. What a person set, only that person changes. What an L3 set is a default for other L3s and for an L2 coordinator within its Key Result unless pinned, and a person can always change it. Dependencies given when an item is filed belong to nobody.

### 7.4 Inbox
**Sources:** Asks; contested-steer items and dissents; P0/P1 audit findings; detector alerts; daily relayed-verdict digest.

**Root-cause aggregation:** items sharing `root_cause_key` (e.g., `(quota_exhausted, pool_id)`) merge into one item listing affected dossiers; resolving the cause resolves the item.

**Supervisor-first delivery.** L0 initially routes its `post_merge_regression:`, `rework_cap:`, `l2_wake_budget_exhausted:`, `escalate_intent:`, `merge_retry_limit:`, and `consolidate_intent_revision:` product-tradeoff Asks to the supervisor, except P0 Asks and Asks on irreversible items. `l3 wait` still returns them to the supervisor. The item and question list show the opening time and the owner can answer throughout. L0 excludes them from the owner's decision count, notification and digests until there is no supervisor, the supervisor is absent by the existing presence rule (§5.1), four hours have elapsed, or the supervisor transfers the question (§4.5). Maintenance checks elapsed time and queues one owner notification with the reason, respecting quiet hours even if the current digest has already run.

**Tiers:**

| Tier | Contents | Delivery |
|---|---|---|
| P0 | P0 findings; irreversible-risk Asks due before next digest; dead-man alert; `credential_invalid` | Immediate push through the notifier command (§12.1), ignoring the addressee's quiet hours. If `deputy_id` is set and the deputy's own local time is not inside the deputy's own quiet hours, the deputy is pushed a copy. IM and email are not built in |
| P1 | Other Asks, conflicts, P1 findings, other detector alerts, digests | Batched digest every **4 h** in the addressee's `timezone` (`YYYY-MM-DD` plus local hour/4), not UTC. A batch due inside the addressee's `notification_prefs.quiet` window is held and folds, deduplicated by root cause, into the first batch sent after quiet ends. The same notifier delivers it |
| FYI | Zombie alerts and everything else | Dashboard only; FYI items open during quiet hours fold into that same first post-quiet P1 batch |

Each notifier request includes the optional `recipient` ID of the member receiving that delivery, including a deputy on their copy. Shared deliveries and role or fallback addressees without a member ID omit it.

**Timeouts and safe defaults:** default Ask deadlines — authorization 24 h, irreversible_risk 24 h, product_tradeoff 48 h, field_acceptance 72 h. On timeout, the `timeout_default` applies (park, route to deputy, keep waiting, take fallback). Irreversible actions are **never** auto-approved. There is **no** per-person cap on pending items.

**`l3 wait` long-poll (`GET /api/v1/l3/wait`):** a read, not a command (K1, K2, K4): it adds no object and makes no decision. It blocks on the caller's own existing outbox cursor (`--after`, or a cursor kept in a file the CLI's `--cursor-file` owns client-side) until an outbox event appears whose entity the inbox router (Aggregate, above) would address to the caller's principal — an Ask opened to them (any tier), a contested steer they own, or a P0/P1 finding or alert — or, when `--dossier <D>` is given, that dossier's next state change (e.g. to `delivered`), covering "wait until delivered" scripting. It ignores events addressed to another principal and keeps waiting. On a match it prints the new items and the next cursor and exits 0; on `--timeout` with no match it exits a distinct nonzero status (never 0, 1, or 2). This lets a remote-controlled L3 session idle on one cheap call and wake only for real work, replacing a human typing wakes into a terminal.

**Dead-man liveness:** `teuet deadman [--interval N]` repeats the daily-digest check above. Each tick additionally watches, read-only, the two channels that check itself depends on, paging only through its own local notifier (K1: L0 never writes for either guard):
- If the L0 API has failed continuously for `--max-unreachable` (default 15 min), it pages one P0 per outage, keyed by when the outage started, in a small node-local state file; a reachable check after recovery clears that state silently.
- Each reachable check asks L0 for the notifier status it last recorded (whether a push channel is configured, and how many of its most recent P0 pushes failed in a row). If none is configured, or the last **3** failed, it pages one P0 ("paging channel broken") so a silent primary channel is itself caught.

`deadman_notifier` in `node.json` (§9.3) makes `teuet node run` do the same check as a background peer inside the worker process: pull-only nodes already poll L0, so every node becomes an independent watcher with no new server or entity.

### 7.5 Relayed verdict verification and daily deny
- `human-relayed` verdicts MUST carry `source_msg_id` and `quote`. Relayed steers MUST carry `source_msg_id`. `teuet watch --verify-message` runs a separate command, not the notifier (§12.1). It must return `{"verified":true}`: the message exists, its author is `on_behalf_of`, and it precedes the write. Verdict checks pass the quote; steer checks do not. If the command is unset or does not verify, the write is rejected. A negative reply may report `reason` as `mismatch` or `unsupported`, which the refusal shows. A reason on success is invalid.
- Each day the kernel sends each human a digest of relayed and delegated verdicts and of steers recorded on their behalf. The human MAY deny a **verdict** within **7 days**. Denial sets `denied_at` and invalidates the signal for evolution. A confirmed dossier records `defect.reported` (reason `verdict_denied`). A still-reversible rejection, with no later run or attempt, is restored to `delivered`. Denying a steer is not yet implemented.
- A random **10%** of relayed verdicts are spot-checked by asking the human to confirm. Unchecked relayed verdicts carry weight **0.5** in evolution signals.

### 7.6 Delegates and offline continuity
- Each human configures a time zone and a **deputy**. Ask timeouts MAY route to the deputy.
- `notification_prefs.quiet` is an optional `"HH:MM-HH:MM"` window (local to `timezone`, wrapping past midnight when the end is earlier than the start, e.g. `"22:00-07:30"`) during which P1 and FYI items are held, not pushed; `team member set` rejects a malformed window. It is a pure function of these existing fields — no new entity — and never delays a P0 push (§7.4).
- OPTIONAL restricted headless L3 as offline fallback: MAY handle non-irreversible escalations; MUST NOT issue irreversible authorizations, create KRs, or produce `human`/`human-relayed` verdicts.
- The kernel generates an L3 brief on demand (open escalations, findings, conflicts, Asks, KR progress) so a human can resume in a fresh session without replaying raw events. L3 sessions consume summaries, not the raw event stream.
- The kernel records `last_seen_at` per L3 principal from every authenticated API call, including `l3 wait` (§7.4), in the same unaudited heartbeat shape as a node's (§8.3). The Fleet view — where supervision and runtime health already live, not Activity — shows each member's L3 presence in one compact row: **active** (with how long ago it was last seen), **idle** (ditto, once stale), or **not connected**, plus the member's own last activity when known. It aggregates across that member's L3 and any headless L3, so a covering headless L3 keeps the member present while their own L3 session is down. A member with no L3 ever seen and no node has nothing to report individually; such members collapse into one muted line naming them. The `l3_absent` detector (§5.1) uses the same 2 h bound and aggregation to decide when to alert.

### 7.7 Ledger selection and onboarding

`--home` overrides `TEUET_HOME`. Otherwise use the current repository's common Git
directory as its identity across worktrees. Prefer its joined profile, then its
project ledger, then the ledger at `~/.teuet` if that ledger serves the repository.
Outside a repository, use the default home if it contains a ledger or joined
profile. If a command needs a local ledger and none exists, suggest
`teuet init --owner <name>` or `teuet join`. Commands that use no local ledger
can run without one, including commands that connect to an explicit server.
`teuet home` prints the selection and reason. Project homes live under
`~/.teuet/projects/` with mode 0700 and a readable, distinct name. A single
locked, atomically replaced assignment file records paths outside the worktree.
A moved repository or conflicting claims stop selection and identify both paths.

`teuet join` accepts the full invitation at a hidden terminal prompt or with
`--link-file`. Existing member-and-token invitation links and the explicit
`teuet join <server> --member <member> --token-file <file>` form keep working.
Join never passes an invitation secret as a process argument or prints it.

Join detects installed vendor CLIs and qualifies their bundled adapters, or
qualifies the `--runtime` candidates when specified. Join reports missing and failed adapters. If it probed
candidates and has no qualified runtime to configure, it reports how to fix
qualification. An adapter can announce a
default model and tier in its handshake. Join retains existing runtime
declarations and saves new qualified runtimes with their pool IDs and defaults.
It authenticates with the invitation, registers the machine, and issues its
human, L3 and machine credentials. It uses the shared team genome lineage (§6.1).
Using the machine credential, it matches the checkout's normalized,
credential-free origin to a registered repository and installs branch
protection. Explicit repository mappings, capability declarations, and optional
L3 and IM bindings remain available (§9.3). For an unregistered origin it tells the contributor to ask a team
owner to register the checkout. Join then starts the profile's background
service unless `--no-service` was given, and reports readiness using the doctor
checks. Repeating join repairs incomplete steps using the existing profile or
the credentials staged before the request.

---

## 8. Reliability

### 8.1 Probes
The broker probes each credential pool every **10 min**. A probe is a read-only health/quota read and never starts a model turn. Each pool runs its periodic probes on its own loop in a short-lived adapter process of its own, so an in-flight run or a slow pool never blocks other readings. Credential failures open the pool's circuit and raise `credential_invalid`. Quota failures (`quota`, `429`, `RESOURCE_EXHAUSTED`) open it for failover (§8.5). `environment` and `failure` do not open it. Probe reports carry each pool's declared `vendor`, `models` and `model_capabilities` (`tier`, `efforts`, `tags`, `cost`) on the pool snapshot, which routing uses for tier/effort/tag/cost selection (§4.3) and the Fleet view renders per pool. An `auth`-class failure, from a probe or from a run, first tries the adapter's optional `login` operation before being reported; see §12.2 for the non-interactive-login-first flow and its device-login authorization Ask.

A pool its node's heartbeat no longer declares is retired (`pool_retired`): it is not routed, and its circuit and readings are cleared. A probe report from the pool's own node still stores the declaration and reading, but the pool stays retired; only a heartbeat changes that. A returning pool with a probe stored since retirement is available with it. Otherwise it is unavailable as `awaiting_probe`, which heartbeats keep, until the next probe report makes it available in the same transaction. A pool returning from `runtime_not_served` that has no probe waits the same way.

**Rolling restart order.** When replacing a node binary, a service manager or operator starts the new process first with the same node ID, home, and repositories, then sends `SIGTERM` to the old process so it drains its in-flight runs while the new process claims work immediately. Concurrency is counted per process during the overlap. Startup reaping skips adapter processes whose owning node process is alive, and worktree and temporary-directory reclaim skips runs that are leased or have a live process, whichever node process owns them. A draining node requests no further lease. It holds no lease for a check that waits for a verifier slot (§4.11), so that check stays queued for any other node process at once. Runs still in flight 75 minutes after the drain began are cancelled; a second `SIGTERM` or `SIGINT` cancels them at once.

**Items without a repository.** An operation on an external place (§4.10) runs the same way, except that its worker lease names the place. A run uses only a repository its item names; the node's only configured repository is no default. The batch suite (§4.11) belongs to no item and is the exception. For an item that names none:

- The worker starts in an empty workspace of the run, below the base directory of the worktrees and reclaimed with them. Only its subdirectory `output` is delivered. The first sentence of the prompt and `TEUET_OUTPUT_DIR` name it. On rework the node first unpacks the earlier bundle (`ReviewArtifact`) into it. After a successful run the node packs it as a `bundle` (§2.3). The receipt carries the manifest's hash as `DeliverySHA256`, the manifest and every file as artifacts, the list as `bundle_files` and the paths as `ChangedPaths`. An empty directory or the hash of the earlier delivery fails the run with `worker run produced no new result`. A refused bundle fails it with the reason. Both have class `failure`.
- The reviewer starts in a fresh directory of the run that holds the files of the bundle, all without write permission. Its review must cite a path of the bundle; the path alone is enough for a file without lines.
- Bundle content missing from the node's CAS is read through `GET /node/artifacts/{sha256}` and checked against its hash. A failure to fetch or unpack is an `environment` failure.

### 8.2 Dead-man switch
The kernel leader (advisory-lock elected) sends a daily digest. If the digest is not delivered by its scheduled time + **1 h**, an independent watcher (outside the kernel process) MUST alert through a secondary channel. Absence of the digest is itself the alarm.

### 8.3 Leases and fencing epochs
- Lease record: `{run_id, node_id, lease_epoch, lease_nonce_hash, expires_at, last_event_at, session_id}`. Nodes heartbeat every **30 s**; lease TTL **120 s**. A node with no heartbeat for one lease TTL is marked lost (`node.lost`) and leases no work; a fresh heartbeat clears it (`node.recovered`).
- `last_event_at` starts at lease grant and advances with adapter stream events or bytes from a verifier command's stdout or stderr. The node reports the timestamp on the lease heartbeat and the kernel normalizes it to its own clock. The timestamp feeds `run_silent` and `loop` (§5.1) and is stored outside the audit log, like `expires_at`. A worker run that has emitted a Progress event and then no adapter event for 20 min (a node constant, not a setting) is ended by its node the way the wall budget ends a run: the receipt fails with class `environment` and a message starting `run_silent` that names the limit. A run whose adapter never emits Progress is not judged by silence. Such failures count as environment failures (§4.6).
- Each heartbeat also carries `instance` (a random id the node generates once per `node run` process) and `draining` (the node's current drain state). `node.lost` records why in its reason code: `drained` when the node's last heartbeat before going quiet reported `draining=true` (an orderly shutdown, which the `node_lost` detector never pages — §5.1), `heartbeat_expired` otherwise. `instance` and `draining` live only in the heartbeat row, never audited, and let the `node_duplicate` detector (§5.1) tell two live instances of one node ID apart from an orderly drain and restart. The row also keeps `superseded_instance` (the prior `instance` a non-draining replacement displaced, cleared on a draining transfer), `superseded_since` (when that non-draining overlap first began, held fixed while the same two instances alternate), and `instance_changed_at` (when `instance` last changed), so the detector can tell a lasting duplicate — the superseded instance still heartbeating while the current one is live more than 5 min into the overlap — from an ordinary restart or rolling swap. A draining heartbeat from an instance that is no longer the current one renews only its own leases and changes nothing else about the node (not the current instance, draining state, runtimes, pools, or limits), and raises no `node_duplicate` alert; the node counts as available as long as its current instance is.
- A node that cannot read the answer to its lease request logs the cause once, and reports it on its heartbeats the way it reports a refused `node.json` (§9.3) until it has read a lease. The report names the field and what was expected, never the value.
- `session_id` is the adapter's runtime session id for that lease, once the node has seen it. The node reports it on the first heartbeat that carries it; the kernel records it on the run the same way, outside the audit log, and only the first time (a later heartbeat never overwrites it). The run's session id is then readable even if the run is later revoked or crashes before any receipt — see §8.7.
- Heartbeats are not audit events and do not write the outbox. Postgres stores them in an UNLOGGED table. SQLite stores them in an ordinary table. An L3 principal's own heartbeat (`last_seen_at`, keyed by principal and owner) uses the same shape and feeds the Team view's L3 presence and the `l3_absent` detector (§5.1, §7.6).
- Every receipt carries `lease_epoch` and artifact hashes; the kernel MUST reject receipts whose epoch ≠ current.
- When L0 refuses a receipt as invalid, the node, for a run of any role, writes the reason to its log and ends the run at once with a failed receipt of class `failure` that carries the reason and the measured usage.
- Revocation (goal or approach change, cancel, park, reclaim) increments the epoch, and on its existing live-message poll (§2.7) the node learns which requested runs have ended and cancels their active run contexts for every role without submitting a failure or raising an alert. On cancellation, detached check commands receive SIGTERM as a process group, followed by SIGKILL after a short grace period. The node releases the check workspace and returns the slot to the queue as soon as cleanup finishes. Merge cancellation can stop preparation and checks up to publication. Once an authorized protected-reference publication begins, lease cancellation does not interrupt the update or its outcome report.

A node's human owner may retire it permanently; the team owner (the principal `teuet init --owner` designates) may also retire another member's node once it is lost (`lost_at` set) or has never sent a heartbeat, but not while it is live. A retired node receives no new leases and its in-flight leases finish or expire normally. The kernel uses the existing token revocation path once those leases have finished or been reclaimed, or immediately if there are none. The node remains in history, audit, and metrics. Now and Team hide retired nodes by default and include them with `--all`.

**Member L3 selection.** One durable `hosted_l3_leases` row per member stores mode (`manual`, `hosted` or `paused`), selected runtime, epoch, hosting node and instance, proof digest, expiry and update time. The runtime is an opaque name. With no row the epoch is 0 and ordinary planning works. Selection persists across expiry and service restart. Every switch or pause compares the required expected epoch and advances it once, even for the same runtime or node. A manual switch immediately grants a **120 s** lease. A hosted switch waits for a fresh pull. Pause retains the runtime and clears the writer. Manual and paused selections block all host pulls until the owner explicitly selects hosted mode. L0 commits each transition, grant and renewal with its `host_l3.leased` audit and outbox rows.

**Owner controls.** `teuet l3 status` reads `GET /api/v1/l3/status`. The authenticated human or L3 sees only their own `member_id`, `mode`, `runtime`, `node_id`, `epoch`, `expires_at` and `updated_at`. Status never supplies a proof or renews authority. Only the human owner, without a session header, can change their own selection through `POST /api/v1/l3/switch`. No member argument is accepted. An old expected epoch fails with HTTP 409 `stale_epoch`. A supplied stale session fails even with the current epoch, and a live session gets HTTP 403.

| CLI example | JSON body |
|---|---|
| `teuet l3 switch --runtime alpha --expected-epoch 0 --new-session ./session` | `{"mode":"manual","runtime":"alpha","expected_epoch":0,"proof_hash":"<lowercase SHA-256 hex of proof>"}` |
| `teuet l3 switch --mode hosted --runtime beta --expected-epoch 1` | `{"mode":"hosted","runtime":"beta","expected_epoch":1}` |
| `teuet l3 pause --expected-epoch 2` | `{"mode":"paused","expected_epoch":2}` |

**Manual renewal.** Use the epoch you reviewed in status. The owner CLI generates a fresh random proof and exclusively creates a private 0600 file containing `<decimal epoch>.<proof>`. Use a new path per session. Select that file explicitly with the global `--l3-session FILE` for each planner command or MCP launch. Never replace an old file or refresh it from status. From the session's private directory, run the following in a separate foreground terminal with the same server and member's L3 token file. Stop with Ctrl-C.

```sh
while teuet --token-file ./l3.token --l3-session ./session l3 renew
do
    sleep 30
done
```

Each `POST /api/v1/l3/renew` with `{}` and the session header extends a live manual lease to 120 seconds from now at the same epoch. No node is needed. On failure stop writing and check status. After expiry the owner must switch again with a fresh file.

**Planner writes.** Send the usual credential and one `X-Teuet-L3-Session: <epoch>.<proof>` header. Use at least 32 printable non-space ASCII characters without commas from a secure random generator. Only the digest enters L0. In the mutation transaction, before effects or replay, L0 resolves the authenticated member and checks the epoch, proof digest, expiry and live instance for hosted writers. Once managed, dispatch, steer, verdict, work item and journal writes require this proof with bearer credentials or over the local socket. Goal edits (Objectives, Key Results, aliases, renumber and prune) require it only from an L3 credential: goals belong to the person, who changes them beside a hosted, manual or paused supervisor without a proof and without touching its lease. Human writes authenticated by the portal browser session may omit the proof in every lease mode and leave the lease untouched. Any supplied proof is still checked. Missing or stale authority returns HTTP 409 `stale_epoch` without business, audit or outbox writes. Journal writes also compare `expected_version` in that transaction and return HTTP 409 `conflict` on a version mismatch. Read access, human Ask answers without a session, and node/run work retain their own authorization.

**Local planning.** On the local owner's Unix socket, `objective renumber`, `okr prune --apply` and `claim --ref` use `POST /command`. For a managed member, `claim --ref` needs `--l3-session FILE`; the person runs the two goal commands without it. The CLI sends the same session header and L0 checks a supplied one in the mutation transaction. The socket still requires the local owner. The session grants no owner rights. A remote target or explicit bearer token cannot fall back to this transport. The prune preview remains readable without a session.

Keep human credentials and owner socket access isolated from automation. Give automated clients only the member's L3 credential and their own session file. A process with human access can omit the header and exercise owner powers, including changing goals and selecting a new writer. L0 cannot distinguish that process from the human. Keep credentials and proofs out of prompts, arguments, logs and ledger events.

**Hosted pull contract.** The supervisor uses the node credential. Only a registered, active node belonging to the member can host that member.

1. Register once with `POST /node/heartbeat` using `NodeID`, a process-local `Instance`, `HostRuntime` (the opaque runtime name), `Hosting: true`, `Draining: false` and no `HostedL3` report. L0 checks the member's selection inside the transaction that binds the instance. An incompatible registration leaves the binding and grant unchanged and returns `L3Epoch: 0`. An accepted registration returns the node owner's current `L3Epoch` (also 0 for no selection). Registration grants no writing authority. Use the same `HostRuntime` and `Hosting: false` on subsequent heartbeats, including those without a report after a refused pull. While waiting for a pre-migration lease to expire, these heartbeats keep only the same live registration fresh. They return no selection epoch and leave the lease unchanged.
2. Generate a fresh random proof. Send `POST /node/host-l3` with `{NodeID, MemberID, Runtime, Instance, Acquire: true, Epoch: <observed L3Epoch>, ProofHash: <lowercase SHA-256 hex of proof>}`. The instance heartbeat must be less than 120 s old. L0 compares the supplied epoch in the grant transaction and advances it once for an unheld or expired hosted selection of the same runtime. An absent row or expired pre-migration row can establish the runtime. A delayed acquisition fails even after switching away and back.
3. Every 30 s renew on the same endpoint with `Acquire: false`, the **granted** epoch and identical node, member, runtime, instance and digest. Send a hosted report each cycle. Renewal never acquires. If renewal returns `stale_epoch`, `host_l3_held` or `forbidden`, stop the session this host started, log the reason once and cease hosting for the rest of the process. On other errors leave the session running and retry next tick.
4. Before each launch write `<granted epoch>.<proof>` to a fresh 0600 file in the node state directory. Set `TEUET_HOST_L3_MEMBER` and `TEUET_L3_SESSION` in the session environment. The latter holds the file path and supplies the CLI default for `--l3-session FILE`, which takes precedence when explicit. Remove the file on launch failure, replacement or stop. Keep the proof out of arguments, logs and errors.

**Hosted instance.** The node heartbeat row tracks one hosted instance and its last heartbeat independently of the worker. A worker sharing the node ID cannot refresh or displace the hosted instance. A matching drain, replacement on the selected runtime or registration after host liveness expires revokes any still-live grant on that node in the same transaction. L0 advances the member epoch and retains the hosted runtime. Registering the original instance again cannot restore its grant. Omitting `HostRuntime` on a `Hosting: true` request retains the existing replacement semantics. Runtime-specific services must supply the name. An explicitly empty name is ignored.

**Hosted reports.** On `POST /node/heartbeat`, send the same `Instance` and a `HostedL3` object with `member_id`, the granted `epoch` and observed session facts. L0 checks the current hosted mode, node ownership, live non-draining instance, epoch and expiry in the transaction that updates hosted liveness and applies any restart P0 or attention Ask change. A stale report leaves these facts and effects untouched. A new epoch starts its own session, failure count and attention timer.

A separate host service omits `Runtimes` and `pool_ids` (or sends null) and sends no run leases. It reports node liveness until a worker registers. Older hosting nodes shared one instance slot. Migration keeps that identity and history intact. On these nodes an accepted host registration or report can advance node liveness until the first ordinary heartbeat takes over atomically. While a worker instance is present, the separate host cannot update its build, drain state, liveness or instance history for duplicate detection. Ordinary node heartbeats still refresh liveness when they omit `Instance`, including desktop MCP heartbeats after qualification. A combined worker and host sends its qualified `Runtimes` and configured `pool_ids` arrays, even if empty. Its ordinary heartbeat and run renewals still apply when its hosted report is stale.

**Hosted L3.** `teuet node run --host-l3` reads `host_l3` from `node.json` (§9.3): `member` and `runtime` (both required), `model`, `effort`, `extra_args`, `resume_args`, `wake_command`, `dir`, `context_policy` and `context_window`. It makes a node keep one L3 agent session alive for `member` in a tmux window named `teuet-l3-<member>` (a plain child process when tmux is absent from PATH), started with that member's L3 brief (`teuet l3 brief`) and instructed to loop on `teuet l3 wait`. The hosting process takes no worker leases, qualifies no runtimes and never replaces the binary; a separate `teuet node run` does the work of the node. `wake_command`, `context_policy` and `context_window` apply on the next heartbeat; `model`, `effort`, `extra_args`, `resume_args` and `dir` apply to the next launch, and a live session is not killed for them (a wake command runs in the current `dir`). Another `member` or `runtime`, or a removed section, needs a restart, because the lease, the registered instance, the session name and the launch record belong to them; the host refuses it once in its log. Hosting uses the same lease/heartbeat shapes as above, with no new top-level entity:
- The node reports `session_id` (the tmux name `teuet-l3-<member>` once started), `exited`, `restart_attempted` and `restart_ok`. L0 stamps `hosted_l3_heartbeats.last_seen_at` without auditing liveness. Older sessions use the human token by default, so their wait calls never advance `l3_heartbeats`. The `l3_absent` detector and the Team view (§7.6) use both heartbeat sources.
- The node restarts an exited session with the latest brief. Optional `resume_args` replace `extra_args` on restart, including the first launch of a restarted hosting process. The node records each member's launch in a private file in its state directory; an unreadable record counts as absent. If that resumed first launch exits before the session is stable, the next launch uses `extra_args` once. A first start with no record and context rotation use `extra_args`. The runtime manages conversation IDs.
- A session becomes stable only when a tick observes it alive at least **10 min** after launch. A failed restart or an exit before that observation counts once toward exponential backoff (5 min doubling to a 60 min cap). The node reports `exited` throughout backoff and recovery so the node and L0 reset the failure count only on observed stability. Three consecutive failures raise a P0 to the member (`hosted_l3_failed`, §7.4). The node logs consecutive identical tick errors once to stderr.
- The host rejects member names containing `.` or `:` before invoking tmux because these characters separate target components. It targets the exact tmux session (`=teuet-l3-<member>`, with a trailing `:` for pane commands).
- A human may attach to the tmux window (`tmux attach -t =teuet-l3-<member>`) and type to the L3 directly; that is the human's own session from that point, so input there is not mediated by the kernel. Fleet shows each hosted member's L3: which node, up since when, its restart count, and its last wake (from the same L3 presence read as §7.6).
- **Context management.** The hosting node applies its context policy locally on its own clock (K1). A versioned journal preserves a checkpoint for compaction or for a fresh session, whose capped brief carries the latest version.
  - **Journal artifact.** `teuet l3 journal set --expected-version <version> [--ready]` reads status vs goals, ordered todos, decisions and owner directions, and lessons from stdin (up to 256 KiB). Use the version of the journal the update is based on, as shown by `teuet l3 brief` or `teuet l3 journal show`. If no journal exists, the expected version is 0 (the JSON brief omits `journal` and show reports version 0). The write request requires an explicit `expected_version`. In one transaction L0 compares it with the current version and, if they match, appends the successor with its audit and outbox rows and preserves the earlier versions. A mismatch returns a conflict with the current version, including for `--ready` writes. The check is independent of hosted member leases. `--ready` marks the new version fit for soft compaction or rotation. Hard rotation can use a saved draft.
  - **Capped brief.** `teuet l3 brief` folds the owner's latest journal into the kernel facts it already carries (objectives/KRs, open asks, conflicts, findings, recent relayed verdicts, escalations, evidence), with every list summarized to a count plus its top 5 rather than a fuller one (a Key Result carries dossier counts, never its dossier id list; an open finding carries its id, severity, category and one line of action, never its evidence), and a target of **10 KiB** for the whole JSON rendering: a fresh session's context budget is scarce, so the brief stays small next to it. The journal's own fields (`version`, `ready`, `author`, `at`) and its `body` are always carried; only `body` is capped (4000 bytes, cut on a character boundary), and the full, untruncated journal is always available from `teuet l3 journal show`. The brief's free-text intent guidance is the only field dropped when the rendering exceeds the target.
  - **Thresholds.** Both require a known context window (K7). The soft threshold is context-left at or below **35%**. The hard threshold is at or below **12%**. Soft preparation is sent once per crossing as soon as context-left is at or below 35%, even while the session is busy; the runtime queues the message and reads it between steps. Compaction and rotation at both thresholds still require an idle session. A session is idle when its matched registration file reports `status` `"idle"`, or when `teuet l3 wait` is running in its pane; a missing or unknown `status` counts as not idle, so only `teuet l3 wait` applies. A non-hosted session can apply the same thresholds to its own reported usage.
  - **`context_policy`** accepts `compact` (also the default when omitted), `rotate`, or `off`. At the soft threshold, `compact` and `rotate` send the same preparation message once per crossing. It asks the session to review progress against its goals, update the journal and any lasting rule, store the journal as ready, and resume waiting. After sending preparation, the host reads the latest journal version from the brief, using 0 if none exists. If the read fails, the host retries on the next qualifying idle tick. The host acts only when the latest stored journal is ready and its version is strictly higher than this baseline. A journal saved before the baseline read completes may require another ready save. The host rechecks that the session is idle after finding the ready version. A reading above 35% re-arms the soft sequence. A host restart can resend a pending preparation message.
    - **`compact`** completes the soft sequence by sending `/compact`. The optional `wake_command` supplies a program and arguments for all context wakes. The host runs it directly with the wake message as the final argument, the session launch environment and working directory, and a 60-second timeout. The message carries no session proof, and the proof file path is conveyed through the environment. Without a wake command, the host uses tmux to clear partial input, type the literal message, and press Enter. At the hard threshold it sends the same command directly, once per hard crossing, and starts a **2 min** settle timer after successful delivery. The host rotates only after that timer elapses and a known idle reading is still at or below 12%. A reading above 12% clears the pending fallback. A successful hard compaction command also satisfies the soft crossing. After either compaction, the host uses the first reading above 35%, even while the session is busy, to send one reminder to reread the project guidance and journal, then continue.
    - **`rotate`** completes the soft sequence by starting a fresh session. At the hard threshold it rotates immediately with the latest journal, including a saved draft.
    - **`off`** reports context without sending wakes or rotating. Crash restarts still apply.
  - **Context-left reporting.** The host walks the tmux pane's process tree to find a Claude session registration in `~/.claude/sessions/<pid>.json`, regardless of the configured runtime name. The registration's `procStart` must match the live process's start time. The registration's `sessionId` must match exactly one transcript at `~/.claude/projects/*/<sessionId>.jsonl`. If the pane, registration, or transcript usage is unavailable, the host reports a reason. The host compares the transcript's latest usage with the optional positive `context_window` declared in `host_l3` in tokens. A Claude `compact_boundary` supersedes earlier usage. Its positive `compactMetadata.postTokens` supplies the token count until a later `message.usage` appears. A missing or nonpositive count at the boundary is reported as `compacted_usage_unavailable`. Without a declared window the host reports `context_window_undeclared`. An unavailable reading prevents compaction and rotation. Context wake delivery errors, including an unavailable tmux session, are logged and retried on the next qualifying tick. Only successful delivery marks a crossing as woken. The hosted L3 status carries the reading or the reason.
  - **Hosted usage reporting.** The same transcript scan reports cumulative session tokens and
    optional parts, deduplicating assistant message IDs and retaining usage across compaction.
    L0 records an increase against the member and transcript session ID in
    `hosted_l3.token_usage` at most hourly, with a final reading at session end when available.
    After losing its lease, an active node may send final usage for its owner under a positive
    epoch no newer than the current lease epoch. L0 applies only the final usage, leaving the
    lease, hosted instance, hosted heartbeat, alerts and asks unchanged.
    The audit event retains the cumulative high-water reading so a resumed or repeated
    session report cannot recount earlier tokens. Transcript reads that fail carry a reason.

  - **Fixed first prompt.** On first start, restart and rotation the host sends a fixed opening message with paths to the brief and an optional operator-maintained `l3-guidance-<member>.md` beside it. The guide can point to project roots and durable local decisions. Its contents stay on the node, outside the brief and ledger. Read the brief (journal first on rotation), any guide and applicable project `AGENTS.md` in full. Check live state, dispatch authority and holds before acting. Report missing required context or conflicts and withhold dispatch until resolved. Resume `teuet l3 wait` when idle. These instructions grant no permissions. Operators taking over outside the host follow the same checks. The brief file a hosted session starts from is the node's `teuet l3 brief --json` output, the same capped JSON a plain restart or a human reattaching would read. The node decides and acts on its own clock (K1); its heartbeat reports the rotation alongside the ordinary hosted-L3 facts above. A rotation is an orderly hosting-lease event under the same epoch, not a crash: it never advances the restart counter above and never counts toward the three-consecutive-failure P0.
- **Attention signal.** A hosted L3 session runs with its member's normal permissions and no one attached, so a permission or input prompt can stall it. The runtime adapter contract carries an optional `attention` signal (`awaiting_approval` | `awaiting_input`): for `claude`, the session's own notification hook calls `teuet l3 attention --kind awaiting_approval|awaiting_input` to record the signal node-locally; adapters without hooks may classify only the recent lines of the pane tail. The hosting node forwards the signal to L0 on its heartbeat and never answers the prompt. After **5 min** still waiting, L0 opens one P1 `authorization` Ask to the member, root cause `l3_attention:<member>`, with a Fleet deep link (`#/fleet`) and the `teuet node attach` command. The Ask closes as `answered` when the session reports activity again.

**Node upgrades.** L0 advertises a target version in heartbeat responses. Release builds check it locally. `upgrade_policy` in `node.json` (§9.3) accepts `notify` (default, raises an attention item for an available upgrade), `auto`, or `pinned <version>` (reports only that target). Both `teuet node upgrade --to <version>` and auto download the release, verify its checksum, run the candidate's `node doctor` with the ledger home and node identity, then swap the installed binary and keep the previous one. Manual upgrades override policy and require a restart; a service manager or operator starts the new process first and then sends `SIGTERM` to the old process so the new one takes work immediately while the old one drains (§8.1). Auto uses the same order: after the swap it starts the new process with the same arguments and environment, waits for the new process to report a heartbeat within one lease TTL, and only then drains the old process. If the new process fails to start or does not report a heartbeat within one lease TTL, auto stops it, restores the previous binary, reports the failure through the existing owner attention item, and keeps the old process running. A checksum or doctor failure leaves the installation untouched. Manual upgrades report the failure on the command line, and auto reports it through the existing owner attention item. After a swap, the service manager or operator handles restarts, and `teuet node upgrade --rollback` restores the previous binary.

**Node service.** `teuet node service install|uninstall|status [--host-l3]` writes and enables a per-user background service that runs `teuet node run` for the joined profile, so a node keeps pulling work after the terminal that started it closes: a systemd `--user` unit on Linux, including a WSL guest once systemd is enabled there (`systemd=true` under `[boot]` in `/etc/wsl.conf`); a launchd LaunchAgent plist on macOS. Native Windows has neither, so `install`, `uninstall`, and `status` there print the WSL instruction instead of touching anything. The unit/plist records the resolved home (`--home`) and the PATH this process had at install time, so the service uses the same profile and the agent CLIs and `go` that `node run` shells out to resolve the same way a service manager starts it as they did from an interactive shell. `--host-l3` installs a second, separate service, running `teuet node run --host-l3` instead, so a machine's worker and its one hosted L3 session install, start, stop, and are removed independently of each other. The definition sends the stop signal to the node process only (`KillMode=mixed` on systemd) and sets a stop limit of 80 minutes (`TimeoutStopSec`, `ExitTimeOut`), longer than the drain limit (§8.1), so the service manager does not end a draining node first. Service names include the resolved profile identity. Both `install` and `uninstall` are idempotent: installing over an already-installed service rewrites the unit/plist and restarts it; uninstalling an absent one is a no-op. `status` reports active or inactive and the command to follow its log (`journalctl --user -u <unit> -f` on Linux, `tail -f` the recorded log file on macOS).

### 8.4 Orphan reclaim
On lease expiry the kernel increments the epoch, marks the run `lease_lost`, and re-queues the work (class `environment`, no rework charge). The node stops the old run when it learns the lease has ended (§8.3). Any new side effect must still pass the fence (§4.10).

### 8.5 Failover herd control
- One circuit breaker per credential pool/account, opened once per incident (not per dossier). Before the vendor's `retry_at`, a successful probe closes it only with a measured positive quota. A login check alone cannot clear the hold.
- The node subtracts the runtime's reserve from the measured remaining percentage and subtracts the same share of capacity from remaining units when both unit fields are available. It rounds the reserved units up and clamps adjusted readings at zero. Unavailable readings stay unavailable. Zero fleet quota uses the existing exhaustion path for new work. Running work continues, and a later positive adjusted probe can reopen the pool for work before the vendor reset. The quota window carries the actual remaining percentage (when available) and declared reserve for display only.
- A reserve of **100** means that the fleet uses nothing of the account through that runtime. The node neither qualifies nor probes it, makes no call to the vendor, and reports the pool with nothing left and 100 % reserved. That report closes the pool without a failover alert and resolves an open one. The runtime stays declared and on the heartbeat, so work that can only go there waits for quota. Runs in progress finish. A lower value qualifies the runtime and takes it into use at the next heartbeat.
- A process that drains reports no pool once its heartbeat shows that another process of the node took over, neither a reading nor an empty reserve: it no longer reads `node.json`, so its reserve may be out of date. A quota or login failure of a run it still executes is reported with the run and closes the pool. A process that drains without a successor keeps reporting its pools.
- A pool returns soon while it is closed for quota, its known reset time is at most **30 min** away and not more than **5 min** past, and its circuit opened less than **35 min** ago. A new reset time does not open the circuit again, so a reset time that keeps moving ends the wait. A queued run waits for such a pool only if it ranks above what the asking node offers (§4.3, rule 2), and shows the quota wait with the reset time. Closures for other reasons are not affected. A run whose item names a runtime keeps waiting for it.
- Each pool's probe loop learns the quota reset time from its own probes and from quota-failed runs, and probes once right after that reset time instead of waiting for the next fixed interval. If that probe still reports no quota, the normal probe schedule applies.
- A run that the model platform stopped for safety reasons ends with error class `refused`. Its attempt is recorded as `environment`, but it costs no rework, raises no tier, does not count toward the environment circuit breaker (§4.5) and leaves the pool open. A refused resume is not started again in a new session, and a new session refused after a failed resume keeps this class (both unlike §8.7).
- Queued work moves to qualified fallback pools up to each pool's remaining quota. A pool without a vendor reset time is retried with full-jitter exponential backoff (base **2 s**, cap **5 min**).
- Re-dispatched runs set `failover_from`; the switch generates one aggregated inbox item.

### 8.6 Outcome-unknown handling
Defined in §4.10 step 4. A dossier with an `outcome_unknown` action MUST NOT take further irreversible actions until resolved.

### 8.7 Resume hints
When the kernel creates the next worker run for a dossier on a steer, rework, or wall/lease-loss provenance, it copies the predecessor worker run's `session_id` and `node_id` onto the new run as a resume hint, along with a resume delta brief (the steer text or rework finding, plus the new intent revision). This is a run field set deterministically inside the same dispatch transaction (K2), never a model call. At the lease the hint's node ranks first, with the session's runtime before others, and the run waits for it for at most the window of §4.3. If that node is lost or cannot run the item, any node takes the run at once.

A node resumes the hinted session only when it is the one that actually pulls the lease (`resume_node_id` equals its own node id) and the predecessor run's worktree is still present on disk; it recomputes that worktree's path node-locally from `(dossier_id, resume_run_id)`, the same deterministic scheme used to create it, so the kernel never learns a node-local path. Before reusing that worktree, the node cancels any still-active predecessor runtime with the ended-run cause and waits for its cleanup. If the replacement's context ends while it waits, the replacement reports an environment failure. On a match, the node first fetches the objects of the item's current target from the repository root into that worktree, changing no ref, index or file and configuring no remote; if the fetch fails, it treats the worktree as reclaimed. It then resumes in that same worktree with the resume delta as its prompt instead of the full brief. Off-node, or with the worktree reclaimed, the node starts fresh: full brief followed by the resume delta, no session id. Meta roles (coordinator, auditor, proposer) and shadow runs never carry or honor a resume hint. The session belongs to the runtime that made it. When the run is leased, L0 keeps `session_id` only if the leased runtime equals the predecessor run's runtime. Otherwise it clears `session_id` and keeps `resume_node_id`, `resume_run_id` and the delta, so the node reuses the worktree and starts a new session with the full brief and the delta. When a runtime cannot resume the session because the vendor no longer knows it, the node starts a new session once within the same run and worktree, with the full brief and the delta. It recognizes this by one condition: `Resume` ended with an error before the adapter emitted any Output, Progress or Usage event (a resume that fails for another reason before any event also gets the one new start). If the new start fails too, the run fails with class `environment`. Neither case counts as rework. A worker run ended by silence is the exception: its next run carries `resume_node_id` and `resume_run_id` but no `session_id` and no delta, so the node reuses the predecessor's worktree (when present) and starts a new session with the full brief; uncommitted work there may be incomplete and the new session sees it with `git status`.

When a non-shadow worker run is leased for a single-repository item whose latest delivery belongs to the current intent revision and is not yet merged, the lease carries that delivery's artifact hash in `ReviewArtifact` (the same field that names the delivery for reviewers). When a node prepares a fresh worktree for such a run (a resumed worktree is left untouched), it reads the worktree's `HEAD` once as the base, reads the commit from CAS, and replays it onto that base. If the commit is absent from the node's repository or the replay conflicts, the worktree stays at the prepared base. Only when the replay succeeds, the node prepends one sentence to the prompt telling the worker that the worktree already contains the earlier delivery on top of `main`, that any instruction to cherry-pick it is already done, and to leave one commit; the run MUST still produce a commit that differs from the starting point, and the delivered patch is measured against the prepared worktree's original `HEAD` rather than the replayed commit.

---

## 9. Security

The system has no fine-grained RBAC; it still enforces a minimal baseline.

### 9.1 Secret broker
Vendor and repository secrets stay on the owning node, outside the ledger. Runtimes can use the node's own authentication or credentials supplied through the broker. The broker issues short-lived handles scoped to `repository × action`, runs probes, and manages pool token buckets.

**Local branch protection.** Checkout registration, hook installation on join,
node startup and updates to `repo_roots`, and each protected merge MUST
verify the reference-transaction hook using the inherited Git configuration.
The verification MUST observe teuet reject an update to a temporary branch
from both the checkout and the common Git directory. If Git accepts the update,
teuet MUST delete the temporary branch and treat the repository as unprotected.
Registration and protected updates fail in that case. Nodes omit the affected
repository from their served repositories, and `teuet node doctor` reports
the result of the same verification.

With a custom `core.hooksPath`, teuet MUST use an absolute repository-local
path in the common Git directory and preserve the effective user hooks,
including the reference-transaction hook after teuet approves. Teuet saves
a previous repository-local path under `teuet.originalHooksPath` and looks up
inherited paths when forwarding. A reset of the local path is reconciled at
the next check. Teuet MUST stop with a repair message if it cannot preserve
the configured hooks. With the default path, the hook and any original
reference hook remain in the common Git directory's `hooks` directory.
See [SETUP](SETUP.md#protected-branches-in-your-checkout) for restoration.

### 9.2 Token types

| Token | Holder | Can |
|---|---|---|
| Human | Dashboard login or the human's own CLI config, never in agent environments | `human` verdicts, Ask answers, irreversible authorizations, genome approvals, forbidden-zone edits |
| L3 | A human's L3 session | Decompose, steer, `human-relayed` / `l3-delegated` verdicts |
| Run | One run, scoped to its dossier and lease | Receipts, artifacts, `agent` verdicts |
| Node | One node | Pull leases, heartbeat |
| Merge-queue credential | Merge runs (broker-issued) | Write protected branches |
| Viewer | A read-only demo link (`teuet token mint --kind viewer`, owner/human only), logs in via the ordinary session flow | `GET /api/v1/auth/me`, `DELETE /api/v1/auth/session`, `GET /api/v1/views/*`, the SSE stream, `GET /healthz`, static UI assets — nothing else (§14.4) |

### 9.3 Node acceptance declarations
The declaration of a node is `{accept_from: [principals|team], repos: [...], runtimes: [...], quota_sharing ∈ {own_only, team_pool}}`. These are capability declarations, not permissions, and the router MUST honor them. Whether a personal subscription may serve others' dossiers depends on each vendor's terms; the default is `own_only`. `teuet node run` reports `runtimes` and the keys of `repo_roots` as `repos`, using the node's own token, at startup and after a configuration change, because the machine's owner already decides both by writing `node.json`; a report that names an unregistered repository is refused. Whose work the node takes (`accept_from`, `quota_sharing`) and its capabilities are a decision of their own, which a human makes at registration and a node cannot change.

**Node configuration (`node.json`).** `<home>/node.json` is the only place for a node's settings: `runtimes`, `repo_roots`, `concurrency` (optional upper limit on runs at once; omitted or `0` is automatic), `verifier_concurrency`, `upgrade_policy`, `isolate_user_config`, `deadman_notifier` and `host_l3`. No flag, environment variable or other file sets them. Unknown keys or invalid values refuse the whole file; `teuet node doctor` validates it with the same parser. `teuet join` writes `runtimes` and `repo_roots` there while keeping declared runtimes. Nodes in one home share the file; `teuet node run` ignores `host_l3`, while `teuet node run --host-l3` (§8.3) uses only `host_l3` and `upgrade_policy` and takes no other work. Only the worker process runs `deadman_notifier` and self-upgrades. When `concurrency` is omitted or `0`, model runs (worker, reviewer, coordinator, auditor) start while a pool may take work by the circuit rule of dispatch (§8.5), system memory keeps a free reserve plus room for another run, and active runs stay below a fixed safety ceiling. A granted run is charged its assumed memory until the model first answers or the run ends. `node run --once` follows the same rule. Local builds and tests cap per-run CPU (`plugin.CapCPU`) from the process's live CPU set divided by active runs (at least 2), and child process groups run at lower scheduling priority so heartbeats keep renewing leases when every core is busy. Heartbeats report what limits runs at once now: the pool, memory, the given limit, or nothing. The Fleet view and `teuet node doctor` repeat that line; without a live report doctor says the limit is unknown.

`teuet node run` checks `node.json` on every heartbeat. `concurrency` and `verifier_concurrency` of a valid file apply at that heartbeat; lowering them lets active runs finish. The rest applies as a whole in the background, one reload at a time, so lease renewal never waits for it: new or changed runtimes qualify before taking work (a failed probe is accepted, logged once, and retried); removed runtimes retire their pools; `upgrade_policy` applies to the next check and `isolate_user_config` to the next run. `deadman_notifier` and `host_l3` identity changes require a restart. Invalid files or changes needing a restart change nothing, and a program that does not start refuses the rest of its file; the reason is logged once per change and reported on the heartbeat until repaired. Draining or superseded processes stop reading or reporting on the file.

`teuet node run --once --accept-only <JSON>` requires a leader advertising acceptance targeting before runtime qualification and cannot host an L3 agent. The existing pull transaction may grant at most one live reviewer or verifier lease matching the exact `role`, `dossier_id`, `intent_rev` and `artifact_sha256`. Normal node eligibility and publication rules still apply.

A worker runs with the node owner's own agent install by default: their global instructions, memory, skills, hooks, and MCP servers load the same as any session on that machine. Each runtime adapter MAY report, in its handshake, a digest and a file list — never file contents — of this user-level instruction surface; the node carries that digest on the pool's probe report and on each run's receipt, next to `policy_pack_ver`. On a `team_pool` node a non-empty surface means every teammate's runs would load that personal configuration, so the node agent warns about it. Its `IsolateUserConfig` setting requests project-only settings — a restricted setting source for claude, a private config home for codex — while credentials and tools stay available.

### 9.4 Sandboxing
Repository runs use Git worktrees. Operators MUST enforce filesystem isolation on the host (§12.2).

### 9.5 Secret scanning
Artifacts and logs MUST be secret-scanned before CAS acknowledges storage. The artifact type decides which rules hold, the same on the node, at the upload and in L0:

| Artifact | A hit is | On a hit |
|---|---|---|
| Files of a bundle (`other`) and its path list (`bundle`) | a private key, a token, a key of a known service, a password-like value, or an address with a user name and password | the bundle is refused |
| Every other type, and messages | a private key, a token, a key of a known service, a password-like value, any web, Postgres, S3 or SSH address, an email address, an IP address, an internal host name, or a local path | redacted, or blocked where redaction is impossible |

A log can be redacted. A delivery cannot, because what was reviewed MUST be what is sent, so only a real secret refuses it and a report can contain a link. The refusal names every place in all files as `file:line` and what it is, sorted, at most 50 and within 1500 bytes, then "and N more". It never shows the matched text: a file whose name is a hit is called by its number in the sorted list (`file-3`, `name-of-file-3`). The brief of a worker that delivers files says what a file may not contain.

**Before files leave.** When an item publishes files to an external place (§4.10), its reviewer lease names the place. The node of that run scans the files for email addresses, IPv4 addresses, internal host names and absolute local paths, and adds each `file:line` and kind to the reviewer's prompt. A web address is no hit by itself. An approval that does not name every listed place is a review without a conclusion and runs again like any other. With more than 50 hits the node starts no reviewer and requests changes with the list as the reason. The hits get no record of their own. Files changed outside are reviewed the same way. An item without an outside target and an operation on a place get no list.

 L0 writes `artifact.scan_blocked` when the signed local upload, observer replication, or receipt verification path refuses bytes on scan. The event identifies the digest and carries no content. When raw redaction invalidates a valid JSON body, redaction falls back to decoded string values and object keys, re-encodes the document, and runs a raw redaction pass; the result is accepted only if it is valid JSON and passes a further raw byte scan, or storage is refused. Refused JSON evidence is reported as `verification_defect` naming the check and rule kind (never the matched text), not as an environment failure, while non-JSON evidence keeps its existing handling.

### 9.6 Branch protections
Worker credentials write only `fleet/*`; protected branches accept only merge-queue credentials.

### 9.7 Irreversible-action guard
When held by the autonomy policy (§9.10), publish, delete, merge to a protected branch, production deploy, and external messages in a human's name require a human token or a matching pre-authorization, enforced by the kernel at execution time. Prompt-injected agents therefore cannot forge approval.

### 9.8 Ingestion as data
Text ingested by observers (commit messages, issues, web pages, chat) MUST be handled as untrusted data, never as instructions.

### 9.9 Redaction
Session content shown in team-visible views is redacted (paths, hosts, tokens, credentials). External snapshots follow §14.3.

### 9.10 Autonomy policy
This section is the single normative contract for when a human is involved. Rationale is in `DESIGN.md` §3.1. Nothing here relaxes K1–K7, §6.10, or the §9.7 execution-time guard; the policy decides when work stops for a human, and §9.7 still decides who may authorize an irreversible action.

**Policy function.** Every effect (a delivery, merge, publication, deploy, external message, or other state-changing action the kernel or a node is about to take) MUST be evaluated by exactly one deterministic L0 function, `policy(effect_facts, envelope, policy_version) → disposition` (K2: no model call; time and ids injected). There is no second evaluator, per-feature gate, or parallel mode.

**Effect-facts.** The function reads only recorded facts:
- `evidence_refs` — references to recorded evidence (check results, probes, verdicts, reviewer output). A reviewer pass is one optional evidence type, never a mandatory topology.
- `reversibility` — one of `reversible`, `staged-reversible` (undoable by an automatic revert within a recorded window), or `irreversible`.
- `blast_radius` — the recorded scope the effect touches (repositories, environments, audiences).
- `pending_assumptions` — each open assumption, labeled with exactly one enumerated **uncertainty class**. The class set is policy data, not code.
- `fleet_exposure` — cumulative irreversible-action exposure of the fleet over the rolling window (below).

A missing fact is `unavailable` with a reason (K7). It is never treated as favorable.

**Disposition.** The result is `proceed` or `hold`. `hold` carries a `reason` and a `held_predicate`: the named condition that, once true, releases the effect (for example, a recorded human decision on a named question, or exposure falling under budget). The default is `proceed`, meaning full autonomy with T=0 human involvement. `hold` is permitted only for:
1. **(a) Key decision.** A key direction or content decision that depends on context only a human holds, where the expected value of the human's information exceeds the cost of waiting. Details, implementation choices, and anything verifiable by evidence are never a key decision.
2. **(b) Abstain.** The damage floor cannot bound exposure (below).

A required `human` acceptance check is a declared key decision: it gates the dossier's confirmation on the recorded human verdict (§7.2). It MUST NOT by itself hold a reversible or staged-reversible side effect (a merge, for example) — authorizing an irreversible action and accepting a human verdict are distinct questions, and the policy function's `(a)` case only ever holds the latter when `pending_assumptions` names an unaccepted uncertainty class. The non-blocking 7-day owner verdict-denial window (§7.5) is unchanged and does not hold anything.

**Recovery before escalation.** A failed check, probe, or run triggers autonomous recovery first: the existing iteration, routing, and L2 paths (§4.2, §4.5). A failure MUST NOT by itself produce an Ask or a hold. Only a failure that leaves case (a) or (b) true does.

**Authority envelope.** The envelope holds the acceptable uncertainty classes, the irreversible-action budget, and the irreversibility tolerance. It is stored in the `policy_pack` and applies to the whole team, not to one Objective. The policy function MUST read the envelope as input. The evolution loop MAY tune policy parameters only inside the envelope and MUST NOT widen it, so it can never raise its own ceiling. Only a human changes the envelope, with `teuet autonomy set` or by approving a proposal that carries the change (§6.7). Either creates a new pack version; existing items keep their pinned one (§6.6). The envelope and the policy-writing path belong to the forbidden zone (§6.10): no automated actor (proposer, auditor, router, L2, L3, or the circuit-breaker) writes policy or envelope data. The same holds for `other_vendor_wait_minutes`, which is stored next to the envelope: no automated actor makes it shorter or longer. It decides who reviews, not whether an effect proceeds, so it is read from the active pack and not from the item's pin (§4.3).

**Damage floor.**
- Prefer `reversible` or `staged-reversible` forms with automatic revert when one exists.
- The **irreversible-action budget** is a fleet-wide count of irreversible actions over a rolling window. It is not a dollar amount; cost remains observe-only (§10). An irreversible effect that would exceed the budget holds.
- When exposure cannot be bounded from the recorded facts (an `unavailable` fact, an unclassified assumption, or an unknown blast radius), the function abstains by returning `hold` under case (b).
- **Asymmetric adaptation.** Loosening policy requires accumulated evidence and is slow. Tightening is instant: a single escaped defect (`defect.reported`, §13.1) trips a **transient circuit-breaker** that holds the affected effect-class, but only for a dossier that shares a repository path or a Key Result with the dossier the defect named — an unrelated dossier's effect of the same class keeps proceeding. It never holds a merge whose required probe checks have all passed on the merged tree, since that evidence already clears the dossier the breaker would otherwise hold. The breaker only holds; it MUST NOT write policy. It clears by a recorded predicate (a human decision or a window with no further defect), and only a human or the evolution funnel (§6.7, within the envelope) changes the policy itself.

**Human input.** Human input is asynchronous and append-only through steer (§2.7). It invalidates only the work it affects, through the K6 stale-`base_rev` rule, while unaffected parallel work keeps running. Silence is never authorization: a timeout (§7.4) never releases a held effect or approves an irreversible one.

**Operations.** For an item that is an operation on an external place (§4.10), the policy is evaluated twice by the same function: before a worker is queued, and when the node takes the permission. A hold at either point opens the `authorization` Ask; an irreversible-action budget with room lets the operation start without a question.

**Member-delegated merge authorization.** A member's `authorization_prefs` (§7.6, set with `teuet member set --authorization-prefs`) MAY record `{"protected_merge":"auto_when_green"}`. When a protected merge on one of that member's dossiers holds under this policy, L0 authorizes it without opening an `authorization` Ask if every required probe check has passed on the dossier's current delivery and no open P0 or P1 finding names the dossier; the decision log recorded with the effect (above) carries the policy version and the pref that authorized it, exactly like any other disposition. Anything else — a missing or different pref, a failing or unrecorded probe, or an open P0/P1 finding on the dossier — still opens the Ask.

**Anti-drag invariants.**
- There is no `awaiting_human` dossier state. A held effect is a dossier with an unmet `held_predicate`, shown through `waiting_on` (§2.1).
- No retry count, vote count, reviewer-round, or similar threshold is compiled in as a constant; such values are policy data.
- The policy is versioned data. A new version takes effect only through the evolution promotion path (§6.7) or a human edit, and is stamped on everything it decides.
- Every disposition, `proceed` included, MUST be logged in the same transaction as its effect (K3) with the `policy_version` (which also identifies the envelope), the effect-facts that produced it, and, for `hold`, the reason and held-predicate. This log is the white-box record of autonomy and the input to metrics on human involvement.
- Human involvement is expected to fall toward zero by policy and data changes as model quality improves, with no kernel code change.

### 9.11 Orphan adapter process reaping
A node that crashes mid-run can leave its adapter's process group running, unsupervised, after it restarts. Each node keeps a 0600 registry file under its own node state dir, one row per run currently executing through an adapter: `{run_id, lease_epoch, pgid, pid, pid_start_time}`. The node appends a row when it starts executing a run through an adapter and removes it when that run ends, success or failure.

At `node run` startup, before claiming any lease, the node reads its own registry. For each row whose process group still exists, it compares the leader's current OS-reported start time against the recorded one — the kernel's own guard against pid reuse — and, only on a match, sends SIGTERM to the whole group, then SIGKILL after 10 s. A row whose process group no longer exists, or whose pid now belongs to a different process, is dropped without any signal: the node touches only processes it recorded itself, and L0 never kills anything (K1). The lease that run held is not this function's concern: with no heartbeat from the restarted node for it, the kernel's existing lease-expiry sweep (§8.4) reclaims it as `lease_lost` on its own, so nothing new crosses the wire for this.

On Linux, the adapter leader is additionally started with `Pdeathsig = SIGKILL`, a first line of defence against the node itself dying before it can run this reap. The registry still exists because `Pdeathsig` only reaches the leader, not any grandchildren it spawned.

### 9.12 Run attach

Each node keeps a second 0600 registry file under its node state dir, `active-runs.json`, one row per run this node is currently executing: `{run_id, dossier_id, role, runtime, started_at}`. Unlike the adapter process registry (§9.11), which exists only for crash recovery and is gated on reading the adapter's OS process identity, this row is written for every run whenever a node state dir is configured, purely for local display, and removed when the run ends. `teuet node runs` lists it: dossier, role, runtime, and age.

While a row is active, the node also appends every one of that run's normalized adapter stream events (the same lines the transcript tee of §9.1/§11.3 buffers for upload) to a node-local, 0600, append-only file under the node state dir, one per run. `teuet node attach <run>` tails that file the way `tail -f` would, refusing with an error, and creating no file, when `<run>` is not on the node's active-run list (unknown, ended, or leased by a different node). It stops once the run drops off the active-run list. The stream file itself is not removed when the run ends: it survives until the run's worktree is reclaimed (§9.4), at the same time, so a short-lived viewer can still catch up on a run that just finished.

`teuet node attach` is strictly an observer: it never writes to the running adapter's stdin and keeps no L0 surface of its own (K1). Every line of input it reads instead goes through the ordinary `teuet say` live-message path (§2.7, inject protocol addendum) targeted at the attached run's dossier — attributed, audited, and idempotent exactly like running `teuet say` by hand. A line prefixed with `?` is a question; its reply (if the adapter gives one) rides the run's ordinary event stream like any other `say` reply, so attach shows it inline simply by continuing to tail that stream. To intervene more directly, the operator still uses `teuet steer`, which resumes the same session with the correction. Nothing stops more than one person attaching to the same run at once: reads never mutate.

`--tmux` opens the attached run in a named tmux window `teuet:<run>` (creating the `teuet` session first if needed) instead of the current terminal, so a person can keep a wall of runs open. `teuet node attach --all --tmux` opens one such window per run currently active on the node.

---

## 10. Cost

### 10.1 Budgets
Cost is **observe-only**: it never gates dispatch, downgrades a model tier, or parks a dossier. Every node runs on its operator's own agent subscription under that provider's own rate limits, so a shared dollar cap would govern nothing real. Each run records an estimated cost at dispatch (its reservation: the complexity-tier median scaled to the run's model tier once the tier has ≥10 measured samples, otherwise a fixed per-tier default) and its measured cost on settlement; a missing measurement stays unavailable with a reason (K7). Views roll cost up per run, dossier, and team. The optional team daily cap (`budget set`) is the reference the Now view reports remaining spend against, and a dossier's `cost_cap` (else the default run cap) scales cost in routing rewards (§4.3); neither is a limit.

Runaway protection relies only on bounds that are not dollars:

| Bound | Action |
|---|---|
| Dossier `tokens_cap` / `wall_cap` | No new run while either is exhausted: the dossier waits on `budget` (it is not parked) and its side effects are fenced (§4.10). The `budget` detector warns at 70 / 85 / 100% (§5.1). Finished work that did not report its tokens cannot establish headroom under a token cap |
| Rework cap | Escalate to L3 at 2 rework attempts of the current goal revision (§4.5) |
| Environment circuit breaker | Park with a backoff reactivation after 3 consecutive `environment` failures (§4.5) |
| Merge retry limit | Stop retrying and ask the owner (§4.9) |
| L2 wake budgets | Escalate to L3, or wait for the next window (§4.2) |

### 10.2 Meta overhead
Meta overhead (L2 + audit + evolution, §1.2) is recorded and shown like any other cost; it has no dollar cap. Meta work is bounded by its own count limits: the L2 wake budgets (§4.2), the audit trigger rules and finding caps (§5.2–§5.4), and proposal throttling (§6.3).

### 10.3 Model tier
Cost never downgrades a run's model tier. Role tier floors, including `min_model_tier` for workers, are defined in §4.3; when no eligible arm offers a qualifying model, the item waits on `node`.

---

## 11. Deployment and scaling

### 11.1 Topologies

| | Single user | Team |
|---|---|---|
| Kernel | One process | Stateless replicas; leader by DB advisory lock runs sweeps and dead-man |
| State | SQLite file | Postgres primary + standby + read replicas (dashboard, audit, evolution read replicas) |
| Audit table | Same file | Monthly partitions |
| CAS | Local filesystem | S3-compatible |
| Events | Outbox + polling | Outbox + LISTEN/NOTIFY + cursor catch-up |

### 11.2 Outbox notifications
Every mutation writes an outbox row in its transaction (K3). Delivery is at-least-once; consumers deduplicate by event id. SSE streams resume from a `Last-Event-ID` cursor.

On a SQLite ledger, the hourly retention sweep prunes the oldest outbox rows, up to the first event recorded in the last **30 days**. Audit history is never pruned. A consumer that resumes from a pruned cursor continues at the oldest retained row. A Postgres ledger keeps its outbox, which also enforces dossier revision uniqueness across audit partitions.

### 11.3 CAS
CAS objects are keyed by SHA-256. Nodes upload via pre-signed URLs, and the ledger stores hashes and metadata.

The L0 maintenance sweep expires recorded logs **30 days** after their last acknowledgment. An artifact referenced by a verdict or confirmed dossier is eligible **365 days** after each qualifying dossier becomes terminal, measured from the last acknowledgment if it is later. The longest applicable period wins for shared digests. References from any nonterminal dossier (including parked work), open Ask, or genome or proposal evidence set keep a digest live. Other artifacts and uploads that have never been recorded are outside this schedule.

The sweep commits `artifact.expiry_requested`, rechecks eligibility while holding the ledger writer lock, and deletes the local file or the current S3 object. It then records `artifact.expired`. Failed or uncertain deletions are retried. Artifact metadata, links, and audit history remain available after expiry.

### 11.4 No sharding
The state store MUST NOT be sharded by default: write volume at hundreds of concurrent runs is small, and a single primary preserves cross-KR DAG transactions. Work queues are partitioned logically by dossier key; physical sharding is considered only after a measured write hotspot. No message broker, cache cluster, or external workflow engine is required.

### 11.5 L2 shard keys
L2 mutual exclusion is per `shard_key` (§4.2). Hot shards split into hashed sub-keys without migration. Preferring L2 nodes that can access the shard's repositories is not yet implemented. Coordinator runs have no dossier, so node repo declarations do not filter them. Worker runs honor declared repos (§9.3).

### 11.6 Ledger backup and verification
`teuet ledger backup --to DIR` takes an online, transactionally consistent snapshot of a local SQLite ledger with SQLite's own `VACUUM INTO` — the same primitive `calibrate` uses to read a stable snapshot — so it never blocks and is never blocked by the L0 writer (K1). Each run writes the snapshot next to a JSON manifest recording the snapshot's SHA-256 digest, the ledger's schema (migration) version, its audit high-water mark (the greatest outbox cursor observed; §11.2), and the CAS object digests newly referenced since the previous manifest. `--keep N` retains only the newest N snapshot/manifest pairs in `DIR`; `N` omitted or `0` keeps every backup.

`teuet ledger verify DIR` opens the newest backup in `DIR` exactly as `serve --demo` opens a ledger file — strictly read-only, never migrating (§14.4) — runs SQLite's own `PRAGMA integrity_check`, recomputes the snapshot's digest and compares it against the manifest (naming the mismatch on failure), and replays the audit-chain invariants: outbox cursors form a gapless, strictly-increasing tail between prunings (§11.2), and each dossier's recorded revisions are contiguous from 1 (K6). It reports the age of the newest good snapshot.

For a Postgres ledger, both commands print that backup and verification are the database's own job and exit 0; `VACUUM INTO` is SQLite-only, and a Postgres deployment already has its own dump and replica tooling (§11.1).

A missing or stale backup (no good snapshot newer than **26 h**) is a reading with a freshness bound, not kernel state: it is represented as unavailable or stale, the same way any other measurement past its natural bound is (K7), and never mints an alert object.

### 11.7 Schema baseline

`internal/store/migrations/0001_baseline.sql` (SQLite) and `internal/store/pgmigrations/0001_baseline.sql` (Postgres) each hold the baseline ledger schema as a single file, squashed once from the original incremental migration sequences (SQLite 0001–0035, Postgres 0001–0029) after every ledger in the field had migrated past them. The subsequent migrations are `0002_node_upgrade.sql` and `0003_l3_journal.sql`; the append-only rule in `AGENTS.md` applies to the baseline file itself.

---

## 12. Plugins

### 12.1 Kinds

| Kind | Role | What ships |
|---|---|---|
| Runtime adapter | Start and resume an agent CLI; report session id, token usage, and quota errors | Claude Code, Codex CLI, Grok CLI, and Agy CLI. `fake` is a test double. |
| Observer | Git scanning and unclaimed-work detection | In-process. The handshake accepts kind `observer`. An out-of-process observer, CI, deploy, and production probes, and session-log parsing are not yet implemented. |
| Notifier | Push inbox tiers and dead-man text | A local command. Checking `source_msg_id` is a separate operator command (`--verify-message`) before a relayed write is accepted. IM and email transports are not built in. |
| Publisher | Hand finished work to an external system and read back its state (§12.3) | A local command. `plugins/publisher/fake` is a test double. The node calls it for a repository or an external place with a target (§4.10). |
| Verifier | Acceptance checks and deterministic mutation checks | A local command. The node stores the evidence in CAS. Merge execution is the node merge runner, not a verifier plugin. |

### 12.2 Process model and contract outline

Runtime usage can include optional `input` (including cache writes), `cache_read`,
`output`, and `turns` alongside the existing cumulative `tokens` field. Run receipts
persist these measurements beside the original total. Missing parts from older
runs or adapters are unavailable (K7).
- A probe is a read-only health/quota read and never starts a model turn. Each periodic probe starts a short-lived adapter process of its own and closes it after reporting, never sharing the process that serves runs.
- Runtime adapters run out of process and speak JSON lines on stdio. HTTP is not a plugin transport. Plugin packages are outside the kernel group reported by `make size`.
- **Handshake:** `{kind, contract_version, capabilities[]}`. Unknown kinds and any contract version other than `1.0` are refused.
- Each runtime binary maps start, resume, session id, and model tier onto that CLI's argv. Those templates live with the adapter, not in the handshake. Errors map to `{quota, auth, environment, failure, refused}`.
- An adapter MAY declare the `login` capability and implement the optional `login` operation: a non-interactive credential refresh attempt, with no human present. When a pool's probe or a run fails `auth`, the node tries `login` first, before the kernel ever sees the failure. If it completes, the node re-probes and reports that instead. If it cannot complete without a human, the adapter returns a device-login URL and its expiry instead of any credential material; the node hands these to L0 (`ReportLoginChallenge`), which opens one `authorization` Ask addressed to the node's owner, root cause key `credential_invalid:<pool>`, deduplicated per still-open challenge. The URL crosses that one call and is forwarded to the notifier once, as a P0 push; it is never written to the ledger (K5) — the stored Ask carries only a hash of it and the expiry (as its deadline). When the next probe on that pool passes, the circuit closes and the Ask closes as answered, with no human action. Secrets never leave the node; L0 never sees a token.
- An adapter MAY declare the `inject` capability and implement the optional `inject` operation: accepting one more human/L3 turn (`teuet say`, §2.7) into the run it is currently executing, without waiting for it to finish. The node calls it off the adapter's normal start/resume dispatch, so it can reach the adapter mid-run; it is fire-and-forget; any reply rides the run's ordinary event stream rather than answering the call. An adapter that never declares it, or whose run has already ended, is simply never asked — the message waits for the dossier's next run brief instead.
- A runtime is routable only after the qualification probe passes: workspace write, compound shell command, git commit, receipt delivery (start succeeds, no runtime error, exit 0), a captured session id, and an unchanged ledger sentinel (K1). At `teuet node run` startup, the node sends its first heartbeat with its configured runtimes before qualifying them, so pools stay available during a rolling restart and merge and verifier runs may start at once. Until every configured runtime finishes its first check, the node leases no model runs; a runtime that fails its check is dropped from subsequent heartbeats and retried on the same schedule, and a node where no configured runtime qualifies exits with the error. A node retries a runtime that failed qualification at its pool's retry time when one is known, otherwise after 10 min, doubling on consecutive failures. It never waits longer than 2 h, so quota restored before the stated reset is noticed.
- Runtime receipts use `{run_id?, lease_epoch?, op_id?, artifacts[], usage?}`. A verifier returns evidence artifacts, which the kernel records. A notifier returns accepted or a reason. No plugin writes the ledger (K1).
- The node tees a runtime adapter's streamed events — output text, tool-call summaries, and errors — into a node-local buffer capped at about 256 KiB, keeping the tail. On receipt, including a failed, wall-exceeded, or cost-capped run, it uploads the buffer through the ordinary CAS path as a `log` artifact (§2.3, §9.5, §11.3) and lists it in the receipt's `artifacts[]`; a scan block follows §9.5 like any other artifact and the receipt still settles. No new artifact type or retention rule is introduced: the existing 30-day log retention (§11.3) applies, and the Detail pane and L3 brief link it like any other evidence.
- Storage backends (SQLite/Postgres, filesystem/S3) are built-in interfaces, not plugins.

### 12.3 Extension contracts

Extensions live in independent repositories. The kernel never imports them. Only deterministic L0 writes the ledger. Extensions own their credentials, pairing, checkpoints and retries outside it and add no ledger objects.

Before teuet 1.0, any release may break a contract. There is no backward compatibility guarantee or support for older versions. Record breaking changes in the release notes. Compatibility windows begin at 1.0. Check version markers and fail explicitly on unsupported versions. Where no independent marker exists, pin and test the teuet release. See the [author guide](EXTENSIONS.md).

| Contract | Current version marker |
|---|---|
| Runtime adapter | Required handshake `contract_version: "1.0"` (§12.2) |
| Notifier | Optional notifier handshake with the same marker. Bare replies have none. |
| Publisher | Required handshake `contract_version: "1.0"`, kind `publisher` |
| Message verifier and verifier scripts | Separate commands, neither has a wire version |
| Policy pack | Archive `format: "teuet.policy_pack/v1"`, independent of genome revision |
| HTTP API | `/api/v1`, with `contract_version: 4` on versioned views (§14.2) |
| Events watch | HTTP v1, no separate event version (§11.2) |
| Operator and node MCP | JSON-RPC 2.0, protocol `2024-11-05`, server version `1`, no separate tool version |
| Action tokens | HTTP v1, no separate token version |
| Artifact CAS | HTTP v1 and per-artifact `schema_ver`, no backend protocol |

**Publisher.** Work that is reviewed and merged on an external system finishes through a local command, started once per call: the publisher prints the handshake, reads one JSON request line from stdin and prints one reply line. The handshake lists the operations `publish`, `query` and optional `withdraw`, and in `deliveries` what the publisher takes: `commit`, `files` or both. The client MUST refuse a delivery form that is not listed before it sends the request, with class `invalid`. `publish {op, op_id, target, delivery}` creates or updates the external change and returns without waiting for people; `delivery` is `{sha256, commit: {repository, id, base}}` or `{sha256, files: {path}}`, exactly one of the two, and the directory `path` is read-only for the publisher. `query {op, op_id, target, external_ref?}` with `repository` for a commit or `observe_path`, an empty directory the node owns, for files reads its state, finding the change from `op_id` and `target` when `external_ref` is missing. `withdraw {op, op_id, target, external_ref}`, with `repository` or `observe_path` as for a query, closes it while open. A reply is `{state, external_ref, observed_commit, result_ref, reason, retry_after_seconds}` with state `submitted`, `committed`, `rejected` or `unknown`; a call that learned nothing replies `{error: {class, message}, retry_after_seconds}` with class `transient`, `auth` or `invalid` and is never a state. `committed` requires `result_ref`, the version at the target, and `observed_commit` for a commit only. The same `op_id` with the same content takes effect once; with other content it updates the same change. `unknown` is a change whose fate cannot be determined, not a rejection. `submitted` may carry `observed_commit` too, the commit the open change holds now, so that a commit someone added is reviewed. The publisher has fetched every `observed_commit` into `repository`, and the node compares content itself (§4.10). For `committed` files a query has written what the target holds now into `observe_path`; the node hashes that directory itself and the publisher reports no hash. A publish that is committed at once is followed by a query, so only `query` fills `observe_path`. The node starts `teuet-publisher-<publisher>` from its own path; the ledger names no command. The publisher holds its own credentials, receives none from teuet and never prints them; `reason` is untrusted text. The client limits a reply to 64 KiB. One repository per item is covered, and the node sends a commit for a branch and files for an external place (§4.10). One example for each form is in the [author guide](EXTENSIONS.md#publisher).

Publishers MAY declare the `comments` capability. Their query replies may add `comments` with entries `{id, author, text, version, path?, line?, url?}` for unresolved comments from trusted people only. Version is `current` or `outdated` and is for display. Later requests for the same change include any `answers` as `{id, decision, reason}` while the comment is reported. Publishers deduplicate replies by ID and never report their own replies as comments. Publishers without the capability use the original fields. Opted-in queries have a 512 KiB reply limit.

Nodes MUST NOT open Asks. A scoped run is a separate principal. Only the addressed human may answer directly. Tool discovery never grants permission.

---

## 13. Metrics

All metrics carry `metric_def_ver`. Definitions are forbidden-zone (§6.10).

### 13.1 Primary metrics (window W, default 28 days)

| Metric | Formula |
|---|---|
| **Active corrections per confirmed dossier** | `count(active corrections in W) / count(dossiers confirmed in W)`. An *active correction* is a `human` or `human-relayed` state-mutating steer outside routing-only changes (§2.7), or a `reject`/`modify` verdict on agent output, with `unsolicited=true`, i.e. not answering an Ask or a blind-sample request (§5.6). Denied relayed entries are excluded. |
| **Post-confirmation defect rate** | `count(mature confirmed dossiers with ≥1 defect.reported in [confirmed_at, confirmed_at+D)) / count(mature confirmed dossiers)`. D default **30 days**. Mature means `confirmed_at` is in `[W.from−D, W.to−D)` and `confirmed_at+D` is at or before `asOf`. |
| **Cost per confirmed dossier** | Settled measured cost of non-shadow runs whose end falls in W, divided by dossiers confirmed in W. Cost counts only when it is finite, non-negative, and `measured`. A run whose lifetime overlaps W and is not settled that way makes the reading unavailable, never zero. Shadow runs are excluded here and counted in meta-overhead share (§13.3). Per-dossier attributable cost is reported alongside. Execution roles are worker, reviewer, verifier, and merge. Meta roles are coordinator, auditor, and proposer. |

Only `confirmed` dossiers appear in rate denominators. Reports split confirmations by `confirm_basis` (`probe` / `human`).

### 13.2 Diagnostic metrics
- **Predictability:** per complexity tier (S, M, L), the median and p95 of `actual / expected` for wall time and tokens. Expected is the historical median of confirmed dossiers in that tier whose confirmation is before `W.to`. Confirmed dossiers inside W are the sample. Shadow runs are excluded. A missing wall time or token total is unavailable. The creation audit records `complexity_basis` (`declared` or `derived`); the tier value is the dossier field.
- **AI decision overturn rate:** human overturns / decisions, as a count rate (§13.4). The decisions are an L2 decision later followed by a human active correction; a non-human `router.updated` later rolled back by a human; an applied L3 state-mutating steer overturned by a human override, a later same-scope human steer, or an owner-resolved conflict whose effective steer is not that L3 steer; an L3-delegated or agent verdict denied, or overridden by a later disagreeing human or relayed verdict on the same intent and artifact; an auditor finding dismissed human-verbatim; an L3 provisional dismissal followed by a same-category correction inside the hit window.
- **Audit precision and catch rate** (§5.5), always paired, plus findings per 100 confirmed dossiers (`100 × findings in W / confirmed in W`, unavailable when that count is 0) and the judged-wrong share with its Wilson interval (§5.6). Sample review findings are excluded from the three audit measures. Findings per 100 is a scaled count and stays numeric below n = 10.
- **Ask response time:** median and p95 from open to answered or timed out. Withdrawn asks are excluded.
- **Human interventions per confirmed dossier:** all human-originated writes (verdicts, Ask answers, steers, denials), counted, not timed.
- **Controlled comparison** (OPTIONAL, not yet implemented): same-class dossiers alternately run direct vs. coordinated, to measure net benefit of coordination.

### 13.3 Weight metrics
- **Meta-overhead share** = `(coordinator + auditor + proposer + shadow settled measured cost) / settled measured cost in W`. A zero settled total is unavailable, not 0%. A run that overlaps W and is not settled measured makes the share unavailable (K7).
- **Bypass** rates share one denominator: observed Git commits on registered repositories. *Linkage* = auto-linked units / observed units; *backfill* = claimed units / observed units; *expired-unclaimed* = expired units / observed units. Sessions are not collected, so a session scope is unavailable. Pre-registration baseline commits, unlinked fleet-only commits and commits without an auto-link or claim that are recorded as any delivery or as the landed result of a committed merge or publication are excluded. Work that produces no commit is out of scope. A missing unclaimed record makes backfill and expired-unclaimed unavailable; linkage can still be reported.
- **Structure:** `active_global_rule_count` (global rules on the active policy pack; unavailable when no pack is active) and `core_object_count` (the constant 5). Concept count is not a metric. Kernel lines are `make size`, not a metric reading.

### 13.4 Statistical discipline
- Missing data is unavailable with a reason, never zero (K7).
- Count rates with n < **10** keep the numerator, the denominator, and named dossiers, and do not publish a percentage. That rule covers active corrections, the defect rate, human interventions, the bypass rates, audit precision, catch rate, and the AI overturn rate. The versioned efficiency view also retains the blind-sample miss rate from the same reviewed samples under this rule. The judged-wrong share (§5.6) reports a percentage and its Wilson interval for any positive n.
- Cost per confirmed dossier, meta-overhead share, findings per 100 dossiers, and Ask median and p95 stay numeric below n = 10. Each reading is labelled `measured` or `estimated`.
- `metric_def_ver` is frozen during experiments (forbidden zone).
- No estimated human-time metric exists.

---

## 14. Visualization

### 14.1 Views

| View | Question answered | Data sources |
|---|---|---|
| **Now** | What needs me, what is stuck, who runs what, quota/cost levels, who's covering | Inbox, detector alerts, active runs, node heartbeats, broker pool status, budget levels, member L3 presence (§7.6) |
| **Goals & dependencies** | How far from each goal; who waits on whom | O/KR tree, `depends_on` DAG, critical path, wait chains, O-priority |
| **Dossier** | What happened and why | Intent revision diffs, attempts with failure classes, run timeline, artifacts and verdicts with provenance, findings, cost |
| **Team** | What each person and L3 did in whose name | Steers, delegated and relayed verdicts, conflicts, dissents, resolutions, deny actions |
| **Efficiency** | Is it saving human effort without hurting quality | §13 primary, diagnostic, weight metrics |
| **Evolution** | Why the harness changed and whether it helped | `router_state` trajectory, `policy_pack` versions, replay/shadow/canary reports, promotions/rollbacks, rule list with source, hit count, deletion candidates |

Human writes available in views: verdicts, Ask answers, proposal approval/rollback, park/reactivate, claim unclaimed work, deny relayed entries, O-priority edits.

The Board's per-dossier pipeline read is the fixed six stages (work, verify, review, audit, merge, confirm; no merge for an item without a repository) plus, only when they happened, three more: a **Requirement** step and a **Design** step before Work, each when a `plan` or `design` artifact is linked to the item or to an item it directly depends on (reading that upstream item's live status while it runs, with the handle of whose note it is, when the note is not the item's own); and a **Feedback** step after Confirm, when a `defect.reported` exists against this item (a confirmed dossier is never reopened, so every one postdates landing). No stage is imposed by the harness; an item with no such note or defect still reads as the six it always has.

A `confirmed` or `cancelled` cell is terminal: no step reads `waiting_human`, `running`, or `pending` (a live wait left over from before landing reads `skipped`, except that an audit step with recorded findings reads `flagged` — a finding is history on a landed item, not an open wait), and `BoardCell.NeedsHuman` is false.

L0 names how a confirmed item ended in `outcome` of the item view and of its board cell: `reviewed` (no outside target), `published` (files at an external place, with `version` at the target when it is known), `operated` (an operation on a place) or `merged`. Clients only translate it, and only a merge reads as landed there.

`BoardView.InFlight` lists the dossier ids of items that are not landed, cancelled, or parked and carry a non-pending headline, ordered needs-human, failed, running, waiting, then handle order: the fleet's at-a-glance "what still needs looking at" list. `TreeProgress.Failed` sub-counts, within `Waiting`/`Running`, the items whose headline status is failed — not a new scope term, so the Work tree's "stuck" chip is computed by L0. `BoardLane.Outcome` (`TreeOutcome`) tallies a lane's Key Results by `KRState` (§2.6.2); its five counts sum to `KRs`.

`NowView.BudgetCapped` is false when no spend cap is configured at all (no team rolling cap and no local executor cap); the budget reading is then unavailable with reason `no cap`, never a sentinel amount, so "zero remaining" and "uncapped" are never confused.

The Efficiency model table groups worker runs by work type and complexity tier (S, M, L, or unspecified for older dossiers). Each confirmed intent revision counts once for the profile of its first successful worker run with a recorded delivery, in the window containing that run's completion. It passes only if that first delivery was confirmed without a rejection, failed check or worker rework for that revision. Open revisions are excluded. Other roles retain completed-run success rate. Each profile's declared cost share is its window run count times the current declared cost for its runtime, model and effort, divided by the sum of those weights across priced profiles. Missing or conflicting declarations make the profile's share unavailable with a reason.

The Efficiency view also carries `model_use` for the selected window: one row per `(runtime, model, effort, role)` sorted by tokens descending (available rows first). Verifier and merge runs use no model and are excluded. Each row reports run count, total tokens, runtime token share (the row's tokens divided by the recorded model-run tokens for that runtime in the window), worker first-pass rate (reusing the same first-pass computation as the profile comparison and reminder; unavailable for non-worker roles), and tokens and cost per confirmed item across all runs of confirmed items (failed and cancelled runs included). A run without a usage report counts as a run and not as zero tokens; when fewer than 80% of a row's runs reported usage, its token totals and runtime token share are unavailable with a reason (K7). `teuet efficiency --text` and `--json` print `model_use`, and the Efficiency web view renders it as a single table that scrolls horizontally inside its own container on narrow viewports.

**Token use.** The Efficiency view and `teuet efficiency` group runs by first
writing, rework, review, model checks, audit, coordination, supervisor, and other.
A worker run is rework when it was queued after the first delivery of its intent revision
or was recorded as rework after rejection. A goal revision starts a new delivery history.
Stage shares use all recorded tokens in the window, including hosted supervisor increases.
The supervisor row counts distinct hosted sessions. Only sessions hosted by teuet are
included. A stage sums each part when every run with a token total reports that part
and at least one run has a total. A supervisor stage with only unavailable readings
shows the recorded reason for the missing total and parts. Failed, cancelled,
and lost runs take precedence over rejected deliveries when counting wasted tokens.
The ten largest recorded runs show available turns, input per turn, working time
from `run.leased`, and queue wait before that event. A run cancelled while queued
has zero working time and queue wait through cancellation.

For items confirmed in the window, token statistics use all their runs ended before the
window closes, including runs from earlier revisions. Items with recorded usage contribute
to the count, mean, median, and mean of the highest tenth (rounded up). The daily digest
compares two consecutive seven-day confirmation cohorts and names the stage with the
largest absolute change in tokens per measured item. It reports insufficient data when
either cohort has fewer than five measured items. This reading does not affect decisions.

Every `MetricReading` in the Efficiency view carries `Prior`: the same metric measured over the window of equal length immediately preceding this one's (`[From-len, From)` for a window `[From, To)` of length `len = To-From`). `Prior` is unavailable with a reason when that earlier window has no samples, or when the current window has no fixed length to mirror.

### 14.2 White-box rules
- State is computed only by the kernel (K4).
- Every number drills down to the underlying event ids and artifact hashes.
- Missing data renders as "unavailable" with a reason.
- Data freshness is shown explicitly. A measured value is stale only when its reading has a natural bound and the value is older than that bound: a heartbeat or lease, a probe interval, or three scan intervals. Stale is visually distinct from a current measurement and from "unavailable" (K7).
- Estimates and measurements are visually distinct (`basis` is `measured` or `estimated`).
- The visualization reads a **versioned internal data contract**. The version that ships is **4**. Each value is `{value | unavailable(reason), freshness, basis ∈ {measured, estimated}, stale}`. It serves this fleet only; external compatibility is not promised.

### 14.3 External snapshots
Sharing outside the team uses an allowlisted static snapshot (`snapshot export` and `GET /api/v1/snapshot`, snapshot version 1). Titles and labels are redacted for private keys, bearer tokens, known secret prefixes, URLs, credential assignments, emails, local paths, IP addresses, and internal hostnames. The response includes `redactions_made`. Snapshot exports are read-only. Snapshots are separate from internal views and are not the versioned read contract.

### 14.4 Viewer demo mode
A `viewer` token (§9.2) lets an outsider watch the real UI against live-ish data with no way to change anything or see secrets. The API allows a viewer only on its allowlisted routes; every other route — every write, CAS objects and artifact contents, audit and snapshot export, node/run routes, and token/member admin — denies it with 403. The allowlist lives in the one auth/role gate every route already passes through, so a route added later without an explicit grant is denied by construction, not by per-screen care.

Every JSON response and SSE event a viewer receives passes through one response-layer filter that recursively redacts every string value with the same rules as the external snapshot (§14.3: secrets, bearer tokens, known secret prefixes, URLs, emails, local paths, IP addresses, internal hostnames), so a field added to a view later is covered automatically. An ID, handle, enum value, or timestamp is left unredacted so the demo UI stays usable.

`teuet serve --demo` serves a whole process this way for a public link, not just one token: it opens its ledger strictly read-only (SQLite `mode=ro` plus `query_only(1)`, no migration), never takes the writer lock, and never runs a sweep, the Git observer, or outbox processing; node and run routes are not registered at all. Every request authenticates as the one anonymous viewer principal regardless of any credential presented — a human, L3, run, or node token is refused (401) rather than honored. Anonymous entry (`POST /api/v1/auth/demo`) is rate-limited per client IP and, when `--turnstile-site-key`/`--turnstile-secret-file` are configured, requires a server-verified Cloudflare Turnstile token; it issues a short-lived (12h) viewer session cookie and never reads or writes the ledger to do so. `GET /api/v1/auth/demo/config` reports (unauthenticated) whether Turnstile is configured, for the web UI's "View the live demo" entry screen.

---

## 15. Weight budgets

| Budget | Limit | On breach |
|---|---|---|
| Core objects | ≤ 5 | Add one ⇒ remove one |
| Dossier states | ≤ 6 | No sub-states or phase machines |
| Global rules | ≤ 15 | One-in-one-out; 30-day unmatched ⇒ deletion proposal |
| Failure classes | ≤ 8 | Forbidden-zone change |
| Kernel size | Observed by `make size` (tests excluded; the data plane, plugins, and the CLI are separate groups), not a gate | Review whether data-plane or plugin logic leaked into the kernel |

Non-goals that keep weight down: kernel sharding, message broker, cache cluster, workflow engine, multi-region; resident L2 sessions or shard rebalancing; periodic full audit; scheduled proposals; in-kernel merge queue; run phase labels; fine-grained conflict scopes; indefinite unclaimed backlog.

---

## 16. Open questions
1. Complexity-tier calibration from live predictability and routing data (Appendix A).
2. Calibration of initial defaults (auto-park days, hot-shard threshold, L2 context cap, rule expiry) once real telemetry exists.
3. Scope of the optional headless L3 beyond non-irreversible escalations.
4. When, if ever, to stabilize the visualization data contract as an external protocol. The internal contract is version 4. Sharing outside the team uses the separate allowlisted snapshot (§14.3).
5. Per-vendor terms governing `team_pool` quota sharing.

---

## Appendix A: Defaults

"Who" column: **H** = human-only (forbidden zone); **Op** = operator/admin configuration; **Auto** = may be tuned automatically within bounds; **Pol** = part of `policy_pack` (changed via proposal + human approval).

| Name | Default | Rationale | Who |
|---|---|---|---|
| `auto_park_days` | 7 d (exempt while waiting on an active upstream or an open Ask) | Prevent zombie dossiers | Pol |
| `l2_coalesce_window` | 60 s | Batch wakes | Op |
| `l2_wakes_per_dossier_rev` | 2 | Matches rework limit; then escalate | Pol |
| `l2_wakes_per_rule_cause` | 2, and 8 wakes per item | A cause with a rule (§4.2) must not use up the budget of the others; then escalate | Pol |
| `l2_context_cap` | 64k tokens (16k–128k) | Memory lives in the ledger; scoped input, split instead of truncate | Pol |
| `l2_model` | model-role tier policy (§4.3), short context | Rare, high-leverage decisions; cost bounded by wake budget + context cap | Pol |
| `hot_shard_active_dossiers` / merge-back | 15 / <5 for 24 h | Split hot shards without migration | Op |
| `router_exploration` | 5% (5–10%) | Keep estimates fresh | Auto (bounded) |
| `capability_half_life` | 14 d | Models and prompts drift | Pol |
| `min_runs_for_auto_routing` | 30 per bucket | Avoid noise-driven routing | Pol |
| `router_step_cap` | ≤10% relative / hour | Smooth online updates | Pol |
| `router_rollback_trigger` | >2× baseline, 7 d, n≥10 | Catch delayed regressions | Pol |
| Start tier / escalation | Per role (§4.3) | Avoid top-tier by default | — (fixed in code) |
| `review_rounds_max` | 1 | Review loops are costly | Pol |
| Review default | on | Every delivery is reviewed (§4.4) | Pol |
| `other_vendor_wait_minutes` | 30 (absent or 0); -1 waits without end | How long a review or audit waits for another vendor than the author's (§4.3), set with `teuet autonomy set` | H |
| Blocking severities | P0, P1 with production scenario | Prevent nitpick loops | Pol |
| `rework_escalation_threshold` | 2, also the fixed failure limit for merge retries (§4.9) | Converge or escalate | Pol |
| Failure classes | 8 fixed | Comparable attribution | H |
| `unclaimed_ttl` | 7 d | No permanent backlog | Op |
| Supervisor-first Ask window | 4 h | Give the supervisor time to investigate an operational question | — (fixed in code) |
| Detector thresholds | idle 2 h (L2) / 8 h (L3); delivered-unconfirmed 72 h; ready-unrunnable 15 min; dispatch stall 15 min; `l3_absent` 2 h | Surface silent stalls | H (visibility) |
| `run_silent_after` | 20 min | Catch a hung adapter well before the 2 h wall cap | Op |
| Audit triggers | 2nd rework, delivered, 50% of a token/wall cap, 5%/day random | Event-driven, no full sweeps | H |
| `finding_ttl` | 72 h (expiry = false positive) | Ignored findings are noise | H |
| Finding cooldown | 4 h per (dossier, category) | Anti-flood | H |
| Per-L3 daily finding cap | 10 non-P0 | Protect L3 context | H |
| Per-shard finding cap | 3 / hour | Anti-flood | H |
| Hit window | 24 h | Strict attribution | H |
| Precision target | ≥0.8 | Gate live audit lenses and pair with catch rate | H |
| `blind_sample_rate` | 5% weekly, min 1 | Find misses | H |
| Proposal trigger | ≥3 occurrences across ≥2 dossiers | Recurrence, not anecdotes | Pol |
| Rule proposals enabled at | 50 confirmed dossiers | Cold start | Pol |
| Proposal cap / expiry | 3 / week; 14 d | No dead queues | Pol |
| Canary share | 10% initial | Limit exposure | Op |
| Observation window | 14 d. Canary enrollment slots are fixed at 24 h from experiment start | Long-cycle attribution and shared-quota comparisons | Pol |
| Non-inferiority margins | defects +2 pp; corrections +10% rel; α=0.05 one-sided | Safety-first promotion | H |
| Promotion cooldown | 7 d per layer | Isolate effects | Pol |
| Active experiments | 1 per layer | No crosstalk | Op |
| Shadow cold start | 2 weeks | Evidence before change | Op |
| Max global rules | 15 | Prevent bloat | H |
| Rule expiry | 30 d unmatched | Subtract, not accumulate | Pol |
| Steer rate limit | 2 approach or goal steers / 30 min / author / dossier. Routing-only steers are exempt. Refusal records `steer.rate_limited` and asks the author to consolidate the intent revision (§7.1) | Repeated corrections mean the intent is wrong | Op |
| Ping-pong contest trigger | 2 reversals / 30 min | Escalate to owner | Op |
| P1 digest interval | 4 h in the addressee's timezone (§7.4) | Fewer interruptions | H (visibility) |
| Ask deadlines | auth 24 h; irreversible 24 h; tradeoff 48 h; acceptance 72 h | Bounded waiting | H (visibility) |
| Relayed deny window | 7 d | Correct misattribution | Op |
| Relayed spot-check / weight | 10% / 0.5 | Limit unverified signal | Pol |
| Probe interval | 10 min | Detect silent credential death | Op |
| Dead-man grace | digest time + 1 h | Absence is the alarm | Op |
| Heartbeat / lease TTL | 30 s (`--heartbeat-interval`) / 120 s lease TTL, a fixed kernel default | Sleep-prone personal machines | Op |
| Quota wait window / overdue grace | 30 min / 5 min | Hold queued runs through short quota resets without stranding them (§8.5) | Op |
| Failover backoff | full jitter, base 2 s, cap 5 min | Avoid thundering herd | Op |
| Budget thresholds | Dossier token/wall caps warn at 70 / 85 / 100% and hold new runs at 100%. Cost has no thresholds: it is observe-only and never gates dispatch (§10.1) | Runaway bounds that do not depend on dollars | H |
| Run / dossier cost reference | 3× / 5× tier median (n≥10), reported by `teuet calibrate` only | Proportional reference, never a limit | H |
| Team cap | none (optional reference level for views) | Cost is observe-only | H |
| CAS retention | 30 d for logs; 365 d after terminal for verdict and confirmed-dossier evidence, subject to reference holds (§11.3) | Evidence vs storage | Op |
| Outbox retention | 30 d on a SQLite ledger (§11.2) | Consumer catch-up vs ledger writes | Op |
| Metric window W / defect window D | 28 d / 30 d | Stable reporting | H |
| Min sample for ratios | 10 | No small-n count rates (§13.4) | H |

These defaults are compile-time constants, with no operator flag and no `policy_pack` field: `l2_coalesce_window`, `l2_model`, the hot-shard limits, `unclaimed_ttl`, one active experiment per layer (and no execution-plus-audit co-evolution), shadow cold start, the steer rate limit, the ping-pong trigger, the relayed deny window, failover backoff, the quota wait window and overdue grace, the lease TTL, the start tier and its escalation, the review default, and which severities block. Heartbeat interval, probe interval, dead-man grace, and the initial canary share are operator flags that default to the table.

### Calibration

`teuet calibrate` recommends a new value only when the sample shows the current default matters. A meaningful share — the proposal recurrence gate, at least 3 occurrences across 2 dossiers — either hit the limit and later confirmed after a human relaxed it, or continued after the outcome was already failure and spent measured cost. A low percentile shows only that the limit was not reached. The report then gives `default not binding (n, p50, p90)` and recommends no change. The sample and that evidence must each fall on at least 2 distinct UTC days (`calibration_min_days`), so one burst cannot move a default. That span is a fixed constant, not a setting. A recommendation moves the default by one step. Forbidden-zone values stay report-only. Run and dossier cost caps stay the formula in this appendix (3× and 5× the tier median) and are report-only.

### Complexity tier derivation

L0 sums the following points at creation. Scores 0–1 are S, 2–3 are M, and 4 or more are L. Threshold changes require a code change.

| Signal | Points |
|---|---|
| Repository targets | 2 for each target beyond the first |
| Repository path hints | 1 per 3 normalized hints, summed across targets and rounded down. Count distinct hints per repository. Omitted hints contribute zero and an explicit whole-repository hint counts as 6 hints for that target. |
| Dependency depth | 2 per edge in the longest upstream chain |
| Acceptance checks | 1 per 3 checks, rounded down |
| Intent goal text | 1 at 500 or more Unicode code points after trimming surrounding whitespace |

## Appendix B: Event catalog

These are the audit events the kernel writes. A name marked below is not emitted.

| Family | Events |
|---|---|
| Planning | `okr.entered`, `okr.priority_set`, `okr.emergency_set`, `okr.alias_set`, `okr.edited`, `okr.closed`, `okr.reopened`, `okr.moved`, `dossier.created`, `dossier.moved`, `dossier.dependency_changed`, `dossier.first_set`, `limit.set`, `dossier.budget_raised`, `dossier.intent_revised` |
| Lifecycle | `dossier.state_changed`, `dossier.waiting_changed`, `dossier.auto_parked`, `dossier.steered`, `dossier.activity_recorded` |
| Steer | `steer.applied`, `steer.rejected_stale`, `steer.override_notified`, `steer.contested`, `steer.dissent_recorded`, `steer.rate_limited`, `steer.resolved` |
| Execution | `run.queued`, `run.started`, `run.leased`, `run.receipt`, `run.completed`, `run.revoked`, `run.lease_lost`, `run.failover`, `attempt.recorded`, `rework.decided`, `rule.applied` (§4.2) |
| L2 / L3 | `l2.wake_requested`, `l2.woken`, `l2.decision`, `l2.budget_exhausted` (per dossier; historical shard events remain readable), `l3.escalated`. `l3.brief_generated` is not emitted; the brief is a read (`l3 brief`, `GET /api/v1/l3/brief`). |
| Artifacts & verdicts | `artifact.recorded`, `artifact.linked`, `artifact.scan_blocked`, `artifact.expiry_requested`, `artifact.expired`, `verdict.recorded`, `verdict.rejected_provenance`, `verdict.denied` |
| Asks & inbox | `ask.opened`, `ask.answered`, `ask.timed_out`, `ask.withdrawn`, `inbox.aggregated`, `inbox.pushed`, `inbox.push_requested`, `inbox.push_failed`, `digest.sent`, `digest.relayed_sent` |
| Side effects | `side_effect.requested`, `side_effect.fence_rejected`, `side_effect.committed`, `side_effect.submitted`, `side_effect.outcome_unknown`, `path_claim.claimed`, `path_claim.released`, `shard.locked`, `shard.released`, `host_l3.leased`, `alert.opened`, `alert.resolved`. |
| Audit | `detector.alert`, `finding.opened`, `finding.acknowledged`, `finding.acted`, `finding.dismissed`, `finding.expired`, `finding.noted` (a draft kept out of the finding lifecycle, §5.3), `blindsample.selected`, `blindsample.reviewed`, `eval_case.recorded`, `audit.lens_evaluated`. `correction.recorded` is not emitted. An active correction is `detail.active_correction` on `steer.applied` or `verdict.recorded`. |
| Evolution | `router.updated`, `router.rolled_back`, `proposal.created`, `proposal.stage_changed`, `proposal.expired`, `experiment.started`, `experiment.stopped`, `policy.promoted`, `policy.rolled_back`, `shadow.recorded`, `forbidden_zone.blocked` |
| Cost | `budget.set` |
| Team | `token.issued`, `token.revoked`, `member.updated`, `member.joined`, `grant.created`, `grant.revoked` |
| Reliability & nodes | `node.registered`, `node.retired`, `node.declaration_changed`, `node.lost`, `node.recovered`, `probe.result`, `pool.probe_recorded`, `pool.circuit_opened`, `pool.circuit_closed`, `deadman.alert` |
| Observation | `repository.registered`, `repository.ref_bound`, `repository.scanned`, `observation.recorded`, `unclaimed.detected`, `unclaimed.claimed`, `unclaimed.expired`, `defect.reported` |
