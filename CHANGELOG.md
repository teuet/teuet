# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

- An item that declares `scoped-go-test` beside other checks gets its affected Go packages tested on the merged code too, before a merge onto a newer main; and a pass of that check is reused on the same node for the same Git tree when it tested every package that is due now.
- When the command of a check, a worker, a reviewer, a merge or a publisher returns, and when a run ends, everything it started ends too, also in a process group of its own, and a node that was killed does so at its next start. On systems other than Linux only the process group ends. Programs that somebody else runs in a worktree are no longer stopped.
- **Breaking: you are asked only where you have to choose.** What had "acknowledge" as its only answer is now an alert that goes away with its cause: a sign-in, a session that waits on a prompt, the configuration or upgrade of a node, a stopped merge, and an external change that nobody wants any more. An item with a stopped merge waits for its supervisor until the goal changes; acknowledging no longer hides that. `teuet ask open` refuses a question with "acknowledge" as its only option, and `POST /node/report-login-challenge` returns an alert. Questions that are still open can be answered as before.
- A runtime added to a running node gets work only once the node can run it. Until then runs of an item that names it were started and cancelled over and over, and `teuet show` listed them, one without runtime and machine.
- A finding about a closed item reopens it only when it names a fault of the product; a wish for one more check, a report or a record is noted on the item. A merge is held after a fault only when both items changed the same code, not the change log or documents, and goes on by itself once the item with the fault is closed again or its own required checks have passed on the merged tree. Update the server and the nodes, in any order; until its node is updated, a held merge waits for the item or a person.
- The brief of a coordinator and of the next worker says what failed in a failed check: the failed tests with their messages, or the end of the output, and the commit. Nodes that are not upgraded yet leave out the commit.
- **Breaking: features that nobody used are gone.** No stored row is dropped.
  - The dead-man watcher: `teuet deadman`, `deadman_notifier`, `teuet join --bind-im`, `POST /deadman/digests` and `POST /deadman/alert`. Before you update the server, delete `deadman_notifier` from every `node.json` and upgrade the node, or only restart it where an entry below asks for the server first: an older node that still runs with it takes the missing answer for an outage and pages, and an upgraded one does not start and says why. The daily digest stays.
  - `teuet snapshot export`, its button in the web page and `GET /api/v1/snapshot`. The read-only demo stays.
  - Aliases: `teuet alias set`, `POST /api/v1/aliases` and `alias` in the views. Handles and former handles stay.
  - The emergency flag: `teuet objective emergency`, `--emergency` and `POST /api/v1/objectives/{id}/emergency`. Use `teuet objective priority`; an objective that was marked goes by its priority.
  - The alerts `zombie` and `delivered_unconfirmed`, and the row `delivered_unconfirmed` of `teuet calibrate`. Those still open resolve by themselves, and items are parked as before.
  - The cold-start gate of audit lenses: `teuet eval cold-start`, `POST /api/v1/audit/cold-start` and `cold_start_eval`. An active audit lens now reaches the auditor at once. `teuet eval add` stays for `teuet proposal replay`.
- **Breaking: each member has exactly one supervisor, and it goes by the ID of the member.** `--headless-l3` of `teuet join`, `teuet member set` and `teuet token mint`, `--l3` of `teuet join`, `l3_principal_id` and `headless_l3` in the API and `active_l3_count` in the team view are gone. `teuet token mint --kind l3` needs no `--principal` and refuses one other than the member, and `teuet grant add --grantee` takes the member. Texts name a supervisor as `alice (supervisor)`. A supervisor that has joined goes on with its token, its items and its grants. **A token that was minted or joined with `--headless-l3` now has all rights of the supervisor**: revoke it with `teuet token revoke` if you do not want that. A token revoked during `teuet l3 wait` gets no answer from it. Update the server and the command line together before the next `teuet join` or `teuet member set`.
- **Breaking: what waits for you is the same list in every view.** `teuet status`, Work, Activity > Decisions, the brief of a supervisor and what wakes one now show the same lines for a member, with alerts, conflicts, stopped items and questions the supervisor has; an item that needs somebody else stands under "waiting" with their name. The Inbox page is gone, views have `contract_version: 6`, `items` and the item fields of the attention view, `supervisor_asks` of the status view and `escalations`, `open_asks` and `open_findings` of the brief gave way to status lines, and `GET /api/v1/asks/{id}` is new. Update server, nodes and clients together.
- **Breaking: teuet no longer collects commits made outside it for somebody to claim.** `teuet claim`, `teuet unclaimed`, `POST /api/v1/unclaimed/{id}/claim`, `unclaimed` in the status view, the `unclaimed.*` events, the `unclaimed_ttl` row of `teuet calibrate` and the metrics `backfill_rate` and `expired_unclaimed_rate` are gone. Start work from an item with `teuet do`; for commits by hand, give the item its branch first with `teuet repo bind`. Repositories are scanned as before, `linkage_rate` stays, and existing rows stay in the ledger.
- **Breaking: `GET /api/v1/views/mine` is gone.** No command, page or client read it; `GET /api/v1/views/attention` says what waits for you, and `GET /api/v1/views/board` shows every item.
- Nothing a run writes to a temporary directory stays on the machine: each run gets its own below the node's `TMPDIR` (no longer in `XDG_RUNTIME_DIR`), and the node removes it when the run ends, or at its next start after it was killed. Directories that earlier versions left are not touched.
- A repair by the reviewer lands inside the author's last commit, with a `Co-Authored-By` trailer for the model that made it, and no longer as a commit of its own.
- A returned worker and a second review go on in their last session when runtime and model are the same, it holds at most 200,000 tokens and stopped less than an hour ago; otherwise a new one starts. Update the server before the nodes: an older server refuses the new `context_tokens` field.
- `teuet status` says how many repairs by the reviewer and continued sessions of the last 24 hours failed, and `teuet show` names the cause at the run. Update the server before the nodes: an older server refuses the new `Shortcuts` field.
- **The suite after merges runs for each repository and branch.** Merges are counted for each, also across a restart of L0, and a red run names the repository and the merges since its last green one; `base_broken` also covers items that change several repositories, which now merge only after a verifier run even without a command check, and an alert reaches every owner concerned, or everybody when it has none. Update the server before the nodes: a new node does not guess the repository of an older server's run, an older node fails a verifier run without a check, and an older server refuses the new `repo_packages_broken_on_base` field.
- **L0 has one mode, and nothing is made for one repository.** Before a merge onto a newer main, a delivery is tested with the item's required command checks; without one a Go module is still tested with `go test`, and for any other repository `teuet show` says at the merge that nothing was tested; a merge no longer renumbers migration files, and verifier and merge runs no longer count as routing observations. Update nodes and server together: an older node skips the new test.
- `teuet defect report` on a closed item accepts the supervisor of its owner, and refuses the supervisor of anybody else.
- A worker runs by name only the tests of its own change and leaves whole packages to the required checks. A space whose worker or reviewer instruction was never edited gets the new text with the server update.
- A review no longer sends work back for the worker's report or for a wish about process or length: such a finding is recorded and does not block. A space whose reviewer instruction was never edited gets the new text with the server update.
- The host of a supervisor waits for its news itself and wakes the session once it is idle, with everything that came in one message; the session no longer runs `teuet l3 wait`, which stays for one that nobody hosts and no longer returns when an alert that stands already only changes its count. Update the server before the hosts: the first wait starts at the new `cursor` of the brief.
- The message that wakes a hosted supervisor states each thing once, and names an open decision only when it is new or has changed; the others are counted in one line. `teuet l3 wait` counts them too and lists them under `open` with `--json`. Update the server before the hosts.
- A hosted supervisor is no longer woken for a word it closed or a question that was answered while it was busy: its host asks the server right before it sends the news, keeps what else happened to the item and the audit findings still open, and sends everything as it is when the server does not answer. `teuet l3 wait --json` names the items with other news in `events`. Update the server before the hosts.
- **Breaking: the ledger is always SQLite.** Postgres support is gone, with `--pg`, `--pg-replica`, `TEUET_PG`, `TEUET_PG_REPLICA`, leader election and read replicas. The last version with Postgres is 0.4.0. Nothing changes for a SQLite ledger.
- **Breaking:** artifacts live only in the `cas` directory of the L0 server, and nodes on other machines reach them at its HTTP address (`--cas-url`). The S3 store, the `--s3-*` options of `teuet serve` and its use of `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` are gone; an existing local directory needs no change.
### Fixed

- The alert about an item that is delivered again and again counts only deliveries after a failed check or a rejection, no longer those after a merge conflict, a moved base, an interruption or a reopening, and says how often each reason sent the item back.
- The ledger grows more slowly: an audit event holds only the attempts that are new or have changed, only the title of a retitled item, and the hash instead of the text of an auditor's, coordinator's or proposer's brief; renewing a hosted supervisor's lease writes no event. Existing events stay as they are and are still read.
- A delivery that removes a whole Go package is no longer sent back because the scoped check names that package; one that still imports it is tested and fails.
- **`continue` on a question about review comments always brings one rework.** The author reads the reviewer's reason for each comment asked about and the reason given with the answer; an answer that can no longer be carried out is refused and says why, and a resumed author no longer gets the text of the comments.
- The host of a supervisor runs its own program and not the `teuet` on the PATH, also on macOS after the file was replaced or removed, starts the session also when its brief cannot be rendered, and `teuet l3 status` and `teuet status` say why a session is not up or has no brief. Update the server before the nodes: an older server refuses the new `problem` field.
- An item that others were folded into no longer shows what their workers reported as its own change; their reports stay in the list of attempts.
- With `isolate_user_config`, a Codex session can be resumed: a repair, a follow-up question or a returned worker continues where it stopped.
- **A correction after a merge conflict names the files that conflict.** It lists what Git reported, and the declared files only when Git reported none, and then says so. Update the server before the nodes: an older server refuses the new `ConflictPaths` field.
### Fixed

- **An internal server error can be explained.** Each call that ends with status 500 leaves one line in the server's log with method, route pattern and redacted cause.
- A hosted supervisor is woken once after every compaction, whoever started it, and `context_remind_tokens` in `host_l3` reminds it to compact at a number of tokens.
### Fixed

- The Review stage shows the decision on the current delivery and why a small one needs a review, folded attempts no longer pose as the item's own, a runtime gets no model run before its first check passes, readings of one account reach L0 in order, and a defect again holds deployments and other effects of related work.
### Changed

- `teuet l3 wait` returns news that only informs together, 60 seconds after the first, and at once when an item is refused a second time; awaited items no longer wake it when delivered but once only a person is left to decide, which is also when an item now shows as waiting for a person, nor do a supervisor's own changes as "Upstream changed".
### Changed

- **A worker starts with less context.** Each block of its brief has its own limit, and a cut names the command that shows the rest; the last rejection, the newest answer and what was said after the goal always stay. With `isolate_user_config`, Claude runs no longer load the connectors of the owner's account.
### Added

- **What the supervisor spent on an item.** `teuet show` sets a hosted supervisor's tokens beside those of the workers, `teuet status` notes an item where they pass 30 percent, and one alert per item says so. Tokens without a ground stay "not assigned" in `teuet efficiency`.
### Fixed

- The guidance every supervisor gets asks for a human check only when the owner asked to judge the item, no longer for every document or visual.

### Fixed

- A new goal voids what L2 was woken for about the old one: its late answer no longer uses up a rework of the new goal or replaces the approach of its worker.
- A delivery sent back by the merge or from outside gets the correction as its approach; the brief no longer repeats the settled findings of the round before.

## [0.4.0] - 2026-12-24

### Added

- **One command starts work.** `teuet do "<goal>"` in a checkout finds or creates the project space, creates the item and follows it through review and merge. It uses a background service when there is one and this machine otherwise. `--detach` returns at once, `--continue [ITEM]` follows an item again, and `--check 'COMMAND'` takes a plain command. Without `--kr` an item goes to **Unfiled** and can be filed later with `teuet dossier move`.
- **`teuet status` and `teuet show` say where work stands.** `teuet status` lists what needs you, what stopped, runs or waits, and the quota, with title, short ID, reason, age, next step and command for each item. A stop names the failed tests, the review finding or what the worker said last. `--all` shows every line and `--since` only what changed. `teuet show <item>` explains one item, and Work and `teuet l3 wait` show the same lines.
- **Who works on what.** `teuet status --people` and the People view on the Work page show for each member what runs, whom they wait for and who waits for them, the next due date, a place on the critical path, and "at risk" when an item is past its date or depends on an unreleased item with a later date or one past its own.
- **Reopen a closed item.** `teuet reopen <item> --reason "..." --evidence <ref>` starts a new goal revision with the same goal and checks, and `--close` closes the item again unchanged when the result was right. Items that depend on it are told and stay released; publications, deployments and operations outside need a new authorization. L0 reopens by itself when a blind sample finds an error that is still on the target, or when a required check fails twice after the merge. Items, key results, `teuet goals` and `teuet efficiency` count reopenings.
- **Check closed items again.** `teuet kr edit <kr> --recheck <percent>|none` has that share of the closing items of a key result judged once more, before new work starts. An item judged wrong is reopened once by L0 and then left to the supervisor. `teuet goals`, Work and the supervisor brief split closed items into checked right, judged wrong, not checked yet and cannot be checked, and `teuet efficiency` lists the tokens as `recheck`.
- **Design before code.** `--design-first` on `teuet do --detach` or on a goal steer, or a worker that ends its first run with `Design-Review: request`, gets one review of a short design, by another vendor when there is one. The worker then goes on in the same session with the findings, and the code review sees the design. The supervisor is asked when the goal itself is wrong. The design run counts neither as an attempt nor in the first-pass rate.
- **Items belong to their owner.** Only the owner, their own supervisor, L2 and the rules of L0 change an item; anybody else is refused with the owner's name and `teuet ask request`. A remark of others (`teuet say`) stays on the item, reaches no brief or worker, and notifies the owner's supervisor, or the owner when there is none. `teuet dossier transfer <item> --to <member> --reason "..."` gives an item to somebody else with its runs, evidence and open questions.
- **Ask another member for work.** `teuet ask request --to <member> --goal "..."`, with `--for <item>` to hold your own item meanwhile, or `--back <item> --reason "..."` for a gap in something that landed. The other side accepts under a key result, which creates the item and the dependency together and shows you every change to goal and checks, or refuses with a reason. The supervisor of the addressee is asked first, one request can be open for each item and member, and a timeout reminds you and accepts nothing.
- **Order work.** `teuet order` holds the start of an item, or only its merge, until others have landed. `teuet limit` caps the runs of a key result, a runtime or a machine (`node/<ID>`), and `teuet first` puts an item first in its rank. A waiting item names what holds it. `POST /api/v1/dossiers/{id}/dependencies` also takes `at_merge`, `reason` and `pin`.
- **Change the runtime, model or tier of an item** with `teuet route`, without using up a correction. A running round finishes first; `--now` ends it. A changed goal also lets the running worker finish and go on with the new goal.
- **A used-up token or time cap stops only runs with a model.** A reviewed delivery still runs its command checks, merges and publishes, and the owner changes a cap with `teuet route <item> --tokens-cap <n>|none --wall-cap <time>|none`.
- **A shared Git branch as target.** `teuet repo add --path . --target "main:git=<URL>#<branch>"` lets several machines work on one line: every node fetches before work, tests on the newest tip, pushes by fast-forward only with its user's own Git configuration, and checks again after the merge. L0 stores no credentials. When the answer to a push is lost, any node looks whether the commit arrived; a refused push goes to the supervisor and is not repeated. A repository on several nodes without a target gives one warning until a target or `main:local` is set.
- **What holds now.** `teuet known` (`add`, `remove`, `history`) keeps the decisions, limits and known traps of a space on one page of at most 3 KB. Every worker, reviewer, coordinator and supervisor gets it when a round starts, the run records which version it saw, and Work and Activity show it. An entry in a person's name needs that person's verified message.
- **Corrections become rules.** `teuet rule add "<text>" --for worker|reviewer|coordinator|supervisor` holds for every new item and supervisor at once. A supervisor adds one with the person's words (`--from`, `--quote`, `--source-msg-id`); the person needs no quote. Only that person removes their rule, each reader has at most 15, and the Evolution page has a veto for each.
- **A repeated correction leads to more than words.** `teuet rule again` records that a rule had to be said again and whether the brief carried it. When the rule did not reach the item, L0 proposes more readers or tags. When it was not followed twice, a proposer looks for a check, then routing, a hint or other words. The supervisor approves with `teuet proposal approve` what only makes work stricter; everything else about a person's rule waits for that person. An approved check is required in every new item with its tags. Two wordings of a rule are compared by how often each is not followed, and `teuet rules` shows the repetitions before and since the last change.
- **Rules that a model proposes have to prove themselves.** A proposed rule, anti-pattern or lens reaches half of the new items for up to seven days, two at a time. L0 compares acceptance of the first delivery, tokens for each closed item and problems after the merge, 24 hours after each item was created. It proposes to keep what is clearly better, stops what is clearly worse and tells the supervisor, and proposes to remove what shows no difference, with the size of the difference it could have seen. A replacement keeps its readers. A rule for reviewers is first judged by a reviewer of another vendor, unless a person decides before; `teuet rules` says why one waits. `teuet rules`, `teuet rule keep|drop|rollback`, the daily digest and the Evolution view show and settle comparisons. Items keep the rules they started with, also through a rollback.
- **Goals with owners, dates and values.** Objectives and key results take `--owner` and `--due`, key results also `--target` and `--current`, and items `--due`. An item without its own date has the date of its key result. Work shows all of it with the due status and where a date comes from.
- **Supervisors keep the goals of their person.** With `--on-behalf-of`, `--source-msg-id` and `--quote`, checked by `--verify-message`, a supervisor adds and edits objectives and key results. Emergency objectives stay with people, and the current value of a key result needs no quote. Activity lists each change with its quote, and the person takes it back there or with `teuet okr revert`.
- **L0 and L2 settle routine events.** When a worker stops, L0 checks its commit or resumes its session; a silent dead run and a first merge conflict are queued again. L2 is woken only when that is not enough. It can add a line to a running worker, restart it, change runtime, tier, order or the limit of the key result, and close the question about a check that failed after the merge once that check passes on main. L0 refuses what would undo a decision of a person or the supervisor. The activity lists each step of L0 as `rule.applied`, `teuet show` lists the last actions with their reasons, and `teuet l2 off|on` switches L2 for an item, key result or objective.
- **Supervisors wake for decisions only.** `teuet l3 wait` returns at once for what L2 passes on, stopped items, results named with `teuet await <item>`, key results whose items are all closed, words of a person, transfers, pressing alerts and questions, and everything where L2 is off or `--dossier` is given. The rest arrives as one summary of at most 40 lines, with the next wake or after 30 minutes. `teuet efficiency` counts order, runtime, restart and replay actions by supervisor, L2 and rules.
- **Agents know the story of an item.** A worker gets the earlier rounds with their results, rejections, failed checks and questions, and what the items before it delivered, concluded and decided, with those files at hand. A reviewer gets the earlier objections to the present goal, without the author's closing words. Both blocks are limited in size and redacted. `teuet say <item> --decision` records a decision, `--replaces` replaces one, and `teuet decisions` lists them.
- **Words to a supervisor are kept.** `teuet say --to <member> "..."` needs no item. Every brief of that supervisor lists the words until `teuet say --close <handle> "..."` says where they went, also after a compaction or a restart, and a journal cannot be ready while one is neither closed nor named in it.
- **Find what earlier items concluded** about a file, symbol or word with `teuet recall`. Workers get the matches for the files of their item.
- **Alerts for wasted tokens.** L0 checks every hour for a high share of repeated rounds, closed items far above the usual size and workers that read very much before their first change, and opens one alert for each cause. The daily digest begins with your tokens for each closed item and the share of repeated rounds.
- **Where tokens and time go.** Efficiency splits tokens by stage and kind, includes hosted supervisors, shows the share of further rounds by cause (`first`, `rejected`, `conflict`, `failed_check`, `goal_changed`, `interrupted`) and, for the ten most expensive runs, the tokens before and after the first change to a file. It shows waiting and working time for each stage, and the slowest checks and `go test` packages.
- **Comments on open changes.** A publisher that announces `comments` reports them; teuet reviews them together and sends what it adopts as one correction to the same change.
- **Your own comments are not declined.** A publisher can name the `member` who wrote a comment. The reviewer adopts a comment of the item's owner, finds it resolved or asks the owner.
- **Notifier and message check.** A notifier request can name the `recipient`, and a message check can refuse with `mismatch` or `unsupported`. Both contracts keep their versions.

### Changed

- **Joining is one step.** `teuet join` asks for the invitation link, sets up the agent CLIs, protects the checkout and installs a background service for the profile. Commands find the ledger by the checkout they run in, and `teuet home` lists the project spaces.
- **Facts decide what sends work back.** A reviewer states for each finding who meets it (`reach`), what it does (`effect`), how many lines a repair needs, where it is and how it happens, and gives no grade. L0 decides: only an ordinary problem that misses the goal, fails, or harms data or security blocks. Every other finding stays on the item as a note. After a rejection the next review looks only at what blocked and what changed since. `teuet show` and the item page show each finding and whether it blocked.
- **A reviewer repairs small problems itself.** When what blocks needs at most 50 changed lines outside tests, the reviewer adds one commit in the same session. The required checks run on it and it lands without another review. A failing check, a larger commit or a wrong behaviour without a test sends the findings to the author. The item names what the reviewer wrote and says that no second vendor has seen it.
- **A small item is reviewed by default.** The review of a complexity-`S` delivery of at most 200 changed lines is skipped only when a required `fail_on_base` check failed before the change and passes with it. L0 records the reason.
- **Audit findings no longer expire.** The next review of an open item says for each finding whether it still holds. L2 decides those of closed items in batches, and the supervisor gets one line with the number left to them. P0 findings go to the supervisor at once as before. `teuet finding act --schedule-rework` also reopens a closed item. Audit precision counts decided findings only.
- **Dependent items start earlier**, as soon as the local merge before them has landed, without waiting for the checks after the merge. They are told when such a check fails. Items that a person accepts, incomplete publications over several repositories and external publications still release them at closing.
- **Less repeated work after a rebase.** A delivery whose patch did not change apart from line positions and migration numbers keeps its approval and is tested once, on the merged result. A merge conflict goes back to the worker up to the general rework limit instead of stopping at the second one.
- **A further round starts where the last one ended**, in the same worktree. It keeps the session after an interruption, a failed check or a merge conflict, and starts a new one with a transfer note otherwise. After two environment failures in a row or a landed delivery it gets a fresh worktree.
- **Agents and machines are given out in item order** over the whole fleet, no longer by which node asks first. Fleet and `teuet status` show how many runs a machine takes and why.
- **`concurrency` in `node.json` is optional.** Without it a node starts model runs while quota and memory allow. Builds and tests share the processor cores, at least two for each run, at a lower priority than the heartbeat. A changed limit applies at the next heartbeat, a new runtime takes work as soon as it has qualified, and `teuet node run --once` says why no run may start.
- **A draining node waits up to 75 minutes** for its runs instead of 20. The service allows 80 minutes for a stop, and on systemd it signals only the node, so the agent CLIs keep running. See [DEPLOY](docs/DEPLOY.md#restart-a-node-service).
- **Learned routing only records** until a person runs `teuet autonomy set --learned-routing on`, also in a ledger that had already published a learned version. `teuet node doctor` and the Evolution view say so.
- **The limit on corrections** (two in 30 minutes for each author and item) counts only those that end a running round or take back an approved delivery. The refusal says when the next one is accepted and names `teuet say`. The question to consolidate corrections is gone.
- L2 wakes at most twice for the same kind of event and eight times for a goal revision.
- Operational questions go to the supervisor first, and the owner sees why one reaches them.
- A run counts only its own tokens and cost in a continued session. Adapters declare `usage_scope`, and an unknown earlier total is shown as unavailable. Runs already recorded stay as they are.
- Wall-time limits count working time only, not the time in the queue.
- Rules that a person adds or repeats count as active corrections, and the metric definition is now version 3.
- A proposer run starts only for evidence that no earlier run for the same cause has seen, and its brief shows what those runs concluded.
- Without a `--notifier` command teuet creates no digests and no push-only notifications. `teuet node doctor` says that questions and reports are then seen only on the web page and by the supervisor.
- The [supervisor guide](docs/L3.md) walks through a fresh hosted setup, four kinds of work and a wake.

### Fixed

- `teuet l3 wait` whose time runs out while L0 reads the ledger ends without news, no longer with "internal server error".
- **Security: protected branches stay guarded when Git sets `core.hooksPath`**, globally or by a tool such as husky, in every worktree. teuet puts its own directory in front, calls your hooks from there, and restores the protection when a tool resets the path. On 0.3.0 and earlier such a checkout could be unprotected without a word. If you set `core.hooksPath` by hand as the 0.3.0 release page says, follow step 6 of the upgrade.
- A `teuet do`, `teuet watch` or `teuet node run` that stops no longer cuts the work of others, and a merge that was never allowed to publish runs again without a question.
- When a change landed outside but the cause that keeps it from being confirmed is on this machine, such as a missing local branch, the item and its question name the cause and the repair at once, and the node logs every failed call.
- A merge that landed while L0 was away closes by itself, instead of merging again and again.
- The migration of the run times collects the first start of all runs at once, so it stays fast on a large ledger.
- A hosted supervisor session survives an absence of L0 that is longer than its lease, such as an upgrade.
- The next worker of an item starts from the commit of a stopped round, on any machine, also when that commit was not delivered.
- What a model or tool prints is no longer taken for a failure of the runtime, and no longer closes its quota pool after a turn that succeeded.
- Checks of a cancelled or lost run stop at the next poll of the node and free their place. A branch update already under way finishes.
- A message to a worker or reviewer that it has not read is no longer passed over: L0 takes the delivery back and goes on with the message. Once the delivery lands, `teuet say` is refused and names `teuet reopen`.
- Words of the owner or their supervisor after the goal was written stand over it, for the worker and the reviewer.
- A correction of a goal keeps what it does not name: title, checks, dependencies, repositories and their paths. `teuet steer` takes `--check`, `--title`, `--depends-on` and `--repo-target` without `--goal`, `none` clears a list, and the answer lists the checks added, removed and kept by a rule.
- A named runtime is respected in the first half minute of a node: `teuet do --runtime` waits for its check, `teuet route <item> <runtime> --now` ends other runs, and `<runtime>/<model>` never reaches the account of another vendor.
- A reopened item can land the repair of its own defect.
- For 24 hours after a defect, only merges that change a file which the defective item landed ask a person, no longer every merge of its key result or repository.
- Deliveries of an item, also earlier ones, no longer count as unclaimed work or in the bypass metrics.
- The history of an item counts deliveries from external systems.
- Unknown repositories and dependencies are refused by name when an item is created or its goal changes.
- While a hosted supervisor is on duty, people are told to approve or reject on the web page.
- A delivered item that waits for approval no longer raises an idle alert.
- The item page no longer shows a stray `null` beside the link to the full goal, and the message about a change outside is translated into Chinese.

### Breaking

- **Removed commands and options:**
  - `teuet now` is `teuet status`, and `teuet now --unclaimed` is `teuet unclaimed`.
  - `teuet dossier add` is `teuet do --detach` with the same options, and the key result is optional. It always adds a required `review` check. With `--json` it prints one event for each line, and the item is the `data` of `created`.
  - `teuet dossier show` always prints JSON. The text is `teuet show`.
  - `teuet proposal canary` is gone without a direct replacement: a rule that a person adds holds at once. L0 starts the comparisons by itself, for proposed changes and for a rule that a supervisor adds for workers or coordinators with `--why`, without `--all` or a person's words. `teuet rules` shows them, and `teuet rule keep|drop` ends one.
  - `teuet join --token` is gone: paste the link at the prompt, or use `--link-file` or `--token-file`. `teuet join` now installs a service; `--no-service` leaves it out.
  - `--resolves-conflict` (`approve`, `reject`, `verdict`, `steer`) and `steer --overrides` are gone, because only the owner's side changes an item.
  - `teuet defect report --follow-up` is gone, and so is the answer `file_fix_forward` to a failed check after the merge: `teuet reopen` repairs in the same item. The event `defect.reported` no longer names a follow-up item.
  - The question `fix_forward_no_new_test` is gone: a merged item that is rejected, or gets a new goal, without a new check goes back to work. Once it is closed, use `teuet reopen`.
- **Versioned HTTP views require `contract_version: 5`.** The Go client refuses any other version.
- **Changed JSON fields:**

  | Where | Removed | Use now |
  |---|---|---|
  | runs | `started_at` | `queued_at`, `leased_at` |
  | `active-runs.json` | `started_at` | `leased_at` |
  | steps of an item | `duration_seconds` | `working_seconds`, `waiting_seconds` |
  | expensive runs | `queue_seconds` | `waiting_seconds` |
  | predictability by tier | `expected_wall_seconds`, `median_wall_ratio`, `p95_wall_ratio` | `expected_working_seconds`, `median_working_ratio`, `p95_working_ratio` |
  | board | `in_flight` | `status` |
  | members in the team view | `in_flight`, `owned_dossiers` | `people` in the board, or `teuet status --people` |
  | findings | `expires_at` | none |
  | audit health | `expired_findings` | `undecided_findings` |
  | evolution view, proposals | `active_experiments`, `layer_cooldowns`, `canary_report` | `comparisons` |
  | item, inbox, `l3 wait`, brief, team view | `conflicts`, `open_conflicts`, `dissents` | none |
  | steers | `overrides` | none |

- **Nodes and server belong together.** Heartbeats and lease requests carry `capacity`, and a 0.3.0 node gets no work from a 0.4.0 server. A review by a node without the facts above has no result and is asked for again.
- **The name of the background service now depends on the home**, so an old service has to be removed (step 2 below).

### Upgrade from v0.3.0

1. Back up the ledger: `teuet ledger backup --to <dir>`, or `pg_dump` for Postgres. The server migrates it at startup. That cannot be undone, and an older binary refuses the ledger afterwards.
   - `0014` to `0018` add owners, dates and values of goals, order and limits, token counts, reasons to wake L2 and the capacity of a node.
   - `202612232300` to `202612232345` add the cause and token details of a run, messages of L2, the version of `teuet known` a run saw, blind samples judged wrongly and check durations. They rename `started_at` of a run to `queued_at` and fill `leased_at` from the recorded events.
   - `202612240026` and `202612240054` drop the tables of steer conflicts and of experiments.
   - `202612240607` to `202612240630` add `--recheck`, allow a review without an item, and drop the expiry of findings.
   - `202612240940` and `202612241030` keep the facts of review findings and the repair of a reviewer.
2. On each node with a background service, remove it with the 0.3.0 binary once `teuet node runs` lists nothing: `teuet node service uninstall`, and with `--host-l3` for a hosted supervisor. If the binary is already replaced, on Linux: `systemctl --user disable --now teuet-node` (and `teuet-node-l3`), then delete its file in `~/.config/systemd/user`.
3. Replace the binaries of the server, all command lines and all nodes together, and start the server. An older command line cannot read the views of a new server over HTTP, and an older node gets no work.
4. Start each node: `teuet node service install` (and with `--host-l3`) writes the service with the longer stop limit and starts it. Start a node that runs from a script again. At its start the node puts the hook in the right place by itself.
5. Change your own scripts and HTTP clients as listed under Breaking.
6. Only if you set `core.hooksPath` by hand as the 0.3.0 release page says: the branches stay protected through the upgrade, but teuet takes `.git/hooks` for your own directory, so the hooks you had before stay silent. Do this once in each such checkout after step 4. **Do the commands together: until the node has restarted, the branches are not protected.**
   - With husky: `npx husky`, then restart the node.
   - With a global or shared `core.hooksPath`: `git config --unset core.hooksPath`, `git config --unset teuet.originalHooksPath`, then restart the node. It finds the global setting, puts its own directory in front and calls your hooks again. Unsetting only `core.hooksPath` is not enough.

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

[Unreleased]: https://github.com/teuet/teuet/compare/v0.4.0...HEAD
[0.4.0]: https://github.com/teuet/teuet/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/teuet/teuet/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/teuet/teuet/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/teuet/teuet/releases/tag/v0.1.0
