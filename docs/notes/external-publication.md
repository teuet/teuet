# Design note: publishing a delivery to an external system

Status: design. The implementing item moves the lasting rules into SPEC §4.10 and §12.3 and deletes this note.

A reviewed delivery can be handed to an external system, wait there for days without a lease, and be confirmed after
its content was compared. The main idea: **an external publication is the item's merge, with another target.** It keeps
`action = merge`, so the gate, the acceptance and the post-merge checks apply without a second rule.

How this was checked: the whole target was built in a scratch copy of `e88b2b8` and run with a real kernel, SQLite, Git
and the fake publisher. Tests marked * below passed there. The prototype is not part of this change.

## Today

| Fact | Where |
|---|---|
| The publisher contract, client and fake exist. Nothing calls them | `internal/plugin/publisher.go`, `plugins/publisher/fake` |
| A merge run fences its operation, moves the protected branch and records the outcome while it holds its lease | `merge/runner.go`, `nodeagent/fence.go` |
| A side effect is `requested`, `fence_rejected`, `committed` or `outcome_unknown`. The states are listed in a schema CHECK | `0001_baseline.sql` |
| A merge needs the cleared review, the checks, the current delivery and a valid target. These conditions ask for `action = merge` | `sideEffectGuardFailure` |
| An item counts as published when a committed merge effect belongs to a run leased for the current delivery | `dispatch.PublishedTargets`, `DeliveryRuns` |
| `op_id` is a hash of item, intent revision, action and target. It gets the suffix `@<artifact>` when an earlier delivery already landed | `dispatch.PublicationTarget` |
| The wait `external` exists for parked items and unknown dependencies | `kernel/dossier.go` |
| A delivered item raises alerts after 1 and 72 hours, and is parked when nothing happens for the inactivity period | `audit/detectors.go`, `parkInactive` |

## Target

### State and schema

One new state, `submitted`, and its event `side_effect.submitted`. While submitted, `result_ref` holds the external
reference. Once committed it holds the landed commit, as for a merge today. No column is needed for the artifact: the
effect names its run, and the lease of that run names the artifact. The merge run records `submitted` and ends as
succeeded, which frees the lease.

Migration `0009_external_publication.sql`, for both databases:

- **SQLite** rebuilds `side_effects` as 0008 rebuilt `alerts`: create, copy, drop, rename, then create the indexes
  `side_effects_dossier` and `side_effects_run` again. **Postgres** replaces the constraint `side_effects_state_check`.
- The state CHECK becomes `length(state) > 0`. The states stay defined in `internal/domain`, so the next one needs no
  rebuild.
- Both add the nullable column `repositories.publish_to`.

No table references `side_effects`; its own references go to `dossiers` and `runs`. Checked on both databases*: a row
with every column filled is unchanged, both indexes and both references exist, and an empty state is refused.

### Binding

`publish_to` on the repository record is the one new setting: `<publisher>=<external target>`, for example
`fake=example.invalid/alice/project:main`. A person sets it with `teuet repo add --publish-to`; empty means local merges.

- It is in the ledger and not in `node.json`. A node that missed a local setting would merge into its local branch and
  bypass the external review. With the ledger binding, L0 refuses that target.
- The ledger names no command. The node starts `teuet-publisher-<publisher>` from its own path, like a runtime adapter.
  Credentials stay with the publisher (K5).
- `RefBinding` does not fit: it belongs to one item, and the observer reads it as a link from commits to that item.
- The binding cannot change while an effect of that repository is submitted or unknown.
- An item with several repositories cannot publish to a bound one (`invalid_merge_target`); the contract covers one.

### Publishing

The merge run gets `publish_to` in its brief. The node checks the commit message, asks the fence, calls `publish` once
and records the reply. `PublicationTarget` returns the external target, and every reader of the target follows.

The gate is `sideEffectGuardFailure`, unchanged except that an open change of the same item blocks a second operation as
a requested one does. No condition is copied and none is asked only for external changes.

### Asking later

Each heartbeat reply lists the open external changes this node answers for: operation, run, artifact, external
reference, and whether to withdraw. The list is computed from the ledger every time, so there is no schedule to store.

- **Who:** the node that published. Once L0 has marked it lost, any node with the repository. If the delivered commit is
  not in that node's checkout, comparing fails and ends as repeated errors.
- **How often:** the node waits `retry_after_seconds`, or 5 minutes when none is given. The time is kept in memory; a
  restarted node asks at once, which is harmless. Calls run in their own loop and never delay a heartbeat.
- **Recording:** `ResolveSideEffect` already settles an operation by `op_id` without a lease. It gets a node route and
  the run ID. L0 refuses a node that may not answer, and a run that is no longer the one on the effect.
- An answer that changes nothing writes nothing.

### Comparing content

The node compares the landed commit O with the delivery D. The answer is yes when O is D. Otherwise it replays D with
the same `replay` a local merge uses, so changes that landed in between are accepted under the same rule as today, also
in the same file. O matches in one of two ways:

1. **One commit** (squash or merge commit), P = O^1: replaying D onto P gives exactly the tree of O, and P to O changes
   the same files by the same number of lines as D does. Without the second condition, a commit added between two
   rebased commits would pass, because replaying a part that already landed changes nothing.
2. **A rebase** of the n > 1 commits of D, P = O~n: P..O is exactly n non-merge commits C_1..C_n, replaying D onto P
   gives n commits R_1..R_n, and tree(C_i) = tree(R_i) for every i. The last tree alone proves nothing: when main moved
   from M0 to M1 and a squash of two commits drops M1, O has the tree of D and O~2 is M0. Here C_1 = M1 is not R_1.

A replay that conflicts, or another number of commits, is no match for that P. No match at all is a mismatch.

The base of D is taken from the first parent of O, not from O. A merge commit contains D, so its merge base would be D
itself, the reviewed difference would be empty, and any extra content would pass. The prototype had this error and the
table test found it.

On a match, and only then, the node makes sure that the local branch contains O, so later work starts there. If O is
already the tip or an ancestor of it, because a later external merge was observed first, the branch stays where it is.
Otherwise `UpdateProtectedRef` fast-forwards it. If neither contains the other, that call fails and counts as a failed
call (row 14). The ancestor check never replaces the comparison. The node then reports `committed` with O, and the
existing evaluation decides: required checks run on O as after a replayed merge today, and a human check still needs the
human. When the approval flow note is implemented, its `settle` is the one call.

On a mismatch the effect becomes `fence_rejected` with the reason `external_content_mismatch`, and a worker is asked to
deliver exactly the landed content, so that it is reviewed like any delivery. Publishing it again returns the same O,
which is compared again. If O dropped commits of main, a new commit with its content does not match either. After two
such rounds the existing limit asks a person.

### Showing and ending the wait

- The item waits on `external` and shows the external reference. If a person still owes a decision, that wait is shown
  first, as today. Waiting on `external` raises neither the 1-hour nor the 72-hour alert.
- **Deadline:** the existing inactivity period, counted from the submission. `parkInactive` does not park such an item.
  It asks the owner one question, once per operation: acknowledge to keep waiting, or park or cancel to withdraw.
- **Withdraw** is not an event. A change is unwanted when its item is cancelled, confirmed, parked or on another intent
  revision, and the heartbeat list says so. Folding needs a cancelled or confirmed item, so it adds no case.
- After a goal change the review runs at once. Only the new publication waits until the old change is closed.

### Left out

A scheduler, a stored next query time, a query run or role, a column for the artifact, a second gate, a setting for the
deadline or the interval, a list of publishers per node, a new kind of question, and a command to withdraw by hand.

## Rules

The first matching row wins. *Unwanted* is defined above.

| # | Recorded fact | Next step |
|---|---|---|
| 1 | Delivery ready to merge, repository bound, change of an earlier goal still open | wait; withdraw that change first |
| 2 | Delivery ready to merge, repository bound | merge run; `sideEffectGuardFailure`; `publish` |
| 3 | Guard refuses while an earlier delivery is submitted | record the refusal, keep `submitted` |
| 4 | `publish` answered with an error | `fence_rejected` (`publish_refused`), keep the reference; the merge is retried as after an environment failure |
| 5 | `publish` gave no readable answer | one `query`; its answer counts, otherwise `outcome_unknown` |
| 6 | Report from a node that may not answer, or for another run | refuse, write nothing |
| 7 | Open and unwanted, publisher can withdraw | `withdraw`, then rows 9-13 |
| 8 | Open and unwanted, publisher cannot withdraw | ask the owner once to close the named change; keep asking for its state |
| 9 | `submitted` | end the run, wait on `external`; after the deadline one question to the owner |
| 10 | `committed`, unwanted, content matches | branch as in row 11; record it, tell the owner that it landed; the item does not move |
| 11 | `committed`, content matches | fast-forward the local branch unless it already contains the landed commit; `committed` with that commit; the existing acceptance decides |
| 12 | `committed`, content differs | `external_content_mismatch`; if still wanted, rework that delivers the landed content |
| 13 | `rejected` | `external_closed`; if still wanted, rework with the reason marked as information from outside |
| 14 | `unknown`, or five failed calls in a row (counted in memory; a comparison or branch update that fails is one) | `outcome_unknown` and its existing question; if unwanted, the question of row 8 instead. The node keeps asking |
| 15 | Definite answer while `outcome_unknown` | rows 9-13; the question closes |
| 16 | Corrected delivery, change open | same `op_id`, new run on the effect; the publisher updates the change |
| 17 | New delivery, change landed or closed | target `@<artifact>`, a new change |

Three rules follow from the table:

- **An earlier result never confirms a later delivery.** The effect names one run and that run one artifact. A report
  must name the same run, and `PublishedTargets` counts only runs leased for the current delivery.
- **Only a compared commit confirms.** For an external change the unknown-outcome question does not offer "committed".
- **Rework counts as today.** Rejections and mismatches use `reworkMergeConflict` at the item's normal tier with a full
  new review, and share its limit of two per intent revision.

## Failure cases

| Case | What happens | Test with the fake |
|---|---|---|
| Receipt lost after publishing | row 5: the query finds the change by `op_id` | `TestExternalLostReceiptAndRepeat`* (`arm lose-reply`) |
| Node dies between publishing and recording | lease expires, `outcome_unknown` as today; the next query restores `submitted` and closes the question | `TestExternalNodeDiesAfterPublish`* |
| Repeated call | same `op_id` and commit take effect once | contract test (exists) |
| Node restart while waiting | asks at once, writes nothing when nothing changed | `TestExternalMainPath`* |
| Node gone | another node with the repository answers; before that it is refused | `TestExternalStranger`* |
| Rate limit on `publish` | row 4, then the retry succeeds | `TestExternalRateLimit`* (`arm rate-limit`) |
| Rate limit on `query` | next call after `retry_after_seconds`; the fifth failure in a row is row 14, and recovery closes the question | same test* |
| Update refused, then the item is cancelled | the change of the earlier delivery is still withdrawn | `TestExternalRefusedUpdateThenCancel`* |
| Rejection | row 13, then row 17 | `TestExternalRejection`* (`reject`) |
| Rework while waiting | row 16; a late result for the earlier run is refused | `TestExternalReworkWhileWaiting`* |
| Deadline | one question in 30 days, not parked, still confirms later | `TestExternalDeadline`* |
| Goal changed while waiting | row 1 | `TestExternalGoalChangeWithdrawsFirst`* |
| Parked, then resumed | withdrawn, then a new change for the same delivery | `TestExternalParkAndResume`* |
| Publisher cannot withdraw | row 8; closing it by hand closes the question | `TestExternalWithdrawUnsupported`* (wrapper that hides the operation) |
| Publisher unreachable after a cancel | the owner is told which change to close; the withdraw is still tried | `TestExternalUnreachableAfterCancel`* |
| Merged outside after the item was cancelled | row 10 | `TestExternalMergedAfterWithdraw`* |
| Merges observed out of order: B landed on A, B is asked first | row 11 twice: B moves the local branch, A leaves it; both items are confirmed | `TestExternalObservedOutOfOrder`* |
| Local branch went another way | row 14, the branch stays | `TestExternalDivergedLocalBranch`* |
| Other content landed | row 12; confirmed only after the landed content was reviewed | `TestExternalMismatchNeedsReview`* |

### Accepted risks

- **Commits before the change.** If someone adds a commit in front of the rebased delivery, it looks like any other
  commit that landed on the external branch, even one that reverts others. The item does not claim it, and the required
  checks run on the result. A commit inside the rebase is a mismatch.
- **Part of the delivery landed earlier.** If its first commit is already on the external branch under its own ID, it
  counts as landed, as in a local merge. A later external commit that undoes it is not noticed.
- **Landed content that drops commits.** If the worker delivers O itself, it matches after its review. Its difference
  from the old local branch does not show the drop, only its history does.
- **Trust in the publisher.** That O is on the external branch is the publisher's word. The content is compared.
- **A person can overrule.** `side-effect resolve --outcome committed` with a commit still works on an unknown outcome,
  without a comparison.
- **A false mismatch** is possible when a conflict was resolved outside, or when a rebase reordered, joined or dropped
  commits. It costs one more review.
- **A correction can lose a race.** If the earlier delivery lands just before its update, row 12 asks for the landed
  content and the correction needs a new item.
- **Withdrawn twice.** Parking and resuming the same delivery a second time finds its second change closed too. That is
  read as a rejection and costs one rework.
- **The local branch follows only landed deliveries.** Other external commits arrive with the next one. Until then a
  worker can start from an older base.
- **Every heartbeat reads the side effects.** If this shows in the query-count tests, the read gets a state filter.

## Tests

Written with the change, all with an injected clock and no wall-clock limits:

- One kernel and node harness as in `merge_race_test.go`, extended by the fake, for the tests named above. They share
  the fixture; the withdraw cases become one table.
- `TestSameContent`*, a table whose commits are built with Git. D has two commits, and main moved in the same file.
  - Match: unchanged; squash onto the old and onto the moved main; merge commit; rebase of both commits onto the moved
    main, also with another commit in front.
  - `external_content_mismatch`: **D squashed onto the moved main while dropping M1**, the same as a merge commit and as
    a rebase; only a part of D; extra content in a squash, in a merge commit, on top of a rebase or inside it; steps in
    another order; a merge commit among the steps; a replay that conflicts; other content.
- `TestExternalObservedOutOfOrder`*: A and B are submitted, A lands as O_A and B on top as O_B, and the node sees O_B
  first. Both items are confirmed and the local branch stays at O_B. The fake squashes only onto the published base, so
  the test builds both commits and writes them into the state of the fake.
- `TestExternalContainedCommitIsCompared`*: other content that the local branch already contains is a mismatch.
- `TestExternalProbeRunsOnLandedCommit`*: with a required probe, nothing is published before it passes, and the item
  confirms only after it passed on the squashed commit.
- `TestExternalGateAndBinding`*: a bound repository refuses the local branch and any other target, and keeps its
  binding while a change is open.
- The existing guard cases of `CheckSideEffect` run for both a local and an external target, which proves the one gate.
  Several repositories with a bound one are refused there too. Neither was run in the prototype.
- `TestExternalPublicationMigration`*: the check described under State and schema, on both databases.

## Steps

Production lines of the prototype, without the two SQL files: **665**.

| Group | Lines | Mostly |
|---|---|---|
| Kernel, dispatch, store, API | 370 | the list for the heartbeat, the report, rows 1-3, 6, 10 and 12-17 |
| Node agent, merge | 294 | publish, query loop, comparison (67 lines) |
| CLI | 1 | the flag |

With the prototype, the kernel, dispatch, audit, store, merge, work, API, node agent, CLI and integration suites passed.

1. **`kernel: let a merge wait for an external system`** - migration 0009, `submitted`, the report by `op_id`, waits,
   deadline and withdraw list, with kernel tests. No repository can be bound yet, so nothing changes for users.
2. **`nodeagent: publish deliveries through a publisher`** - publish, query loop, comparison, `TestSameContent` and the
   tests with the fake, which bind through the store.
3. **`cli: bind a repository to a publisher`** - `--publish-to` and its checks, SPEC §4.10 and §12.3, EXTENSIONS and
   SETUP. Deletes this note.
