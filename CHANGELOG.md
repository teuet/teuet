# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Breaking changes

- **Versioned HTTP views require `contract_version: 5`; `TeamView` drops `in_flight` and `owned_dossiers`.** Per-member work now lives in `NowView.People` and `BoardView.People` (`teuet status --people` and the Work People view). The Go HTTP client rejects versioned view responses whose `contract_version` is not `5`; upgrade CLI binaries and custom Go HTTP clients together with the server.
- **`teuet dossier add` is removed.** Invoking it fails in one line naming `teuet do --detach`.
  - Goal only: `teuet do --detach "…"`; under a Key Result: `teuet do --detach --kr <KR_ID> "…"` (or `--goal "…"`).
  - Repository target or no repository: `teuet do --detach --repo-target … "…"` or `teuet do --detach --no-repo "…"`.
  - Item options (`--title`, `--check`, `--depends-on`, `--due`, `--owner`, `--priority`, `--complexity`, `--task-type`, `--tag`, `--min-model-tier`, `--capability`, `--tokens-cap`, `--cost-cap`, `--wall-cap`): pass the same flags to `teuet do --detach`.
  - Review check: `teuet do --detach` always appends a required `review` check (even when `--check` supplies a `probe` or `mutation` check), so the complexity-`S` small-delivery review skip does not apply to CLI-created items.
  - JSON output: `teuet --json do --detach …` writes newline-delimited event objects (`created` carries the item in `data`) instead of a single item object.

### Added

- Check closed items again with `teuet kr edit <kr> --recheck <percent>|none`: items of that Key Result are drawn when they close, their blind checks run before new work and beside each other, and an item judged wrong is reopened once by L0, then left to the supervisor. `teuet goals`, Work and the supervisor brief split closed items into checked right, judged wrong, not checked yet and cannot be checked; `teuet efficiency` lists the tokens of these checks as `recheck`.
- Shared per-member status via `teuet status --people` and a People view on the Work page (beside the default order by goal): one line per member showing what runs, whom they wait for, who waits for them, the next due date, critical-path presence, and "at risk" when an item is past its date or depends on an unreleased item with a later date or past its own. `TeamView` drops `in_flight` and `owned_dossiers` so nothing is shown twice.
- L0 sequential comparisons for system-proposed rules, anti-patterns, and lenses: reads first-delivery acceptance, tokens per closed item, and post-merge problems of every enrolled item (including parked and cancelled) 24 hours after its creation, proposes keeping clearly better changes, stops clearly worse changes at the first sweep with enough evidence and notifies the supervisor, proposes removing inconclusive changes after 7 days with `"no difference shown"` and the detectable difference, and surfaces results in `teuet rules`, one line of the daily digest, and the Evolution view (which drops removed funnel stages). Human-authored rules activate immediately without comparison.
- Request work from another member with `teuet ask request --to <member> [--for <item>] --goal "…" [--check "…"]` (and report landed-item gaps with `--back <item> --reason "…"`). Requests use Ask and its inbox, wake the addressee's supervisor first (or the person when no supervisor is assigned), hold the requester's item while open (one open request per item and member), and let the addressee or their supervisor accept under a Key Result (creating the item and dependency in one transaction, with goal/check diffs shown to the requester) or refuse with a required reason; timeouts remind the requester without accepting anything. Refusals of changes to another member's item now name `teuet ask request`.
- Share current space decisions, limits, and known traps with `teuet known` (`add [--replaces <id>]`, `remove`, `history`), stored as append-only versions in `l3_journals` with a 3 KB rendered limit, relayed-message verification for person entries, supervisor brief and Activity visibility, and read-only display on Work. Workers, reviewers, and L2 receive the current page when each round starts and record the version seen on the run.
- Register a shared Git branch with `teuet repo add --path . --target "main:git=<URL>#<branch>"` so nodes on different machines fetch before work, replay and test on the newest tip, fast-forward push using each user's Git configuration (never `--force`, no credentials in L0), and verify post-merge on the shared branch. Lost push answers are resolved by any node checking whether the shared branch contains the recorded commit; refused pushes go to the supervisor without retrying; multi-node repositories without a target warn once on join, node registration, and `teuet status` until a target (or `--target "main:local"`) is set.
- Restrict item changes to the owner, the supervisor whose active token belongs to that owner, L2, and L0 rules; others are refused with the owner name and `teuet ask open`. Remarks (`teuet say`) from others stay on the item, never enter briefs or reach running workers, and notify the owner's supervisor (or the owner when there is none). Add `teuet dossier transfer <item> --to <member> --reason "..."` for humans to transfer ownership while keeping runs and evidence intact and moving open questions to the new owner.
- Start an item from a checkout with `teuet do`. Follow its progress or detach
  for a background service. Items can start in the project space's Unfiled list
  and be filed under a goal later.

- Optional design-first step inside an item via `teuet dossier add --design-first` or a goal steer (`--design-first`), or chosen by the worker on its first run with `Design-Review: request`. L0 runs one cross-vendor design review (falling back when only one vendor is available), resumes the worker in the same session with the design and findings on approval or requested changes, escalates to the supervisor when the goal itself is wrong, and passes the design to code review without counting the design run as an attempt or in first-pass rate.
- Reopen confirmed items with `teuet reopen <item> --reason "..." --evidence <ref>` (or `--close` to close again unchanged when evidence shows the prior result was right). Reopening starts a new intent revision with the same goal and checks, notifies dependents via `upstream_changed:reopened` while keeping their dependencies met, requires new authorization for external publications, deployments, and operations, and reports reopen counts on items, key results, `teuet goals`, and `teuet efficiency`. L0 also reopens automatically when a blind-sample recheck finds an error still on the target or a required post-merge check fails twice. Replaces `file_fix_forward`, `fix_forward_no_new_test`, and follow-up links on `defect.reported`.
- Optional design-first step inside an item via `teuet do --detach --design-first` or a goal steer (`--design-first`), or chosen by the worker on its first run with `Design-Review: request`. L0 runs one cross-vendor design review (falling back when only one vendor is available), resumes the worker in the same session with the design and findings on approval or requested changes, escalates to the supervisor when the goal itself is wrong, and passes the design to code review without counting the design run as an attempt or in first-pass rate.
- Order work with `teuet order`, `teuet limit` and `teuet first`: hold an item's start or only its merge until others landed, cap the worker runs of a key result or runtime, and put an item first in its rank. Waiting items name the order or limit that holds them. `POST /api/v1/dossiers/{id}/dependencies` also takes `at_merge`, `reason` and `pin`.
- Efficiency breaks down token use by stage and token part, includes hosted supervisor
  usage, and adds a weekly comparison to the daily digest.

- Workers, reviewers and coordinators see what the direct upstream items of their item delivered, concluded and decided,
  in one bounded and redacted reference block. Delivered files are readable in the run's temporary directory.
  `teuet say <item> --decision` records a decision, `--replaces` replaces one, and `teuet decisions` lists them.
- Worker briefs include the item's own marked, bounded history from the ledger (latest two rounds in full with runtime/model, closing lines, rejection reasons and failed checks; older rounds in one line each; answered and open questions) and guidance on ending rounds at natural points, delegating heavy reading, and running independent commands together. Reviewer briefs show a clean view with earlier objections on the current goal revision and without the author's closing lines.
- Let a supervisor add and edit Objectives and Key Results for the person it works for using `--on-behalf-of`, `--source-msg-id`, and `--quote` verified through `--verify-message` (emergency Objectives stay human-only, and Key Result `current_value` needs no quote). Activity lists these changes with their quotes, and the person can take one back there or with `teuet okr revert`.
- Notifier requests can name the receiving member, and message verifiers can report `mismatch` or `unsupported` when refusing a relayed write. Both extension contracts keep their existing versions.
- Set optional goal owners, calendar due dates and key result values from the CLI or API.
  Items inherit their key result's date unless they have their own.
- Review comments from opted-in publishers together and apply adopted feedback as one correction to the same external change.
- Use `teuet route` to change an item's runtime, model, or tier without consuming a correction. Leased work finishes its round on routing changes by default. Goal changes let leased workers finish and resume against the revised goal. Use `--now` to end affected work immediately.
- Show goal owners, dates, key result values and item dates in Work, with due status
  and the source of inherited dates.
- L0 handles routine events of worker sessions by itself. When a worker stops, its commit is
  checked or its session resumed; a dead silent run and a first merge conflict are queued again.
  L2 is woken only when that is not enough, also before the owner is asked about a check that
  failed after the merge. The item's activity lists each step as `rule.applied`.
- L2 can add a line to a running worker, restart it, change an item's runtime or tier, its order or the limit of its
  key result, and close a question about a check that failed after the merge once that check passes on main. L0 refuses
  what a person or the supervisor decided. `teuet l2 off|on` switches L2 for an item, key result or objective, and
  `teuet show` lists the last actions with their reasons.
- `teuet l3 wait` wakes at once only for L2 transfers, stopped items, `teuet await <item>` results, key results whose
  items are all closed, words from a person, remarks or transfers on their items, and pressing alerts or questions
  (or any event where L2 is off, or `--dossier`). Ordinary closings and routine settlements collect into one 40-line
  L0 summary delivered with the next wake or after 30 minutes without losing events across restarts. `teuet efficiency` counts order, runtime, restart,
  and replay actions by supervisor, L2, and rules.

### Changed

- A reviewer repairs what blocks itself when it needs at most 50 changed lines outside tests: one commit in the same session, with its model as the author. The required checks run on it and it lands without another review; a failing check, a larger commit or a wrong behaviour without a test sends the findings to the author as before. `teuet show` and the item page name what the reviewer wrote and say that no second vendor has seen it.
- **Breaking** — Upgrade nodes and L0 together. A reviewer states facts for each finding (`reach`, `effect`, `fix_lines`, `location`, `scenario`) instead of a grade, and L0 derives from them what blocks: only an ordinary problem whose effect is not `other`. Other findings stay on the item as notes. A review without these facts is asked once and never sends work back, so a rejection from an older node has no effect and is reviewed again. After a rejection the next review gets only what blocked and what changed since. `teuet show` and the item page show each finding and whether it blocked.
- **Breaking** — Audit findings no longer expire. The next review of an open item says for each finding whether it holds; L2 decides the findings of closed items in batches (repair, dismiss or unsure), and the supervisor gets one line with the number of those left to it. P0 findings go to the supervisor at once as before. `teuet finding act --schedule-rework` also reopens a closed item. Audit precision counts only decided findings (`metric_def_ver` 2); `undecided_findings` replaces `expired_findings`, and findings drop `expires_at`.
- L0 assigns agents and machines in item order. Fleet and `teuet status` show the machine total and its cause. Set or lift a cap with `teuet limit node/<ID> <n>|none`.
- **Breaking** — Upgrade nodes and L0 together. Heartbeats and lease requests carry `capacity`. Ordinary pulls no longer select roles.

- **Breaking:** Run records replace `started_at` with `queued_at` and `leased_at` (backfilled from each run's first `run.leased` event; never-leased runs have no working time), `active-runs.json` uses `leased_at`, pipeline steps replace `duration_seconds` with `working_seconds` and `waiting_seconds`, expensive runs rename `queue_seconds` to `waiting_seconds`, and tier predictability renames its wall-time fields to `expected_working_seconds`, `median_working_ratio`, and `p95_working_ratio`. Every duration names waiting or working; wall-time limits count working time only; Efficiency shows working and waiting time per stage and lists the window's slowest checks and `go test` packages with their share.
- Dependent items may start as soon as an upstream local merge lands after its required pre-merge checks and combined test pass, without waiting for post-merge checks; post-merge checks still gate closing and notify dependents with `upstream_changed` on failure. Items needing human acceptance, incomplete multi-repository publications, and external publications still release dependents at closing. Replayed deliveries with an identical patch apart from line positions and migration numbers retain approval and skip pre-merge checks to be tested once on the merged result. Merge conflicts return to the worker up to the general rework limit instead of stopping on the second conflict.
- Record only each run's own tokens, parts, and cost in continued sessions: adapters declare `usage_scope` (`run` or `session`) in their handshake, and L0 subtracts the prior session total once (handling counter resets and reporting an unknown earlier total as unavailable per K7), so token limits and reports do not double-count. Runs already recorded stay as they are.
- Record why L0 queued each run (`first`, `rejected`, `conflict`, `failed_check`, `goal_changed`, `interrupted`), preserve tokens used before interruption (or mark them unavailable), show the share of tokens spent in further rounds by cause on Efficiency, and show tokens before and after the first file write (or `no data`) on the ten most expensive runs.

- L2 wakes at most twice for the same kind of event and eight times for a goal revision. The automatic extra wake is gone.
  weakens security; a further round judges only what changed; they leave the test suite to the checks. Ledgers with the original text get it too.
- Worker runs continue in the predecessor's worktree under one rule at enqueue, keeping the session only after an interruption, a failed check, or a merge conflict, and starting a new session with a redacted transfer note otherwise; two consecutive environment failures in the same worktree or a landed delivery start a fresh worktree.

- Apply the steer correction limit (2 per 30 minutes per author and item) only to approach or goal corrections that end a leased run or take back a review-approved delivery. Refusals report when the next correction is accepted and suggest `teuet say` to reach a running worker without ending it. Removed the intent-consolidation question.
- Learned routing now defaults to recording only: observations are written without publishing a learned router version or rollback and without changing the static model order, even after the cold start or if a learned version was already published. `teuet node doctor` and the Evolution view report recording only; switch it on with `teuet autonomy set --learned-routing on`.
- Complexity-S deliveries (at most 200 changed lines) are reviewed by default and skip review only when a required `fail_on_base` check proves the change; if that check passes on the base or is missing or inconclusive, review runs before the merge, and L0 records why a small delivery skipped or required review.
- Corrections of a person become rules that hold for every new item and supervisor at once: `teuet rule add "<text>" --for worker|reviewer|coordinator|supervisor --from <member> --quote "…" --source-msg-id <id>`, without a quote when the person runs it. `teuet rule again` records that a rule was said again and whether the brief carried it. The cap of 15 holds for each reader, the Evolution page has a veto for each rule, and only the person removes their own rule.
- `teuet rules` and `teuet rule add|keep|drop|rollback` manage comparisons in the active policy pack. Rules and automatic proposals share two places. Each comparison reaches half of new items for up to seven days. Replacements under comparison must keep the original role. A reviewer of another vendor judges a rule for reviewers before its comparison, unless a person decides first; `teuet rules` says why one waits. Existing items keep their pack through rollback. This removes the canary command, experiment tables and related API fields.
- A repeated correction leads to more than words. When a rule did not reach an item, L0 proposes more readers or tags; when it was not followed twice, a proposer run starts at once and looks for a check, then routing, then a hint, then other words. The supervisor approves what only makes work stricter with `teuet proposal approve`; everything else about a person's rule waits for that person. An approved check is required in every new item with its tags, beside the item's own checks. Two wordings of a rule are compared among items by how often each is not followed, and `teuet rules` shows the repetitions before and since the last change. Rules a person adds or repeats count as active corrections (`metric_def_ver` 3).
- A proposer run starts only for evidence that no earlier run of the same cause has seen, and its brief shows what those runs concluded.
- `teuet rules` and `teuet rule add|keep|drop|rollback` manage comparisons in the active policy pack. Rules and automatic proposals share two places. Each comparison reaches half of new items for up to seven days. Replacements under comparison must keep the original role. Rules reaching reviewers require human approval. Existing items keep their pack through rollback. This removes the canary command, experiment tables and related API fields.

- Skip creating digests and push-only notifications when no `--notifier` command is configured; `teuet node doctor` notes that questions and reports are then seen only on the web page and by the supervisor.
- Route eligible operational questions to the supervisor first, with a reason when they reach the owner.
- Select the ledger by Git checkout and finish team onboarding with one `teuet join`, including runtime setup, branch protection, and a background service named for the profile.

- `concurrency` in `node.json` is now optional and defaults to automatic (`0` or omitted): model runs start while a pool may take work and system memory has headroom, builds and tests share the process's live CPU set across active runs (at least 2 cores each) at lower scheduling priority so heartbeats keep going, and the Fleet view and `teuet node doctor` show what the running node reports to limit runs at once. A changed limit applies at the next heartbeat even while a new runtime in the same file still qualifies, and `teuet node run --once` fails with the reason when no model run may start.
- A runtime added to `node.json` of a running node takes work at once. A heartbeat sent while it qualified retired its pool, and it then waited up to ten minutes for the next probe.

- `teuet status` replaces `teuet now`, which is removed. It shows what needs you, stopped, runs and waits, and the
  quota, with one line for each item: title, short ID, reason, age, what comes next and the command. `--all` shows
  every line and `--since` only what changed. A stop names the failed tests, the review finding or what the worker
  said last. The Work page and `teuet l3 wait` show the same lines. Use `teuet unclaimed` for `now --unclaimed`.
- `teuet show <item>` replaces the text form of `teuet dossier show`, which now always prints JSON. In the board
  read, `status` replaces `in_flight`.
- Walk through fresh hosted L3 setup, four work shapes, and an inbox wake in the [supervisor guide](docs/L3.md).

- A draining node waits up to 75 minutes for its runs instead of 20. The service
  definition allows 80 minutes for a stop, and on systemd signals only the node, so
  the agent CLIs keep running. Run `teuet node service install` again to update an
  installed service. See [DEPLOY](docs/DEPLOY.md#restart-a-node-service).

### Fixed

- The first half minute of a node respects the named runtime: `teuet do --runtime claude` waits while claude is still being checked, `teuet route <item> codex --now` ends other runs before codex passed its check, also when the same routing is given again, and `teuet do --runtime codex/<model>` works as the first command on a machine, also beside a worker without that runtime, and never reaches another vendor's account. Giving the route of a refused model again with `--now` keeps its question open and does not try the model again.
- A goal correction keeps what it does not name: goal, title, checks, dependencies, repositories and their paths. `teuet steer` takes `--check`, `--title`, `--depends-on` and `--repo-target` without `--goal`, clears the checks with `--check none`, lists the checks added, removed and still required by a rule, and reads the current revision when `--base-rev` is missing. An API request that leaves out `acceptance` or `paths_hint` now keeps them; an empty list clears them.
- A stopping `teuet do`, `teuet watch` or `teuet node run` no longer cuts the work of others: a node waits for the lease it has already asked for, a stopping watcher drops open calls instead of refusing them, and a merge that was never allowed to publish runs again without asking a person.
- Merges that landed while L0 was away close by themselves: the node reads the landed commit back from the local branch and L0 records it, also after a person answered only that it landed. Before, such an item merged again and again.
- A hosted supervisor session survives an absence of L0 that is longer than its lease, such as an upgrade.
- The run times migration takes well under a second on a ledger where it took almost a minute.
- Start the next worker round of an item from a stopped round's commit on any machine, even when that commit did not become the item's delivery.
- Keep model and tool output from misclassifying runtime failures or opening credential pool circuits after successful turns.
- Stop cancelled or lost verifier and merge checks at the next node poll, releasing their workspaces and slots. An authorized ref update already in progress finishes.
- **Security fix.** Keep protected branches guarded when Git sets `core.hooksPath`,
  while forwarding the checkout's existing hooks. On 0.3.0, set the repository's
  local hook path in each registered checkout with
  `git config --local core.hooksPath "$(git rev-parse --path-format=absolute --git-common-dir)/hooks"`
  and run `teuet join --install-hooks` or restart the node to install the hook there.
  This workaround uses the common Git directory's hooks in place of the configured custom hooks.

- Keep model and tool output from misclassifying runtime failures or opening credential pool circuits after successful turns.
- Exclude current and earlier item deliveries from unclaimed work in `teuet unclaimed`, `teuet now`, and bypass metrics.
- Count deliveries from external systems in the text and JSON history of `teuet dossier show`.
- Remove stray `null` text next to the full-goal link on the item page.
- Translate the external-change message on the item page in Chinese.
- Reject unregistered repositories and nonexistent dependencies when creating or restating an item, naming each invalid reference.
- Direct people to the web page to approve or reject while a hosted L3 is on duty.
- Suppress idle-wait alerts for delivered items awaiting approval.

## [0.3.0] - 2026-12-23

### Added

- **Work without a commit.** An item without a repository (`--no-repo`) delivers a bundle:
  a set of files under one hash. Reviewer and checks work on those files, and the
  item ends after them without a merge. The item page lists the files and opens
  Markdown, text and images in place.
- **Outside places.** `teuet repo add --external <name>` registers a place without
  a checkout. With a publisher, reviewed files are published there and the item is
  confirmed when the node has compared what the place holds. Without a publisher,
  an item is one operation on the place: its owner is asked first when the policy
  holds it, it runs once, and an unknown outcome is never repeated by itself.
- **A target for each branch.** `teuet repo add --target "<branch>:<publisher>=<external target>"`
  gives every branch of a repository its own external target, or `local`. An item names
  its branch when it is created, `--repo-target '{"repo_id":"<ID>","branch":"release/1"}'`,
  and any number of items can go to the same branch. A branch that does not exist or has
  no target is refused at once and never falls back to main.
- **Items over several repositories.** One item can change several repositories. They are
  reviewed together and published one after another: the next starts when the one before
  has landed and was compared. After a failure only what has not landed is done again,
  and what landed is never sent twice. The item shows one line for each repository.
- **Outside edits are reviewed directly.** When somebody changes the content on the
  external system, that content becomes the delivery and gets its own review,
  without another worker run. This is always on (see [SETUP](docs/SETUP.md)).
- A publisher can report a commit added to an open change as `observed_commit` with `submitted`.
- **Wait for a reviewer of another vendor.** `teuet autonomy set --other-vendor-wait <minutes|-1>`
  sets how long a review waits for a vendor other than the author's; `-1` waits
  without end. One setting covers the whole ledger, and only a person changes it.
- **Accounts for extensions.** The extension guide shows how to give an extension its own
  member and token, what that token can do to the work of others, and how to end it.
- **`teuet publisher check`** checks a publisher against the contract without a ledger
  or a node. With `--publish` it also creates, updates and withdraws a change at the
  target, and `--form` checks one form of delivery. It replaces `TEUET_TEST_PUBLISHER`.
- **Take one vendor out of use.** `"reserve": 100` on a runtime in `node.json` gives it
  no work and never calls it. A lower value brings it back, both without a restart.
- **Refused by a platform.** When a model platform stops a run for safety reasons, the
  item goes to another vendor once instead of back to the same one. If that vendor
  refuses too, or none is left, the owner is asked.
- Efficiency reports how many reviewed confirmations were judged wrong, with a 95%
  interval and the review and dismissal counts.

### Changed

- **The publisher contract is stable at `1.0`.** It is no longer experimental and keeps
  its marker until the next breaking change. See Breaking for what differs from v0.2.0.
- One merge per repository runs at a time, so a merge is no longer tested again because
  another one landed first. A stale base does not count as a failed merge. The unused code
  for merging several items together is gone.
- Verifier runs have their own slots. The load of a node is `concurrency` plus
  `verifier_concurrency`.
- A changed `repo_roots` applies without a restart, and the node reports its
  repositories to the server.
- Delivered files may contain links, addresses and paths. Only real secrets refuse them,
  and the refusal names every place. Before files are published, the reviewer has to
  judge each address, internal host name and local path in them.
- The item page, the board and `teuet dossier show` say how an item ended: landed,
  published with its version, done after review, or done.
- The `awaiting approve/reject` line of `teuet now` names only the items that need a
  decision of a person, and `teuet dossier show` says when a delivery came from outside.
- One review of a random sample runs at a time.
- When a person says that an unknown publication landed, the node still compares it first.

### Fixed

- **An item with `--wall-cap` was never worked on**, also in v0.1.0 and v0.2.0. The node
  could not read a lease that carries a duration, and dropped it without a word. It can
  now, and an answer it cannot read shows in its log and as an alert. A refused request
  names the field and what was expected.
- A person's approval confirms an item that delivers files and has no check, unless the
  item is irreversible.
- A delivered item without a required check says that it waits for a person's
  approval, and `teuet now` lists it there.
- An item with a token or wall cap of zero or less is refused at creation instead of
  waiting for ever.
- The inbox no longer reports an L3 as absent for two hours when none was ever seen
  and nothing has waited that long.
- Commits that teuet landed itself no longer count as unclaimed work or against
  `linkage_rate`.
- A worker that restores approved files after somebody changed them outside is no longer
  refused, and a node that gets a result refused ends the run at once with the reason.
- `teuet repo bind` no longer moves another open item to main, and a merge commit that
  lands outside is no longer published a second time.
- After an upgrade the old node process no longer overwrites the quota that the new one
  reports.
- Open questions of an item are withdrawn when it is confirmed, as they were when it was
  cancelled. The first maintenance sweep clears the old ones.
- The web page says when a review waits for another vendor, as the command line does.
- One runtime without quota or login no longer blocks other changes to `node.json`.
- A failing check counts as a regression only when the same test fails twice.
- A change whose conflict a person resolved in a merge commit is no longer reviewed again
  when it lands unchanged on a target that moved.
- `teuet publisher check --publish` withdraws every change the publisher named and lists each
  one that stays open.
- Rework finds the current target commit in a resumed worktree, and a replacement run
  keeps the brief of the run it replaces.
- A repeated merge conflict asks the owner instead of leaving the item without a next step.
- `teuet node service install` restarts a running service and keeps `--home`.
- A node sends its first heartbeat before it qualifies its runtimes.
- The web UI no longer shows the server as unreachable before the first health check.
- Tables in a rendered report keep words and inline code whole and scroll in their own box.
- A node joined with `--runtime name=command` gets a pool for it, and join, `teuet node doctor` and the item say when no model is named.
- Content that was changed outside and reviewed is no longer reviewed again when it lands before the node's next heartbeat.
- A pool ID that belongs to another node is refused by name, with what to change.
- The guides say how a node gets a capability and how an adapter sees the repository of a worker run.

### Breaking

- **The weight of an item is gone.** `--weight`, `weight` in an item draft and the check
  kind `spot_check` are refused, and items no longer carry `weight` in JSON output. An
  open light item now needs a review.
- **Confirmation by a daily sample is gone.** `confirmed_by_basis` no longer lists `spot_check`,
  and the policy threshold `spot_check_rate` is ignored in older packs, which still load.
  The sampling of relayed verdicts is unchanged.
- **`repo add --publish-to` is now `--target`**, and the repository field `targets`
  replaces `publish_to`.
- **Publishers.** A publisher prints its handshake before it reads the request and lists
  the `deliveries` it takes, `commit` or `files`. `publish` carries one `delivery` object,
  and `committed` requires `result_ref`. A publisher written for v0.2.0 is refused.
- **`repo_roots` in `node.json` replaces the list from `--repo` at registration**, and the
  server refuses the report of an older node.
- **Items without a repository deliver a bundle.** L0 no longer guesses a repository when
  several are registered: an item has to name one or pass `--no-repo`. A single registered
  checkout stays the default. The artifact type `bundle` replaces `deploy_receipt`.
- `teuet repo bind` refuses a branch that is bound to another open item. Name the branch in
  the repo target instead.
- **Migrations `0012` and `0013`** run at startup and cannot be undone. An older binary
  refuses the migrated ledger.

### Upgrade from v0.2.0

The commands are in [SETUP](docs/SETUP.md#upgrade-from-v020).

1. Back up the ledger: `teuet ledger backup --to <dir>`, or `pg_dump` for Postgres.
2. Remove `weight` and `spot_check` from your own scripts and item drafts. Use the check
   kind `human` where a person decides.
3. List every repository a node serves in `repo_roots` of its `node.json`.
4. Replace the server and every command line together. An older command line on
   another machine sends `weight` with each new item and is refused.
5. Upgrade the nodes right after the server. Until then an older node serves nothing new.
6. Upgrade your publishers and run `teuet publisher check` on them. An existing
   `publish_to` became the target of `refs/heads/main`. For each other branch items are
   bound to, set the whole list again, main included: `--target` replaces it.
7. Set `concurrency` again if you had lowered it to leave room for verifier runs.

### Known limits

- The macOS packages are built and their format is checked, but nobody has run them on a Mac yet. Reports are welcome.

## [0.2.0] - 2026-12-23

### Added

- **External publishing (experimental).** `teuet repo add --publish-to <publisher>=<target>`
  sends reviewed deliveries to an external `teuet-publisher-<name>` plugin
  instead of merging locally. L0 tracks external submission state and confirms
  the item once the observed external commit matches the delivered tree.
- **Delegated acceptance grants.** Grant scope `acceptance` (with optional
  `except <name>,...`) lets a supervising L3 satisfy required human and
  `spot_check` checks and answer rework-cap or post-merge regression Asks. Any
  existing grant already stored with scope `acceptance` becomes active with this
  release.
- **Live `node.json` reload and node self-upgrade.** Nodes reload `node.json` on
  every heartbeat, logging applied changes and refusing settings that require a
  restart. After an upgrade, a node starts the new process before draining the
  old one.
- **Hosted L3 supervisor lifecycle.** Hosted L3 sessions resume after host
  restarts, compact context before rotating, support custom wake commands, fence
  planner writes across switches while preserving journal input, stop with
  backoff on lease loss, and report setup faults.
- **Per-item routing, capability, dependency, and tier steers.** Goal and
  routing steers can set or clear minimum model tiers, replace dependencies,
  require runtime capabilities, and exclude specific runtimes or models across
  worker, coordinator, and proposer runs.
- **Live quota visibility and per-runtime reserves.** Nodes report live quota
  (including Codex app-server readings) and honor per-runtime quota reserves.
  Exhausted pools are blocked, queued runs wait across short quota resets, and
  qualification quota exhaustion is surfaced directly.
- **Per-package scoped Go test judging.** The built-in scoped Go test check
  compares failing packages against the merge base so delivery regressions are
  separated from pre-existing base failures, opening a `base_broken` alert for
  broken base packages.
- **Richer operator visibility.** `teuet efficiency` adds `model_use`, Agy
  cached tokens, and worker first-pass rates by complexity; Goals shows KR
  owners and delivery estimates; the web UI links live run transcripts; urgent
  Asks push immediately on open; and `teuet l3 wait` serializes cursors.

### Changed

- **Unified dispatch ordering and pool selection.** Dispatch orders queued runs
  with one priority key that ranks continuing work, coordinator runs, and
  item-scoped audits ahead of new items, and chooses the pool when a node pulls
  work (with separate worker and merge polls). Tier floors and escalation are
  scoped by role, and resumed sessions stay on their original runtime.
- **Unmarked contract: MCP tools.** L0 now scopes MCP tools per credential via
  `GET /api/v1/views/mcp-tools`, removes `ask` from node tools (nodes can no
  longer open Asks), adds `attention` to operator tools, and returns JSON-RPC
  error `-32001` (`permission denied`) for disallowed or unknown tools.
- **Unmarked contract: event payloads and SSE streams.** `GET /api/v1/events/stream`
  caps concurrent streams per credential (default 4, configurable via
  `--sse-limit`, returning HTTP `429` with `Retry-After: 1`) and closes active
  streams when their token is revoked. External publication adds the
  `side_effect.submitted` event kind.
- **Unmarked contract: verifier scripts.** Probe result reuse now caches only
  passing results, and the built-in scoped Go test check never reuses cached
  results because it re-runs failing packages against the base commit.
- **Pool reconciliation and instruction-drift tracking.** Nodes reconcile
  configured models and credential pools against owner-approved declarations and
  score-derived tiers, reviewer independence compares pool vendor instead of
  runtime name, and evolution tracks adapter instruction-surface drift against
  pinned arms.
- **Hold evaluation, goal edits, and rework accounting.** Items leaving a hold
  are settled through one evaluation path, rework limits count per goal
  revision, and goal steers release merge-stop holds and allow human edits
  alongside a hosted supervisor or portal decisions. Publication approval binds
  to the reviewed delivery, and approvals state why an item remains open.
- **Runtime progress streaming and silent-run recovery.** Runtime adapters
  separate live `progress` events from final `output` and honor local retry
  clocks. Nodes end silent worker runs and continue in a fresh session while
  distinguishing build output and provider waits from stalls.

### Fixed

- **Rework delivery replay and resumed-run commits.** Rework replays unmerged
  deliveries onto a fresh worktree and carries rejection findings forward, while
  resumed runs deliver an existing commit when `HEAD` differs from base. Goal
  changes clear stale approaches, and no-commit exits report their reason to the
  coordinator.
- **Review recovery and citation parsing.** Inconclusive or missing-disposition
  review runs retry once before escalating, repeated matching review
  dispositions are accepted, `#L` line anchors in review citations are
  recognized, and approving a review reopens it when required.
- **Post-merge verification and hold cleanup.** Failed post-merge checks can
  re-run against the head of `main`, rework-cap Asks withdraw when an item
  resumes or finishes, external waits no longer obscure decision holds, and
  L3-created items resolve ownership to the human token owner.
- **Pool probing, duplicate-node grace, and run cleanup.** Periodic pool probes
  run in short-lived adapters, returning pools stay held until probed, and
  `node_duplicate` alerts require a five-minute overlap. Ended runs stop their
  runtimes and remove read-only temp trees cleanly, and Claude context recovery
  after compaction is recognized.
- **Web UI accuracy, performance, and proxy safety.** Cold first-screen loads
  are faster, Fleet costs and retry countdowns render accurately, inbox causes
  and steer conflicts are clearer, and linked Ask items focus in Now. The entry
  document sends `Cache-Control: no-transform` to prevent proxy rewrites.

### Breaking

- **Node settings live only in `node.json`.** The old setting flags on `node run`
  and `node doctor`, their own `--server` and `--token-file`,
  `TEUET_NODE_TOKEN`, and `runtimes` and `repo_roots` in `remote.json` are
  refused or ignored; `--host-l3` takes no value and reads `host_l3` from
  `node.json`, and its service is named `teuet-node-l3`. Move node settings and
  `host_l3` into `node.json`, pass `--server` and `--token-file` as global
  flags if needed, and reinstall any hosted-L3 service (see
  [docs/SETUP.md](docs/SETUP.md#move-old-flags-to-nodejson)).
- **Exact plugin handshake versions.** Runtime, notifier, and publisher
  handshakes now require `contract_version` to be exactly `"1.0"` rather than
  any `1.x` version. Update any custom adapter or notifier that sends a
  handshake to emit `"contract_version":"1.0"`.
- **Versioned HTTP views require `contract_version: 4`.** The Go HTTP client
  rejects versioned view responses whose `contract_version` is not `4`. Upgrade
  CLI binaries and custom Go HTTP clients together with the server.
- **Removed per-run cost cap.** Runs no longer carry `cost_cap_usd`, runtime
  `start` requests omit it, the Claude adapter drops `--max-budget-usd` and
  `provider_cost_cap`, and receipts with error class `cost_cap` are rejected
  (token and wall-time limits and cost reporting are unchanged). Remove
  `cost_cap_usd`, `provider_cost_cap`, and `cost_cap` handling from custom
  runtime adapters.
- **One-way ledger migrations at startup.** Startup automatically applies
  migrations `0004` through `0011` (SQLite and Postgres) and rejects
  pre-baseline legacy migration histories; older binaries such as v0.1.0 refuse
  to open a migrated ledger. Back up the ledger (`teuet ledger backup --to <dir>`
  for SQLite or `pg_dump` for Postgres) before upgrading if you may need to roll
  back.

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

[Unreleased]: https://github.com/teuet/teuet/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/teuet/teuet/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/teuet/teuet/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/teuet/teuet/releases/tag/v0.1.0
