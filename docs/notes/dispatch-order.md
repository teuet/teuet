# Design note: one model for dispatch

Status: design. The implementing item moves the lasting rules into SPEC §4.3 and deletes this note.

Two decisions are mixed today. **Order** picks the next queued run. **Routing** picks its pool, model and effort. Each should be stated and applied once.

How this was checked: the target was built in a scratch copy of `67e6b2d`. Old and new order agreed on 20,000 random queues. Old and new routing agreed on 40,000 random fleets, except for the cases under Behavior changes. Line counts are from `make size` on that copy. The ledger could not be read from this run, so evidence of use is a production caller, a shipped example or an adapter. Nothing is removed only because it looked rarely used.

## Today

### Where each decision is made

Files without a directory are in `internal/dispatch`.

| Path | Function | Caller that proves use |
|---|---|---|
| Lease order | inline sort in `Pull`, `scheduler.go` | kernel `PullLease` |
| Sweep order | inline sort in `sweepEnqueue`, `kernel/maintenance.go` | the sweep runs it, but it has no effect (below) |
| Item checks at enqueue | `enqueueInternal`, `scheduler.go` | every `enqueueRun` in the kernel |
| Item checks at lease | `Pull`, `scheduler.go`, same checks written again | kernel `PullLease` |
| Arm filters | `filterArms`, `routing.go` | enqueue, `Pull`, `ReapUnleasableQueuedRuns`, `WorkerEligibility` (detector `ready_unrunnable`) |
| Routing entries again | `RunForbidden`, `routing.go` | kernel `reroute`, on a routing steer |
| Coordinator pool exists | `CoordinatorPoolConfigured`, `routing.go` | kernel `escalateBlockedWakes` |
| Arm ranking | `rankArms`, `routing.go` | `selectScoredArms`: enqueue, `Pull`, reaper |
| Effort inside a model | `pickProfile`, `routing.go` | `modelArms` |
| Scores | `ScoreArms`, `genome/bandit.go` | `selectScoredArms`; the kernel builds dispatch with `NewWithGenome` |
| Second pool ranking | `Admit` with `pickPool`, `broker/decision.go` | **none**: only tests call it |

**The sweep sort does nothing.** All runs queued by one sweep get the same `started_at`. The capacity check counts leased runs only, so an earlier enqueue never takes a place from a later one. `Pull` then sorts by its own rules. The sort also ignores the emergency flag, which would be a bug if it had an effect.

**No view shows the queue order.** `activeRuns` in `kernel/queries.go` drops unleased runs. The Board and Goals sort Objectives, and `mine` sorts items by state and age. The `dispatch_stall` alert only counts queued runs.

### Inputs

"Default" means a fleet with plain model names, no costs, no tags and default thresholds.

| Input | Set by | Applied in | Kind | Needed by | Verdict |
|---|---|---|---|---|---|
| Objective priority | `objective add`, `objective priority` | `Pull`; sweep | order | default | keep, drop the sweep copy |
| Emergency flag | `objective emergency` | `Pull` | order | owner command | keep, as priority -1 |
| Role: coordinator first | role | `Pull` | order | default; coordinators starved without it (`3092d4f`) | merge into the item field |
| Item priority | `priority` steer | `Pull`; sweep | order | owner command (`02dfd77`) | keep, drop the sweep copy |
| Started-work rank, "finishing work" | role, earlier leases | `Pull` | order | default (`01cc8ce`, `f0ddf46`) | keep: one input, two names |
| Queue time | `runs.started_at` | `Pull` | order | default (`33c5349`) | keep |
| Item ID, then run ID | ID generator | `Pull` | order | tie only | keep the run ID alone |
| Pull target, only or exclude roles | node pull request | `Pull` | filter | node merge and verifier slots, acceptance | keep |
| State, open Ask, dependency, paused KR | kernel state | enqueue and `Pull` | filter | default | keep, write once |
| Delivery, review, merge retry, path claim | kernel state | `Pull` | filter | default | keep, merge and verifier only |
| Data policy, node acceptance | node registration | `filterArms` | filter | default | keep |
| Capability and allowed runtime | `required_capabilities` | `filterArms`, three places; `RunForbidden` | filter | item setting (`b9e314c`) | keep, one predicate |
| Excluded runtime or model | `not:` entries | same places | filter | item setting (`fa0beb8`) | same predicate |
| Coordinator exclusions | items behind its triggers | `triggeredExclusions` in `Pull` | filter | item setting (`9aea8e1`) | keep |
| Quota wait | probes, circuit, units | `poolCircuitEligible` | filter | default; claude, codex and agy adapters report units | keep, given |
| Second quota admission | nobody | broker `Admit` | rank | nobody | **remove** |
| Token and wall cap | item budget | `capReached` | filter | item setting | keep |
| Tier floor | complexity, `min_model_tier`, role | `BaseTier` | filter | default | keep, given |
| Target tier passed by callers | `RequestedTier`, `leaseTier` | `filterArms` argument | filter | repeats what `filterArms` can derive | **remove the argument** |
| Escalation | capability failures | `RequestedTier` | rank | default | keep |
| Lowest effort (rebase) | rework decision, on the queued event | `BaseTier`, `desiredTags` | filter and rank | rebase rework | keep |
| Work tag match | item tags, task type; model `tags` | `rankArms`, first | rank | shipped example | keep |
| Role tag match | role; model `tags` | `rankArms`, late | rank | shipped example tags a model `review` | keep |
| Resume node | lost or silent worker | `rankArms` | rank | default | keep |
| Other vendor | latest worker runtime | `rankArms`; again as learned weight | rank | default | keep, one source |
| `AvoidRuntime` | audit trigger | enqueue only | rank | repeats the previous row | **remove** |
| Failed pool and node | failed run | `rankArms` through four options | rank | default | keep, derive from the failed run |
| Declared cost | model `cost` | `rankArms`, `pickProfile` | rank | shipped example | keep |
| Pool health | circuit, probe | `rankArms` | rank | default | keep |
| Learned score, exploration | run outcomes | `ScoreArms` | rank | default after 30 runs in a bucket | keep |
| Static tier score | tier distance | `scoreStatic` | rank | nobody: equal tiers are compared first | **remove** |
| Remaining units | probes | `rankArms` | rank | the same three adapters | keep |

## Target

### Order

New file `order.go`, 57 lines. It replaces the 155 lines of closures and sort in `Pull`.

```go
// queueKey is the place of one queued run in the dispatch order (SPEC §4.3); lower goes first.
type queueKey struct {
	objective int // -1 for an emergency Objective, MaxInt without one
	item      int // -1 for a coordinator run, MaxInt without an item priority
	rank      int // 0 finishes started work, 1 starts an item, 2 is everything else
	queuedAt  time.Time
	id        domain.ID
}

func (a queueKey) compare(b queueKey) int
func newQueueKey(run domain.Run, d *domain.Dossier, started bool,
	objectives map[domain.ID]domain.Objective, krs map[domain.ID]domain.KeyResult) queueKey
```

Priorities are nonnegative, so -1 is free for both special cases. `Pull` builds one key per queued run and sorts.

The goal asks for one function used by enqueue, pull and every view of a queue. After the sweep sort is gone, `Pull` is the only place that orders runs, so it is the only caller. A view that shows the queue later must use the same key. Exporting it now would serve nobody.

### Filters

One list, in this order. The first match names the wait.

1. `Pull` only: target and role limits of the request.
2. `itemHold`, shared by enqueue and `Pull`: state, open Ask, dependency, paused Key Result.
3. `Pull` only, for merge and verifier runs: review, merge retry limit, mutation check, path claim. For shadow runs: the proposal is still open.
4. `filterArms`, shared by all four callers: data policy, node acceptance, capabilities and routing entries, quota, token and wall cap, tier floor.

```go
func itemHold(ctx context.Context, r store.Reader, d domain.Dossier, role domain.RunRole,
	shadow, paused bool) (EnqueueResult, error)

// One arm per model, before filtering, so an entry that names a model is checked once.
func modelArms(arm armCandidate, rebase bool) []armCandidate
func entriesAllow(entries []domain.RoutingEntry, role domain.RunRole, runtime, model string,
	fleetRuntimes map[string]bool) bool // filterArms and RunForbidden
func (c armCandidate) atTier(floor, target int) (armCandidate, bool) // last filter, picks the effort
```

`Pull` calls `itemHold` before it repairs a missing reviewer. That is safe because enqueueing that reviewer passes the same check.

`CoordinatorPoolConfigured` stays. It ignores quota and lost nodes on purpose, and `filterArms` cannot.

### Ranking

```go
func rankArms(arms []armCandidate, pref armPreferences, learned bool) []armCandidate
func (c armCandidate) assign(run *domain.Run, workerRuntime string) // enqueue, lease and reaper
```

One `cmp.Or` chain. `learned` is true when the bucket has enough runs and the item has no capability failure on this intent.

`pickProfile` stays as the step that reduces a model to one effort. Ranking every effort as its own arm would change what exploration draws from.

A lease keeps the queued arm while it is still eligible (`preserveQueuedArm`). Otherwise the lease or the reaper ranks again with the same function.

### SPEC §4.3 as one table

This replaces the first paragraph and the "Pull orders" sentence. §7.3 then points here instead of repeating the order. The definitions of tiers, scores and entries stay below the table.

| Step | Rule, in order | If nothing is left |
|---|---|---|
| Next run | 1. emergency Objective, then Objective priority; 2. coordinator runs, then item priority, then items without one; 3. merge, verifier, reviewer, item audit and continued worker runs, then first worker runs, then the rest; 4. queue time; 5. run ID | |
| Item filters | state; open Ask; unconfirmed dependency; paused Key Result | none, human, deps, L3 |
| Pool filters | data policy; node acceptance; capabilities and routing entries; quota circuit and capacity | node, node, node, quota |
| Item cap | token and wall cap | budget |
| Model filter | tier floor, keeping the arms nearest the target tier | node |
| Model ranking | 1. work tag match; 2. resume node; 3. other vendor (cold bucket only); 4. not the failed pool, then not its node; 5. cold bucket: declared cost then higher tier if all arms have a cost, otherwise nearest tier; 6. healthy pool; 7. more tag matches; 8. exploration, then score; 9. more remaining units; 10. pool, node and model | |

## Removed

Production lines. "Net" is measured on the scratch copy and includes the replacement.

| Removed | File | Lines today | Net |
|---|---|---|---|
| `runPriority`, `itemPriority`, `hasEarlierLeasedWorker`, `pullRank`, sort closure, `objPriority` | `scheduler.go` | 154 | -80 |
| Sweep sort, its two priority maps and two reads, `compareOptionalInt` | `kernel/maintenance.go` | 51 | -50 |
| `Admit`, `wait`, `poolFit`, `assessPool`, `pickPool`, `governingPool`, `AdmitRequest`, `AdmitDecision`, seven wait reasons | `broker` | 149 | -146 |
| `rankArms` branches, `tierOr`, `runtimeAllowed`, `modelAllowed`, second and third entry check, the `effectiveTier` argument | `routing.go` | 268 | -118 |
| `leaseTier`; options `ignoreRunID`, `avoidPoolID`, `avoidNodeID`; three copies of the arm-to-run assignment | `scheduler.go` | 122 | -64 |
| `staticTierScore`, `sortScoredArms` (callers use a map) | `genome/bandit.go` | 29 | -28 |
| `EnqueueRequest.AvoidRuntime`, `AuditTrigger.WorkerRuntime` | `dispatch.go`, `audit`, `kernel/audit.go` | 12 | -7 |
| Second copy of the item checks | `scheduler.go` | 64 | -29 |
| **Total** | 81,775 to 81,253 | | **-522** |

No operator setting, flag, table or stored field disappears: each one has an owner command, an adapter or a shipped example. What goes is duplicate code. `leaseTier` had a branch for runs without an item that are neither meta nor deterministic, and no such run exists.

Considered and kept:
- **Role tag match.** It looks like the work tag match, but the setup guide tags a model `review`, and that only works through this input.
- **`Broker.Backoff`.** Probes use the same function, and an integration test checks it.
- **Tier lists in `genome` and `domain`.** Merging them saves a few lines but touches the separate tier-floor item.

## Behavior changes

None for a normal queue. These are the cases where two paths disagree today, or where a tie or a refusal moves.

| Case | Today | Stays |
|---|---|---|
| Emergency Objective in the sweep | sweep ignores the flag, `Pull` obeys it | `Pull`; no visible effect |
| Equal order and equal queue time | item ID, then run ID | run ID. Both are random, so the choice was arbitrary before |
| Coordinator run of a split Objective shard (`O:<id>#<n>`) | the suffix is not cut, so it sorts after every Objective; `KR:` shards cut it | cut for both; it gets its Objective's priority |
| Runtime to avoid for an audit | enqueue uses the trigger's value, which counts shadow and lost runs; lease uses `workerRuntimeForRole` | `workerRuntimeForRole` |
| Rebase run whose item allows only a model tagged `rebase` | the capability filter hides that model and refuses the run, the tier filter would accept it | accepted. In rare cases the stated wait reason also differs |
| `reviewer_independence` after the reaper moves a run | old value until the lease corrects it | correct at once |

**Left open.** The kernel's `blockingAsk` also blocks on a timed-out Ask whose default is to keep waiting. Dispatch's `hasOpenAsk` does not, so a run queued before the timeout can still be leased. Fixing it changes when work starts, so it needs its own item. This design neither fixes nor worsens it.

## Tests

### Merge

- `TestDispatchOrderByObjectivePriorityThenDossierID`, `TestEmergencyObjectiveDispatchesAheadOfHigherRankedWork`, `TestCoordinatorRunsAreNotStarved`, `TestItemPriorityOrdersQueuedRuns`, `TestStartedItemsFinishFirst` and `TestOldRunsAreServedWhileNewOnesArrive` each seed a fleet and pull until it is empty to check one field. They become one table over `queueKey.compare`. One `Pull` test stays: a priority changed while queued takes effect on the next pull and leaves running work alone.
- `TestPullLeasesSameRunAsBefore` keeps only its point about terminal history. The order part moves to the table.
- `TestSelectModelsEqualCostPrefersStronger`, `TestSelectModelsWithoutCostUnchanged`, the three `TestCostOrder*` tests and `TestCostDoesNotOutrankFailoverAvoidance` become one table over `rankArms`. The unavailable pool in `TestCostOrderingRespectsAvailability` is already covered by `TestHardFilterOrder`.
- The five `TestAdmit*` tests go with `Admit`.
- `TestScoreArmsStaticWarmupAndCrossVendor` drops its tier assertions, which `TestStaticRoutingAndCapabilityEscalation` checks through dispatch.

### Write first

Neither version should differ on these, so they must pass before and after the change:

1. A batch-suite verifier has no item and still has rank 0. The first draft of this design broke it and no test failed.
2. Runs queued by one sweep are leased in Objective order, whatever order the sweep visits them.
3. `Pull` skips a queued run whose Key Result was paused after it was queued.
4. `rankArms` prefers the resume node, and a learned reviewer weight decides between two other vendors in a cold bucket.

Two more fail today and land with the fix: the split `O:` shard in commit 1, the rebase-only model in commit 2.

## Steps

Each commit is green alone.

| Commit | Content | Production lines |
|---|---|---|
| 1. `dispatch: order the queue with one key` | tests 1 and 2, `order.go`, sweep sort and `Admit` removed, order tests merged | -276 |
| 2. `dispatch: filter and rank arms once` | tests 3 and 4, `itemHold`, `entriesAllow`, `atTier`, `rankArms` chain, `assign`, `AvoidRuntime` and the static score removed | -246 |
| 3. `docs: state dispatch as one table` | SPEC §4.3 table; §7.3 points to it; §8.5 loses the batch admission sentence, which described `Admit`; this note deleted | 0 |

The two given items land first and touch `filterArms`, `BaseTier` and the quota wait, so the implementer measures again on that base. If a step does not shrink the code, stop and say why.

On the scratch copy with all code changes, the tests of `dispatch`, `kernel`, `genome`, `broker`, `audit`, `api`, `nodeagent`, `cli` and `integration` passed. Four test edits were needed: the `Admit` tests were removed, the expected tie order was swapped, calls were adapted to the new signatures, and the static tier assertions were dropped. The merged and new tests above are not written yet.
