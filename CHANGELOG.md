# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.20.0] - 2027-01-03

### What changes for you

- **Your team's own pages can now save changes.** The portal passes `POST`, `PUT`, `PATCH` and `DELETE` under `/x/NAME/` to that page's back end, for signed-in members, with the same same-origin check as other writes.
  A request body can be up to 1 MiB. The page gets the back end's status and body, and the portal never repeats a write. See [Team pages in the portal](docs/EXTENSIONS.md#team-pages-in-the-portal).
- **A reworded commit is reviewed again.** When a rework changes only the commit message, it is now a new delivery, and reviewers check it out and read it.
  A new timestamp alone still counts as unchanged.
- **You are told when a rework changed nothing.** An unchanged delivery that is not handed in again stays out of review. You get a notice, and a worker that continues is told to change the files or the commit message.
- A worker that is stopping shows as draining at once, and reports again when its runs have ended.

### Before you upgrade

These change how an existing setup behaves.

- **The irreversibility tolerance setting is removed.** `teuet autonomy set --tolerance` and its line in `teuet autonomy show` are gone, and nothing waits for you on that ground.
  Stored policy packs with `irreversibility_tolerance` still load, and the field is ignored.
- **An approval question that was open only for the tolerance is withdrawn after the upgrade, and the action goes ahead.** To stop it, deny the question before you upgrade.
  A refusal you already gave stands. A question stays open when another rule still holds the action.
- **The irreversible-action budget stops holding an action once it has room again.** The open approval question, for example about a one-time operation, is then withdrawn and the action goes ahead without your answer.
  Deny the question if the action must not happen.
- **A back end behind a team page now receives writes.** Until now only `GET` and `HEAD` reached it. Check that each of its write routes is safe for every member to call.
- **On another computer, upgrade `teuet` before you run `teuet autonomy set` there.** The server refuses the request of a v0.19.0 command line, which still sends the removed field.

### Known limits

- Every member can still read all items.
- After an automatic worker upgrade on Linux or macOS, one finished helper process per adapter can stay listed until the service restarts.

### Upgrade from v0.19.0

Upgrade the server first, then the machines. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space).
Machines on `"upgrade_policy": "auto"` follow the server by themselves.
For the others, run `teuet node upgrade --to v0.20.0` and restart the worker service and any hosted supervisor.
A reworded commit counts as a new delivery only on a machine that runs v0.20.0.
If you come from v0.18.0 or older, read the [steps for v0.19.0](#upgrade-from-v0180) and what that release says under "Before you upgrade".

The database schema stays at SQLite v51 (`202612302300`) and Postgres 20 (`202612302300`). The read contract keeps `contract_version` at `9`.

Pin unmarked contracts and runtime adapters to `v0.20.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

## [0.19.0] - 2027-01-02

### What changes for you

- **Your team can add its own pages to the portal.** Start the server with `--portal-extension NAME=URL`, once for each page, and members get an Extensions tab.
  Register only code you trust. A team page can read and write as the member who views it, including approvals. See [Team pages in the portal](docs/EXTENSIONS.md#team-pages-in-the-portal).
- **A server restart or pause no longer throws running work away.** The server extends live run leases before it serves again, and nodes retry their reports through short losses.
  Usage that was already paid for is recorded when a run is stopped. A commit that a lost run had finished is handed in without running a model again.
  A node with a wrong clock can still upload its results.
- **Merges recover on their own more often.** A node finishes a checkout update that was interrupted.
  When a merge into a local branch is lost, the node checks the branch, and one that did not happen runs again without a question.
  Other unknown outcomes give nodes three minutes to report before you are asked.
  The notice about a merge that keeps failing now says how many attempts failed and shows the last error.
- **A writer whose session goes silent is ended and continues in the same session** where it can.
- **You see only the actions you may take.** The item page shows the buttons and questions that apply to you.
  Handing an item to another member handles a question it shares with other items correctly.
- **Token counts say what is missing.** `teuet show` and the item view include reviewer runs, and an incomplete total reads "at least".
  A run that was interrupted before reporting usage no longer holds an item under a token cap.
  When a cap does hold an item, the reason gives the numbers and the command that removes the cap.
- A machine you retire leaves routing at once. A draining worker gets no new work, and a hosted supervisor on that machine stays online.
- `teuet do` recognises a node that serves every repository (`*`).

### Before you upgrade

These change how an existing setup behaves.

- **A named model is now exact.** An item routed to `runtime/model` runs only on a pool of that runtime that lists the model, or lists no models at all.
  Before, the name was passed to any pool of the runtime. If no node can take it, the item waits and says how to add the model or change the route.
- **Irreversibility tolerance now holds actions.** If you set it below `irreversible`, effects above it wait for the owner's approval, on items filed from then on.
  The default holds nothing new.
- **CPU time no longer counts as activity.** After a runtime adapter has reported progress, 20 minutes without another event ends the run.
  The Codex and Claude adapters report open commands every minute. Check that your own adapters do the same.
- **A person's word no longer records a local merge.** After `resolved_committed` or `side-effect resolve`, the node checks the branch first.
  Upgrade your machines too, so that they can make this check.
- The unused `reply` and `replied_at` fields are gone from steer messages in the API.
- If you wrote a publisher, replay the delivery when the target branch has moved on instead of answering `rejected`.
  `teuet publisher check` needs `--repository` at the tip of the target branch. See [EXTENSIONS](docs/EXTENSIONS.md#when-the-target-branch-has-moved-on).

### Known limits

- Every member can still read all items.
- After an automatic worker upgrade on Linux or macOS, one finished helper process per adapter can stay listed until the service restarts.

### Upgrade from v0.18.0

Upgrade the server first, then the machines. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space).
Machines on `"upgrade_policy": "auto"` follow the server by themselves.
For the others, run `teuet node upgrade --to v0.19.0` and restart the worker service and any hosted supervisor.
If you come from v0.17.0 or older, read the [steps for v0.18.0](#upgrade-from-v0170) first.

The database schema stays at SQLite v51 (`202612302300`) and Postgres 20 (`202612302300`). The read contract keeps `contract_version` at `9`.

Pin unmarked contracts and runtime adapters to `v0.19.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

## [0.18.0] - 2027-01-01

### What changes for you

- **New machines upgrade themselves.** Joining writes `"upgrade_policy": "auto"` in a new `node.json`. Existing machines keep their policy.
  Automatic upgrades install only newer releases, so rolling back the server leaves machines on their current release.
  On Linux and macOS, a worker finishes its runs within the drain timeout and continues in the same process, keeping its service up.
  A worker service on `auto` can start even when the server has a newer read contract. It learns the target release from its first successful heartbeat and upgrades itself.
- **You can upgrade the server first while machines keep running.** See [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) for how a restart can interrupt a live run.
- **The Work page helps you get started with your supervisor.** You can copy a sentence asking your supervisor for a project overview and a suggestion of what to take on.
  On a wide screen you can also see who is working on what. In an empty space, the page shows how to connect your machine and supervisor and describe your first objective.
  The guide disappears when you get your first item or 14 days after you join, whichever comes first. In an empty space it stays until you have an item.
  Choose **Getting started** in the account menu to bring it back. At the end of `teuet join` you also learn what to say first to your supervisor.
- **Self-improvement proposals get a reason for refusal right away.** If a proposed hint's tags match none of the items checked, teuet refuses it and shows the tags.
  It also refuses a proposal with more than two changes to compare and shows the count and the limit.
  When a hosted supervisor proposes a rule for reviewers, teuet can find a reviewer from another vendor even if the supervisor uses a private launcher. It matches the reported model names to vendors.
- In the Work overview, select an objective to see its key results listed below it.
- Live lists update in place, keeping history open and keyboard focus where you left it.
- Panels, sheets and menus open and close along the same path. You can reverse the motion halfway through.
- When you switch to another page or view, the old one stays visible until the new one is ready or a loading screen appears.
- An item you open over another page stays up to date as you read.
- A link into Work takes you straight to the item it names, even in a large project.
- Before a large batch, your supervisor should first estimate what the simplest approach would cost.

### Known limits

- Every member can still read all items.
- After an automatic worker upgrade on Linux or macOS, one finished helper process per adapter can stay listed until the service restarts.

### Upgrade from v0.17.0

Upgrade the server first, then the machines. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space).

**Upgrade Linux systemd worker services running v0.17.0 or older by hand this one time.** During an automatic upgrade the old worker starts a second process and exits. Systemd then stops the replacement too. The separate hosted supervisor service in v0.17.0 replaces itself in place and can upgrade automatically with tmux.

1. Before upgrading the server, on each affected worker with `"upgrade_policy": "auto"`, set `"upgrade_policy": "notify"` in `node.json` and restart the worker service.
2. After upgrading the server, run `teuet node upgrade --to v0.18.0` on each affected machine and restart the worker service.
3. Set `"upgrade_policy": "auto"` in `node.json` to have the worker upgrade itself from then on.

The database schema stays at SQLite v51 (`202612302300`) and Postgres 20 (`202612302300`). The read contract keeps `contract_version` at `9`.

Pin unmarked contracts and runtime adapters to `v0.18.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

## [0.17.0] - 2027-01-01

### What changes for you

- **News resumes when the session moves on.** If your supervisor mistakenly signals that it is waiting for approval, it gets its news again as soon as the session moves on.
  `teuet status` and `teuet l3 status` show when the wait began and that news is paused. If the wait lasts too long, the existing alert reaches you.
- **Your supervisor reads your words as you wrote them.** That includes local paths. Other members see a redacted copy, and audit records, events, summaries and logs hide the paths too.
  This now covers paths after a backtick, in a file URL and beside Chinese text. You still cannot send secrets.
- **Your supervisor is told when it may close a goal.** The hint beside the closing command now says to close it only when the goal is met and you ask for it, and to add work otherwise.
- **Your supervisor gets a reminder to save its journal before the runtime compacts on its own.** This applies to small context windows too.
  If the brief cuts the journal short, it says so and gives the command to read it in full, `teuet l3 journal show --owner <member>`.
- **Your supervisor can ask you a question without an item.** `teuet ask open` works without `--dossier`.
  The question stays in your decisions until it is answered, withdrawn or expires. Your answer reaches your supervisor.
  A question to another member still goes through `teuet ask request`.
- **Changes are delivered sooner.** The default instructions of a writer now ask for its own tests and those of the packages it changed; the check after the delivery runs the tests of dependent packages once.

### Known limits

- Every member can still read all items.

### Upgrade from v0.16.0

Upgrade the server, command line, nodes and adapters together. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) to upgrade or roll back.

The database schema does not change for SQLite (v51, `202612302300`) or Postgres (20, `202612302300`); no migrations are added and `teuet serve` writes no pre-upgrade SQLite backup.

A v0.16.0 hosted supervisor running with `upgrade_policy: auto` upgrades and hands over its lease and session without a manual restart. After a manual install, restart the host service as in [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) so it runs v0.17.0, because `contract_version` stays at `9` and the running host will not switch on its own.

Pin unmarked contracts and runtime adapters to `v0.17.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

## [0.16.0] - 2027-01-01

### What changes for you

- **Authority fixes for spaces with more than one member.** The fixes are listed under Security. Upgrade from v0.15.0 as described under Upgrade.
- **Your questions and decisions are yours.** A decision that names no person is only the space owner's; a notice that names none still reaches everybody.
  `teuet status` shows the item lines of your own items and what waits for you, and `--all` shows every member's.

### Security

Authority fixes for spaces with more than one member:

- A member or their supervisor can no longer open a question on another member's item, including one that parks the item when it times out.
- Asking the same question as another member no longer joins it to theirs when you may not change their items, so it cannot shorten their deadline or raise its urgency, also when a question that timed out is routed to a deputy.
- Transferring an item moves its open questions to the new owner, including timed-out keep-waiting questions, questions routed to a deputy and questions a run opened.
- A supervisor session can no longer take the deputy path to decide on another member's item.
- Binding a branch to an item requires authority over that item.
- A relayed verdict is taken only on behalf of the item's owner, or of a member who holds the owner's grant for that decision.
- The board and status views no longer show other members' questions and decisions.
- A decision that names no person no longer reaches every member.
- A member or their supervisor can no longer read another member's supervisor brief or journal, or list another member's access tokens.
- A member can no longer issue a read-only credential in another member's name.
- A member can no longer issue a run credential for another member's run; run credentials come only with the run's lease.
- A branch check report no longer marks another member's landing as passed or failed.
- Changing the rolling cap of a team or key result, or the autonomy policy, needs authority over it; space-wide settings stay with the space owner in person.
- A member can no longer pin a limit on another member's runtime or key result.
- When the person a question is addressed to withdraws it, its timeout default applies.
- A name that has not joined yet gets a profile or credentials only from the space owner in person or from the member with an open invitation for it, so a name cannot be taken first.
- Reporting a defect on an item needs authority over that item; adding evaluation cases or verifier versions and raising an alert for another member need the same authority as planning.
- A table-driven test now covers every ledger write entry and fails when a new entry has no authority rule.
- Accepting a work request on another member's goal is no longer wrongly refused.
- The specification now states the budget-cap rule the product applies: an item's token and wall caps may be changed by its owner or the owner's own supervisor, while space-wide budget thresholds and caps stay human-only.

### Known limits

- Every member can still read all items. The limits above apply to changes.

### Breaking

- **Status lines and decisions.** `teuet status` and `teuet status --json` list another member's item only where it waits for you; `--all` shows every member's. A decision that names no person appears only for the space owner.
- **Questions, branches, deputies and relays.** L0 also refuses, without authority the owner gave, a question on another member's item, binding a branch to it, and a supervisor session deciding on it as deputy. Reading another member's supervisor brief or journal (`teuet l3 brief --owner`, `teuet l3 journal show`) or listing their tokens is refused, except for the space owner in person.
- **Names, defects and limits.** Only the space owner in person or the member with an open invitation for a name may create its profile or credentials before it joins. A defect is reported by whoever may change the item. Team and key-result caps, the autonomy policy and limit pins on another member's runtime or key result need authority over them.
- **Relayed verdicts.** A relayed verdict is taken only on behalf of the item's owner or of a member who holds the owner's grant for that decision (`acceptance` to approve, `verdict` to reject or modify).

### Upgrade from v0.15.0

Upgrade the server, command line, nodes and adapters together. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) to upgrade or roll back.

The database schema does not change for SQLite (v51, `202612302300`) or Postgres (20, `202612302300`); no migrations are added and `teuet serve` writes no pre-upgrade SQLite backup.

A v0.15.0 hosted supervisor running with `upgrade_policy: auto` upgrades and hands over its lease and session without a manual restart. After a manual install, restart the host service as in [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) so it runs v0.16.0, because `contract_version` stays at `9` and the running host will not switch on its own.

Pin unmarked contracts and runtime adapters to `v0.16.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

## [0.15.0] - 2027-01-01

### What changes for you

- **Authority follows the owner.** A command on another member's item or machine is refused unless the owner gave that authority before, through a grant, a transfer, a deputy, a machine that serves the team or an accepted work request.
  Your own supervisor can now change the token and wall caps of your items.
  Goals, key results, dependencies and merge points stay open to every member.
- **A check can guard the branch.** With `"before_landing":true` on a required command check, the commit that is about to land must pass it first, also after a rebase.
  A failure goes back to the writer with the output.
- **Files travel with commits.** Every worker run has an output directory named in `TEUET_OUTPUT_DIR`.
  Files left there reach the reviewer and dependent items, never a branch, so a report no longer has to be committed to be read.
- **Decisions lists only what you can decide now.** Notices and alerts without an answer are notes on their item or wait in status, and a quota failover alert resolves once the failover is done.
- **Work is steadier and works without a mouse.** Parts unfold and close softly, in-page jumps glide to their target, and keys and focus stay on the layer you are using.
  Dialogs, sheets and menus open, close and return focus in one way.
  On phones the goal bar follows as you scroll.
- **Pages load lighter.** The first opening transfers clearly less, pages keep their shape while loading, long Work pages scroll with less effort, and an opened item fills in one step.
- **A node that is ahead of its server says so.** `teuet node doctor` warns and names the `teuet node upgrade --to <version>` command.

### Known limits

- Every member can still read all items, and decision lists are not yet limited to their member. The limits above apply to changes.
- A `before_landing` check needs an item with a repository and has to be a required command check other than `scoped-go-test`.
- Existing credentials stay valid, including those issued for another member before v0.12.0.
- The supervisor judges the intent of an invitation. A verified quote that names the member can pass even if it says to refuse the invitation.
- The board still reads finished items' pipelines. Opening it can take longer as history grows.
- Without `before_landing`, Git deliveries can land before checks and review finish. A failed commit can stay on the branch after a repair is parked or cancelled.
  Teuet relies on outside CI to report results. Checks can miss a failure fixed between tested commits.
  If the failed commit is unknown or several items could be responsible, the supervisor gets a notice only.
  The notice names at most the newest 20 landings.
- For several repositories, the automatic scoped Go check lists failing packages on the bases. Use required command checks to test the repositories together.
  A merge lands one target at a time. If a later target fails, earlier ones stay landed.
- The server and hosted supervisor run on Linux, macOS or WSL. Native Windows workers require Windows 11.
  Process CPU and memory readings require Linux. macOS and Windows workers report both as unavailable.
- `agy` does not report its context window size, so a hosted `agy` supervisor leaves its context window unknown until `host_l3.context_window` is set in `node.json`.
- Deliveries made before v0.14.0 do not have recorded commit messages.
- Estimates use today's declared prices. Runs before v0.11.0 lack separate prompt cache write counts.
  Without a `cache_write` rate, estimates price writes as input.
- The first automatic upgrade of a hosted supervisor from v0.10.0 or earlier still changes its lease.
- Closing a reopened item as right requires proof that the delivery matches the earlier one. A truncated diff alone cannot prove a match.

### Breaking

- **Authority.** L0 refuses with `forbidden` a command on another member's item or machine without authority the owner gave.
  On items this covers filing for a member, every steer except a plain remark (so also caps, park, cancel and `--now`), `order`, `first`, title, due date, `move`, `fold`, `okr prune --apply`, claiming work, a person's direct or relayed verdict, a decision on an audit finding and a recheck that reopens.
  `limit` on a key result and `l2 on|off` need authority over the goal's owner and every unfinished item beneath.
  `limit` on a node needs its owner, and `limit` on a runtime needs the owner of every node that offers it.
  The space owner still passes in person on items that do not run on another member's node, but not for caps or machines.
- **Caps.** An owner's supervisor may change the token and wall cap of the owner's items. Other automated roles still change no cap.
- **Status.** `teuet status --json` no longer has `kr_idle` lines or their `deadline`: a key result with a due date ahead has no line.
  Lines add `notes`, and a deadline adds `ahead`. Of the alerts, only `token_waste` stands in the decisions list.
- **Output directory.** `TEUET_OUTPUT_DIR` is now set for every worker run, so it no longer means an item without a repository.
  A delivery with files lists the commit artifacts and, last, the bundle.
- **Work requests.** `teuet ask request` with the same `--action-token` and request returns the first Ask; a different request under that token conflicts.
  Opening any other Ask with an action token is refused.

### Upgrade from v0.14.0

Upgrade the server, command line, nodes and adapters together. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) to upgrade or roll back.

The database schema does not change for SQLite (v51, `202612302300`) or Postgres (20, `202612302300`); no migrations are added and `teuet serve` writes no pre-upgrade SQLite backup.

A v0.14.0 hosted supervisor running with `upgrade_policy: auto` upgrades and hands over its lease and session without a manual restart. After a manual install, restart the host service as in [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) so it runs v0.15.0, because `contract_version` stays at `9` and the running host will not switch on its own.

Pin unmarked contracts and runtime adapters to `v0.15.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

### Added

- **Check a commit before it lands.** Set `"before_landing":true` on a required command check in `--check` JSON or the API to guard the branch history. The node checks the exact candidate again after a rebase, returns failures and their output to the writer, and shows the retry wait when the check is inconclusive.

### Changed

- Breaking: a command on another member's item or machine is now refused unless the owner gave the authority (a grant, transfer, deputy, serving machine or accepted work request). This covers filing for a member, a person's or relayed verdict, a finding decision, a recheck that reopens, `l2 on|off` and `limit` on a node or runtime; the space owner passes in person on items. An owner's supervisor may now change the caps of the owner's items.
- SPEC §4.11 now documents which exit codes pass, fail or leave a plain acceptance command inconclusive.
- **An item with a repository can deliver files beside its commit.** Every worker now has `TEUET_OUTPUT_DIR`; files left there reach the reviewer and dependent items, never the branch, so a report no longer has to be committed to be read. A script that took that variable to mean an item without a repository has to look for the checkout instead. Upgrade the server and its nodes together.
- **The first opening of Work and other views transfers clearly less.** The shell no longer fetches action-sheet modules at startup unless unresolved actions exist in session storage, defers commit diff rendering and the Evolution view until needed, registers per-area message dictionaries with their owning views or deferred modules, trims blank lines and CSS indentation in the generated bundles, and warms deferred modules once the page is idle.
- **Scrolling through a long Work page costs the browser clearly less.** Key result row lists (`.kr-rows`) now let the browser lay them out once at the current width and keep their real heights via `contain-intrinsic-block-size: auto none` before turning on `content-visibility: auto` (with room for the jump glow), so off-screen key results skip hit testing and painting without jerking or shifting wrapped rows on phones while keeping jumps, glow, find in page, sticky headers, folding, tooltips, and focus rings working as before.
- **Pages take their shape at once and stay still while loading.** Work now reserves the full phone height of the goal bar, shows a goal-line placeholder filling the first screen of the map, hides the map legend, view switch and sidebar shortcuts until data arrives, and measures the map with portal fonts already active; Insights and Activity paint their title, switch and controls before the first read finishes, and Efficiency reserves the wrapped window note line on phones.
- **Folding a key result in Work moves only what it has to move.** Key result blocks now carry `contain: layout style` so folding or unfolding one no longer forces PrePaint across every key result below it, without changing layout, tooltips, focus rings, sticky headers, or jump targets.
- **Floating layers open, close and return focus in one way.** Dialogs, action sheets, the item sheet, the evidence drawer, the command palette, the shortcuts overlay, and the account and action-bar menus now share one helper that moves focus in and returns it to the opener, closes on Escape or an outside click when nothing typed would be lost, opens the command palette and shortcuts overlay at once while animating action-sheet entry and mirroring every exit with `leave()` (which toast messages also share without taking focus or closing on Escape or an outside click) while ignoring clicks and keys on closing layers without delaying the next action, anchors the phone account menu right below its button, and finishes immediately under `prefers-reduced-motion`.
- **Page switches look and work the same everywhere.** Work (By goal / By person), Activity (Feed / Decisions), Insights (Efficiency / Evolution and its time windows) and Joining (macOS / Linux / WSL) now share one sliding-mark switch with arrow, Home and End keys and matching ARIA roles; the Insights time windows sit below the switch so it no longer jumps on a phone, and browser Back and Forward slide in place without rebuilding the page.
- **Work stays idle at rest and avoids forced layouts while opening.** The moving light on a running row's stage track now animates `transform` on its own clipped layer instead of `background-position`, and Work defers rail fade and active-objective measurements until after layout.
- **Work unfolds and closes softly.** Key result rows and placeholders, more/fewer rows, cancelled rows, number history lines, map filters, the what-holds banner, phone map goals and the plan box glide in height and opacity under 250 ms, reverse cleanly on a second click, animate only in-view parts on Expand all, and jump straight to their end state under reduced motion.
- **Unfolding parts outside Work open and close softly too.** Item detail stages, long goals, earlier rounds and attempts, history, diffs (fading opacity only past 100 diff lines or 1200 px height), Decisions and action-bar reason fields, action-bar and account menus, action-sheet details, expanded Activity entries, offline Fleet machines and unavailable-figure details in Efficiency share the same motion helper, and keyboard row navigation scrolls smoothly on single presses and immediately while held or under reduced motion.
- **Errors, folds and touch targets use the shared parts on every page.** Read failures across Work, Fleet, Activity, Insights and the shell now share one `.error-state` alert and Retry button, Insights refresh failures raise a red `danger` toast while `toast()` refuses unknown tones, offline machines in Fleet use the shared `.fold` disclosure, and interactive controls below 640 px or on coarse pointers reach 44 px (`--tap`) without pulling dense lists apart.

### Fixed

- Decisions lists only what somebody can choose now. Notices and alerts without an answer (all but `token_waste`) are notes on their item or wait in status, a quota failover alert resolves once the failover is done, and a key result with a due date ahead has no status line (`kr_idle` and the line's `deadline` are gone; `notes` and a deadline's `ahead` are new).
- Retrying `teuet ask request` with the same `--action-token` and request returns the original Ask, even after an answer or timeout.
- Fleet repositories no longer show "scanned" when `last_success` is unavailable, and Efficiency shows the "all history" window note and button title only when recorded history is no longer than the chosen window.
- Opening an item panel now keeps its stages hidden under the detail skeleton until the item view arrives so the summary and unfolded stages fill in one step without layout shift, and on phones each stage's summary line uses the full content width below the stage name and durations.
- Unavailable reasons emitted by the server on Evolution, Fleet, and other views (including `<root> is never scanned`, `no confirmed items with token usage`, and `no item is 24 hours old`) now translate to Chinese in `lib/messages/reasons.js` and `lib/i18n.js`.
- Opening an item panel for a closed objective or key result no longer prints `true` under its heading, and opening Work directly at an item address keeps a skeleton in place of the panel head and title until the board arrives so the title never jumps down.
- Ask answers that take a reason now send it to L0 and record it on the answer event, retrying after a conflict reloads the item (opening it instead of sending when a delivery changed), and Decisions waits for a non-empty reason before sending.
- Keys, menus, focus, and language switches now stay on the active layer: the account menu opens above the desktop item panel and closes after sign-out, modal layers block background item and undo keys, only the open item panel answers `a` and `r`, Escape on the reason form closes only the form and restores focus after send, cancel, or Undo, Tab stays inside phone sheets across closed `<details>`, and switching language repaints an open item panel and the signed-out page.
- Leaving Efficiency while its data is still loading no longer lets the late answer rewrite the address bar, page, or focus of the page now shown.
- **Three page faults from the walkthrough are repaired.** Efficiency opened without a window in its address now leaves the window switch unmarked while keeping its size until the active window is known, the root reserves classic scrollbar room from the start without a visible strip on short pages or sideways overflow at 390 px, and the six-stage track line in Work ends at the edge of each stage sign instead of crossing through checkmarks.
- **First-glance page faults across Activity, Decisions, Fleet, Efficiency and Evolution are repaired.** `.evidence-link` no longer draws a ring around its 44 px touch area, `.pill-estimated` inside `.kpi-block` stays as wide as its label, joined cost notes in Fleet and Efficiency translate through `translateReason` with the first two clauses inline and the rest folded behind `details.reason-more`, known L0 Ask options translate in both languages while unknown options stay verbatim, Activity Feed day labels render in Chinese when Chinese is active, and Feed titles keep their full text so CSS ellipses them only when the line runs out of room.
- Setting `"resume_args": []` on a hosted supervisor now restarts fresh with the same arguments as a first start (including `extra_args` and `agy`'s default flags) instead of dropping them.
- `teuet node doctor` now compares its release version with the server's advertised version and warns with the `teuet node upgrade --to <version>` command when they differ.
- **The phone goal bar in Work follows the reader.** Scrolling or jumping to another goal in the narrow layout now scrolls the horizontal goal bar smoothly (or at once under `prefers-reduced-motion`) to keep the current goal visible while yielding to a finger or pointer on the bar, updates the edge fade when a goal count widens, and moves the current mark to the next goal when the first goal leaves the page.
- **Work opens items again after a brief server outage.** Failed lazy module imports are no longer cached, report an error with Retry right away, and retry with a fresh URL so browsers ask the server again once it returns.
- **Six page-level web UI faults repaired.** The missing-link button on `/join` now navigates to `/` instead of staying on `/join`, `/join` now offers language and theme controls, opening an item panel no longer sets or transitions `margin-right` on `.view-root`, `html` reserves a stable scrollbar gutter so the top bar does not shift between short and long pages, hiding the tab pauses CSS animations across every page (not only Work), and deep-linked questions show their focus ring only while focused.
- Every in-page jump in Work glides smoothly to centre its target (or its heading for tall goals) and marks it once with a live glow on arrival, yielding to wheel, touch or key input, landing at once with a still mark under `prefers-reduced-motion`, and following the active entry smoothly in the command palette.
- **Work is usable without a mouse.** `j`/`k` now move through item rows only, `o` folds the key result of the marked row before falling back to the selected item, clicking Refresh updates the open view in place without losing focus when the address has not changed, live updates keep focus on map summary links and `aria-current` on the marked row, long goal and key result titles wrap at 640 px and below, and truncated titles on wide screens open via keyboard focus and touch.
- **Work map and sidebar stay truthful with few or no goals.** Unfiled items name Unfiled once without a key-result count and clicking their map block scrolls to the block; empty spaces and all-closed spaces without items hide the map and view bar and report when closed objectives exist (`closed_objectives` added to `BoardView`, contract 9); spaces where all goals are closed show `0/0` instead of `unknown`; partial expectations share one board-plan rule between the sidebar and the map dial; idle future-dated key results no longer drop bare handle links into the summary or hide "Nothing in flight"; and dated goals without expectations keep their time tick without showing elapsed time as a progress percentage.
- A node that lost its receipt after moving a branch gets the missing required checks run on the landed commit.
- After a withdrawn delivery the next worker starts in a fresh directory, so a dropped change cannot be delivered again.
- A reason given for cancelling an item in the web pages is kept, and finding decisions send the finding they answer.

## [0.14.0] - 2026-12-31

### What changes for you

- **Join works with your supervisor on duty.** A default `teuet join` in v0.13.0 failed once the hosted supervisor took its lease; this release repairs it.
  A repeat join follows the same trial. You can change item caps and make decisions reserved for you from your own CLI while your supervisor is on duty.
- **Work opens with a map of every goal.** All objectives appear in creation order, closed ones included, with no Open/Archived switch.
  The map shows who is running each item, what waits for a person and which dependencies hold up work; selecting a block or item number reveals it below.
  A navigation left column holds a compact plan summary, every objective in order with state dot, difference to expected and small meter, and shortcuts to decisions and blockers.
  On phones it collapses to one closed plan line above a scrollable row of objective chips.
- **States speak one language of shape and colour, and only live work moves.** Rows list running items first, then decisions due from people, blocked items, queued items and landed work.
  Finished items render in quiet green, and long key results show their first items (at least eight, including all running ones) behind a show-more button.
  Running blocks, worker dots, row rails and active dependency lines carry subtle motion while in view and pause when the tab is hidden; settled and waiting items stay still, and `prefers-reduced-motion: reduce` stops all motion.
  Across the web UI, panels use light edges and ambient depth instead of heavy outlines.
- **Hosted supervisors resume, track context and compact across Claude, Codex and agy, including on macOS.** `teuet join` and `teuet setup` configure a signed-in `agy` CLI as hosted supervisor when Claude and Codex are unavailable, and `teuet node doctor` and join output name the chosen CLI or why each could not be used.
  All three hosted supervisors resume their conversation on restart, wake when idle and report context remaining and token use.
  With a ready journal, the idle host compacts when cache savings cover the rewrite.
  With missing usage or pricing, it can still compact when the context is nearly full.
  Claude reads its context window from the running session, and hosted supervisors on macOS now report the same session state.
- **Item pages show full commits, aligned files and current-round stages.** Opening a commit shows its full object ID, message and diff per repository, with a `<short object ID>.patch` download.
  Stage files read as aligned rows headed by their run (such as “verifier · attempt 2 · 3h ago”) with quiet clean-scan marks.
  Each stage keeps “This delivery” apart from “Earlier attempts” with matching counts, and reviewer repairs appear in Build, Verify and Review with their repair transcript.
- **Efficiency shows every figure, with coverage and exact time windows.** Missing figures read “Not available” with a reason on hover, focus or tap, and non-applicable ones read “does not apply”.
  Groups keep measured totals. For runs with only a token total, the breakdown can be estimated from other runs of the same runtime and model.
  Single-line cost rows mark partial or estimated figures. Comparisons need at least 80% measured coverage in both windows.
  Linkage rate counts every landing (nodes report branch commits where the server has no checkout), reopened items count as escaped defects of their first confirmation, and effort profiles fall back to model prices.
  On Linux, short merges can now leave a memory sample. When the server ends a run, the node sends any CPU and memory readings it collected.
  `teuet efficiency` counts explicit `--from`/`--to` bounds to the second with UTC times in sub-day headers, and the page explains shared elapsed seconds in both languages.
- **Supervisor news and branch alerts stay clear under load.** Red-branch alerts put each failed check's name and summary start first, count what did not fit and point to `teuet status --json`.
  Hosted supervisors still receive a person's rejection or reopening reason beside an item's current state even if rework finishes while they are busy or compacting, hear when the last open item of a key result closes even when filed with `teuet do --detach --kr`, and can withdraw Asks they opened.

### Known limits

- Existing credentials stay valid, including those issued for another member before v0.12.0.
- The supervisor judges the intent of an invitation. A verified quote that names the member can pass even if it says to refuse the invitation.
- The board still reads finished items' pipelines. Opening it can take longer as history grows.
- Git deliveries can land before checks and review finish. A failed commit can stay on the branch after a repair is parked or cancelled.
  Other work can continue. Teuet relies on outside CI to report results. Checks can miss a failure fixed between tested commits.
  If the failed commit is unknown or several items could be responsible, the supervisor gets a notice only.
  The notice names at most the newest 20 landings.
- For several repositories, the automatic scoped Go check lists failing packages on the bases. Use required command checks to test the repositories together.
  A merge lands one target at a time. If a later target fails, earlier ones stay landed.
- The server and hosted supervisor run on Linux, macOS or WSL. Native Windows workers require Windows 11.
  Process CPU and memory readings require Linux. macOS and Windows workers report both as unavailable.
- `agy` does not report its context window size, so a hosted `agy` supervisor leaves its context window unknown until `host_l3.context_window` is set in `node.json`.
- Deliveries made before v0.14.0 do not have recorded commit messages; opening them shows the object ID and diff and notes that the message was not recorded.
- Estimates use today's declared prices. Runs before v0.11.0 lack separate prompt cache write counts.
  Without a `cache_write` rate, estimates price writes as input.
- The first automatic upgrade of a hosted supervisor from v0.10.0 or earlier still changes its lease.
- Closing a reopened item as right requires proof that the delivery matches the earlier one. A truncated diff alone cannot prove a match.

### Breaking

- **Board view.** Closed objectives now appear in `lanes` with status `archived` in creation order; `archived` stays in the response and is empty.
  `GET /api/v1/views/board` adds `display_state`, `display_rank`, `running_since`, `worker_unavailable`, `model_unavailable` and `first` on item rows.
  `display_rank` starts at one within each key result. Cancelled rows have no rank.
  The view adds `counts` on the board, lanes and key results, and `difference_unavailable` on lanes and key results.
  Key results add `latest_running` and `latest_running_unavailable`.
  The board adds `holds`, `plan`, `expected_objectives`, `difference_unavailable` and `furthest_behind`.
  HTTP views keep `contract_version: 9`.
- **Item view and commits.** `stage_artifacts` entries add `role`, `attempt` and `at`, and `present` adds `repair_run_id`.
  `GET /api/v1/dossiers/{id}/commits/{sha256}` serves a delivery's commit ID, message and diff as `text/plain`.
  `POST /node/receipt` accepts `commits`. L0 records them as `delivery_commits` on `run.completed` and refuses a receipt whose commit message fails the secret scan.
  `POST /node/record-side-effect` accepts `Landing` with `height` and `added`. L0 records the counts as `landing_count` on `side_effect.committed`.
- **Efficiency.** `metric_def_ver` goes from `7` to `8`. Cost, token and cache-write readings add `coverage` and `cache_write_coverage`, and unavailable cost reasons group by cause with counts instead of listing run IDs.
  The headline cost per confirmed item excludes an item if any run lacks a cost. Its `coverage` counts items.
  Model averages divide the totals from measured runs by the number of items those runs belong to.
  The token table in `teuet efficiency` adds `PARTS FROM` before `SHARE OF WINDOW TOKENS`.
  Explicit `--from`/`--to` bounds count to the second, and sub-day CLI headers include time and `UTC`.
- **Join trial and human decisions.** `POST /api/v1/join/trial` runs or reuses a machine's join trial with a human credential and no supervisor session.
  Cap-only steers must be sent without planning changes; cap-only steers, human verdicts, side-effect authorization Asks, human addressee Ask withdrawals and proposal rejections work with a human credential while a hosted supervisor holds the lease.
  `teuet setup` JSON adds `supervisor_note`.
- **Hosted restarts.** With `host_l3.resume_args` omitted, Claude and agy now use `--continue` and Codex uses `resume --last`.
  Set an empty list to start a fresh session on restart. The host preserves that list when saving the configuration.
- **Extension pins.** Pin unmarked contracts and runtime adapters to `v0.14.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

### Upgrade from v0.13.0

Upgrade the server, command line, nodes and adapters together. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) to upgrade or roll back.

The database schema does not change for SQLite (v51, `202612302300`) or Postgres (20, `202612302300`); no migrations are added and `teuet serve` writes no pre-upgrade SQLite backup.

Going back from v0.14.0 to v0.13.0 needs no backup, because the schema did not change, and loses no items.
After reinstalling v0.13.0, the new endpoints are absent, efficiency figures revert to v0.13.0 definitions, hosted supervisors no longer resume by default, and v0.13.0 drops an empty `host_l3.resume_args` list when it saves its settings.

A v0.13.0 hosted supervisor running with `upgrade_policy: auto` upgrades and hands over its lease and session without a manual restart. After a manual install, restart the host service as in [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) so it runs v0.14.0, because `contract_version` stays at `9` and the running host will not switch on its own.

## [0.13.0] - 2026-12-31

### What changes for you

- **Work is easier to scan.** Quieter backgrounds and stronger contrast make text easier to read in both themes.
  The six stage headings line up with the work below.
  An amber edge marks items that changed in the last 24 hours. Each row shows the age of the last change. Folded goals count recent changes, including cancellations.
- **See how far the plan has come.** The top of Work shows key results met, the busiest stage and the item blocking the most others.
  It counts objectives behind their stated expectations. On a phone, tap the summary to see the breakdown.
- **Use the keyboard.** Move with `j` and `k`. The selected row stays visible and keeps its mark when you press Tab.
  The focus ring shows which control will act. Open the command palette with Ctrl+K or ⌘K to find a goal or switch views.
  Rows stay still on selection. Motion ends after an update and respects reduced motion settings.
- **Actions stay within reach.** Messages in the item panel leave room for the next button.
  Repeating a decision keeps its original undo window. The panel shows pending actions while it waits for a reply.
- **“Needs you” holds only what you alone can settle.** Work, `teuet status` and the supervisor's brief show who can act.
  Your badge and digest leave out decisions your active supervisor can make. Expand “With the supervisor” to see them.
  Without an active supervisor, those decisions come back to you. A check waiting its turn can appear in status without asking you to act.
- **Whoever joins works for themselves.** Join starts with your own supervisor and shows how to fix a missing CLI, sign-in or tmux.
  The trial and the first supervisor start share a five-minute wait. Your node handles only your items by default, including coordination.
  Use `teuet setup --serve-team yes` to share your quota with teammates. Use `no` to stop taking their work. Runs already leased finish.
- **Invite a member in one command.** Run `teuet invite NAME` or ask your supervisor to do it. Send the member the single-use link.
  The supervisor needs a verified quote naming the member. Use `teuet invite list` and `teuet invite revoke NAME` to manage unused links.
- **Goals can say when work starts and what to expect.** Set `--starts 2030-01-01` and up to 12 points with `--expected 2030-01-01=0,2030-03-01=10`.
  Work and `teuet goals` show how much of the scheduled time has passed and how far today's value is from the plan.
  They show who set the expected values and when. Objectives count key results met. Key results can count down.
  Without a start date the time share is unknown. Without an expectation there is no comparison.
  After the last point the value stays visible and the judgement ends.
- **Your supervisor can close a key result.** It must have had items and all must be done or cancelled.
  Unless the due date has passed, the supervisor must explain how the target was met with `teuet kr close` and `--reason`.
  Activity shows who closed it and why.
  Use `teuet kr reopen` to open it again. A key result with no work left and a future due date waits until then.
- **A message reaches the writer.** Use `teuet say ITEM TEXT`. The node adds it to the first prompt or sends it live if the adapter supports that.
  Otherwise the running writer stops and queues to continue with the message. This uses no retry.
  If the writer delivers before acknowledging a targeted message, the delivery goes back before review.
- **A failed outside check can send a landing back to its item.** Have CI report each result with `teuet branch checks REPO COMMIT pass|fail`.
  Use the full commit ID. On failure, pass a JSON list of all failed checks to `--failed`. Include a name and summary for each check.
  A failure wakes the supervisors concerned. If just one item landed since the last reported pass, a delivered or confirmed item goes back to its writer ahead of other work.
  With several items, the supervisors get the names. A pass on the same or a later landing ends the notice and drops a repair that has yet to start.
- **Rebase conflicts get another attempt.** A conflict on a new branch tip goes back to the writer without using the rework budget.
  The supervisor gets a question if the same tip conflicts again or the writer cannot keep both sides.
  A clean round that restores the base can withdraw an unlanded delivery. Later rounds leave that change out.
- **A dedicated supervisor host can recover after sleep.** If the selection changed, it ends the old session and registers again on the next heartbeat.
  A pause, a live manual session or another host can still prevent a new start.
  A host that cannot read a newer server reports the problem. When idle it can try the installed replacement unless pinned.
- **See which nodes need an upgrade.** Team, Status and Fleet give the command when a known release differs from the server's target.
  Manual upgrades show how to restart the services. `teuet node upgrade --rollback` works without a ledger.
  The space owner gets a warning when free disk space for SQLite falls below 1 GB or four times the ledger size.
  The server checks at most once an hour.
- **Check an extension offline.** Use `teuet extension check KIND COMMAND` with `runtime`, `notifier` or `message-verifier`.
  The report lists checks that need a live account, model or person.
- **Less history to read.** Work, status, Fleet and Insights reuse data and read fewer records. This can help in spaces with many finished items.
  Chinese labels now cover more of Activity, Insights and review findings.

### Known limits

- Existing credentials stay valid, including those issued for another member before v0.12.0.
- The supervisor judges the intent of an invitation. A verified quote that names the member can pass even if it says to refuse the invitation.
- The board still reads finished items' pipelines. Opening it can take longer as history grows.
- Git deliveries can land before checks and review finish. A failed commit can stay on the branch after a repair is parked or cancelled.
  Other work can continue. Teuet relies on outside CI to report results. Checks can miss a failure fixed between tested commits.
  If the failed commit is unknown or several items could be responsible, the supervisor gets a notice only.
  The notice names at most the newest 20 landings.
- For several repositories, the automatic scoped Go check lists failing packages on the bases. Use required command checks to test the repositories together.
  A merge lands one target at a time. If a later target fails, earlier ones stay landed.
- The server and hosted supervisor run on Linux, macOS or WSL. Native Windows workers require Windows 11.
- Estimates use today's declared prices. Runs before v0.11.0 lack separate prompt cache write counts.
  Without a `cache_write` rate, estimates price writes as input.
- The first automatic upgrade of a hosted supervisor from v0.10.0 or earlier still changes its lease.
- Closing a reopened item as right requires proof that the delivery matches the earlier one. A truncated diff alone cannot prove a match.

### Breaking

- **Read contract 9.** Require `contract_version: 9` on versioned HTTP views.
  The status group `supervisor` replaces `stopped`. The CLI headings are now “Needs you” and “With the supervisor”.
  A waiting key result can have `why: kr_idle` and a `deadline`. Check waits can appear in `check_alerts`.
  Approval clears the open `return` reason. The history keeps it.
- **Views.** Work adds `overview`, item `changed_at`, goal counts in `changed` and the decision fields `waiting_for` and `with_supervisor`.
  Item details add `steer_texts`. Node status adds `upgrade_command`. A host that cannot read the server stops advancing `last_seen_at`.
  Goals and Work add `starts_on`, `expected` and `plan`.
- **Setup and join.** JSON from `teuet setup` and the `setup` object in join drop `server_role` and add `member`, `serve_team` and `serve_team_command`.
  With only `--serve-team`, setup returns just the two sharing fields.
  Read `supervisor_status` as display text. It can say `hosted on this machine`, `hosted on your machine …`, `open in your own agent`, `not hosted on this machine`, `not up yet` or `unconfirmed`.
  Join rejects `--serve-team` with `--accept-from` or a nondefault `--quota-sharing`.
- **Node sharing.** Only the node owner can change sharing with `POST /api/v1/nodes/serve-team`. Send `node_id` and `on`.
  Each coordinator input must fit the node's sharing rules. A change records `node.declaration_changed`.
- **Goal writes.** Objective and key result writes accept `starts_on` and an `expected` list of `on` and `value` pairs.
  Changing or clearing either requires a reason. `POST /api/v1/key-results/{id}/closed` accepts `reason`.
- **Live messages.** At `POST /node/live-messages`, send `Start` with `RunID`, `LeaseEpoch` and `CanInject` before the first prompt. Include the returned `Brief`.
  A repeated start must agree on the capability. A live message can put the run in `ContinuingRuns` or `EndedRuns` in the steer reply.
- **Branch reports.** `POST /api/v1/branch-checks` accepts `repo_id`, `commit`, `result` and optional `branch`.
  Supply `failed_checks` on failure only. A new result records `branch.checks`. Repeating the last result for that commit writes nothing.
- **Rework.** A repeated collision can open a `merge_conflict` question. A writer can report `Rebase: cannot keep both sides` on its own final line.
  Interrupted conflict rounds keep `cause: conflict`. Events can carry `inject` on `run.started`, `worker_message` on `run.revoked` and `delivery_withdrawn` on `dossier.state_changed`.
- **Extension pins.** Pin unmarked contracts and runtime adapters to `v0.13.0`. The runtime handshake stays at `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

### Upgrade from v0.12.0

Upgrade the server, command line, nodes and adapters together. Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) to upgrade or roll back.

SQLite and Postgres go from schema `202612301900` to `202612302300`. SQLite goes from v49 to v51 and saves `ledger.sqlite.before-upgrade-v49`.

- `202612302045_goal_plan.sql` adds `starts_on` and `expected_json` to objectives and key results. [SQLite](internal/store/migrations/202612302045_goal_plan.sql) · [Postgres](internal/store/pgmigrations/202612302045_goal_plan.sql)
- `202612302300_fleet_reads.sql` adds indexes on runs and dossiers. [SQLite](internal/store/migrations/202612302300_fleet_reads.sql) · [Postgres](internal/store/pgmigrations/202612302300_fleet_reads.sql)

Restart each v0.12.0 supervisor host once after installing v0.13.0. The old process cannot switch to the installed binary when the server rejects its reads.

## [0.12.0] - 2026-12-31

### What changes for you

- **Your name, credentials and settings belong to you.** In v0.11.0 and earlier, anyone in a space could act in another member's name.
  If more than one person uses your space, upgrade before you invite anyone.
  Only you can now issue credentials for your supervisor and machines or change your profile.
  Adding a machine keeps your time zone and deputy, even when you join with `human.token`.
  Any person in the space can still revoke a credential or invitation. If someone revokes yours, you get one notice that says who did it and which one.
- **A hosted supervisor comes back on its own after a manual session.** A waiting host takes over on its next heartbeat after your manual lease expires.
  A pause lasts until you switch modes. When a pause or a live manual session blocks a recently registered host, `teuet l3 status`, the host log and a notice explain why and show how to start it.
- **Less waiting in spaces with many finished items.** Status, attention, the supervisor brief, Fleet, Activity and Insights can open faster.
  Status, attention and the brief skip most finished item history. The reports read fewer records, and Work reuses the board and item details as you move between items.
  `teuet recall` ranks closing notes before reading item histories.
- **The web page offers actions you can take now.** Only the person asked sees the answer buttons. Only the item owner sees controls to park, reactivate, reprioritize or cancel it.
  You can choose an open key result when you accept a work request. Work and Activity show which decisions only you can make and which you can share with your supervisor.
- **Suggested commands work as shown.** Status shows the arguments for accepting or refusing a work request. Permission questions quote options with spaces.
  For questions that accept a verdict, `teuet ask answer --verdict ID` now works without `--option`.
  `teuet say` tells you when an item is closed and no worker will read the message.
- **Pages are easier to read on a phone.** Stage labels line up with their results, and links to key results bring the heading into view.
  The item page and the CLI show why an item came back. Earlier failures stay in the history, and the current round shows its own checks and review.
- **Join checks the machine before using the invitation.** If Git or a working agent is missing, you can retry with the same link.
  Join checks the Git name and email in the current checkout when available. `teuet node doctor` explains when missing Git identity prevents a trial.
  Join saves the checkout assignment and node settings after registration. If the reply gets lost, retry in the same home.
  Credentials and invitations keep working when the server clock moves back. `teuet invite list` hides invitations for names that have since joined.
- **Writers see what failed on their branch.** Each start or continuation lists the five newest unrepaired failures from other items, including cancelled repairs.
  If branch checks cannot identify the cause, owners of up to 20 recent merges since the last green run get a notice.
  Dependents hear when a branch check reopens an item.
- **Close a reopened item when the original work was right.** `teuet reopen --close` and the coordinator can accept evidence that a new delivery has the same content, even after a rebase.
  The coordinator sees the choices available for each item.
- **Search and Activity.** Search includes items and key results without an objective. Activity counts only the entries shown and offers to clear a filter with no matches.
- **The server checks silent worker runs even on draining nodes.** If the process is gone, the server queues the work again.
  If the process is still alive, the server alerts the coordinator.
- **Checks can compare the whole item.** For a single repository, `TEUET_ITEM_BASE` gives the commit the first delivery started from.
  Use `git diff "$TEUET_ITEM_BASE"` across rebases and later rounds. The variable is absent if the base is unknown.

### Known limits

- Upgrading leaves existing credentials in force, including ones issued for another member before v0.12.0.
- The board still reads finished items' pipelines. The time to open it can grow with the history of the space.
- Ordinary Git deliveries can land before checks and review finish. A failed commit can stay on the branch after a repair is parked or cancelled.
  A warning does not stop other work. Branch checks can miss a failure that was fixed between tested commits.
- With several repositories, the automatic scoped Go check lists failing packages on the bases. Use required command checks to test the repositories together.
  A merge lands one target at a time. If a later target fails, earlier ones stay landed.
- The server and hosted supervisor run on Linux, macOS or WSL. Native Windows workers require Windows 11.
- Estimates use today's declared prices, so changes can affect past reports. Runs before v0.11.0 lack separate prompt cache write counts.
  Without a `cache_write` rate, estimates price writes as input.
- The first automatic upgrade of a hosted supervisor from v0.10.0 or earlier still changes its lease.
- A reopened item needs proof that the delivery matches the earlier one. A truncated diff alone cannot prove a match.

### Breaking

- **Audit pages.** `GET /api/v1/audit` now returns an object with up to 100 rows in `items` instead of a bare array.
  While `next_cursor` is present, pass it as `after` with the same filters to read the next page.

- **Member rights.** `teuet member set`, `teuet node register` and `teuet token mint --kind node` now refuse another person acting for a member.
  The same checks apply over HTTP. A name belongs to a person once they have a human credential or have issued credentials. Revocation leaves that rule in force.
  Any person can set the profile and issue node or supervisor credentials for a name without a person.
  This lets `teuet token mint --kind l3 --member NAME` work for an extension. You cannot invite someone else under a name that already has a profile or credentials.
- **Join.** Remove `--install-hooks` from scripts. Join now rejects it.
  A first join needs Git and normally a working agent. Use `--runtime none` for registration alone. This skips the service and trial.
  The server and token form with `--no-service` still allows registration without an agent.
  `POST /api/v1/join` now returns HTTP 403 with `invitation_revoked` for a revoked invitation.
- **Supervisor leases.** Manual mode no longer blocks hosts after expiry. Keep renewing the lease while planning by hand.
  `teuet l3 switch --mode hosted` and `POST /api/v1/l3/switch` accept an omitted runtime. The first host to claim the lease supplies it.
  `POST /node/heartbeat` can return the selection's `L3Epoch` during a pause or manual session. Registration alone grants no lease.
- **Coordinator decisions.** The brief lists actions by item. `say`, `restart`, `route`, `order` and `limit` require an open or running item.
  A refused `close_as_right`, including one without evidence, becomes `escalate_intent`. The supervisor gets the refusal and the other decisions still take effect.
  Patch comparisons now use the context around each edit to distinguish identical changes in different functions.
- **Efficiency.** `landing_to_confirmation.pending` now counts each item once if its latest landing falls in the selected window and still awaits confirmation.
  Cancelled and folded items and superseded landings are excluded. Confirmed landings still count separately. `metric_def_ver` stays at 7.
- **Views and replies.** Status lines, item views and board headlines add `return` for a reopening or send-back.
  The item view's `present` identifies the current delivery and records. `current_probes` is empty when the delivery belongs to an earlier round.
  Board headlines add `kind` and `working`. Pipeline steps add `queued`. Steer replies can include `State`.
  The CLI heading `Needs you` is now `Needs you or L3`.
- **Extension pins.** Pin unmarked contracts and runtime adapters to `v0.12.0`. HTTP views keep `contract_version: 8` and the runtime handshake keeps `1.0`.
  See [EXTENSIONS](docs/EXTENSIONS.md).

### Upgrade from v0.11.0

SQLite and Postgres go from schema `202612301300` to `202612301900`.
Both [SQLite](internal/store/migrations/202612301900_audit_entity.sql) and [Postgres](internal/store/pgmigrations/202612301900_audit_entity.sql) add one migration, `202612301900_audit_entity.sql`.
It indexes `audit_events` by `entity_id` and `kind`.

Follow [Upgrade a project space](docs/SETUP.md#upgrade-a-project-space) to upgrade or go back to v0.11.0.

In v0.11.0, a pause ends a running supervisor's session and keeps a new host from starting one.

## [0.11.0] - 2026-12-30

### What changes for you

- **Deliveries land on the working branch first and are confirmed afterwards.** Ordinary Git deliveries land as soon as they rebase cleanly. Checks and review start alongside landing and decide confirmation.
  A failed check or rejection sends the item back to its writer and session for follow-up commits. Nothing is reverted. Landing on all targets or confirmation releases dependents. A send-back notifies them once.
  Irreversible items, publisher targets and external places still need checks, review and authorization before landing.
  A trial commit from a stopped worker must pass its checks first. So must a delivery that needs a verifier and lacks a recorded base, such as a hand-made commit or one in flight during the upgrade. In these cases review can still be pending at landing.
  `teuet say --rework` takes back a landed delivery. Use `teuet reopen` for confirmed items. Status shows `landed, not yet confirmed`. The API adds `landed` to status lines and `landed_commits` to item views.
- **Join a team with one invitation link.** `teuet invite NAME` prints a link and one-line install and join commands for Linux, macOS and Windows. A supervisor can run it with the verified words of its person. `teuet invite list` and `teuet invite revoke NAME` manage unused invitations, and members can invite themselves to add a machine. Join can resume, clone a shared checkout, verify readiness with a trial item, and show which CLIs do the work and how to reach your supervisor. Use `teuet setup` to change supervisor hosting and quota reserve.
- **Hosted supervisors upgrade without losing their session or lease.** Hosted supervisors with automatic upgrades switch versions while their tmux session is idle, keeping the same session, pending news and lease so commands work throughout. If the server cannot confirm the lease or the new version fails to start, the old host keeps running. Hosted Codex supervisors wake on idle, report context and cache payback from their rollout, and receive compaction and recovery messages. Compaction reminders repeat with news while compacting pays, and adopted supervisor usage starts at its first reading.
- **Finished work survives short server outages.** Nodes keep finished deliveries and check results through short outages by renewing leases and retrying artifact uploads and receipt submission.
- **Keep a SQLite ledger copy before every schema change.** Before an upgrade changes a SQLite ledger's schema, the server writes `ledger.sqlite.before-upgrade-v<N>` beside it, refuses to migrate without a copy, and keeps the two newest copies. `teuet serve` reports the schema change and backup path, and node startup, doctor and status say which side to upgrade when versions differ.
- **Put working copies on another disk.** `<home>/worktrees` can be a symbolic link to a directory on another disk. The node takes no work while that directory is missing or unwritable.
  On Linux and macOS, stock adapters can share Git objects across clones. On Windows and with custom commands or wrappers, allow space for a private copy per clone.
- **Direct rework and cleaner conflict handling.** The first failed check or rejecting review of a goal revision goes straight to the writer with its evidence; the coordinator handles later failures and disputes. Merge conflicts return to the writer without spending rework budget unless the conflict recurs on the same tip or the worker reports `Rebase: cannot keep both sides` without a commit. Workers can hand in an unchanged delivery after rework without a new commit, while rejections still require changes. Supervisor hold and permission questions lead with the cause and name the item by handle and title. A question set to keep waiting after its deadline still holds dispatch and stays in decisions until answered, withdrawn or superseded.
- **Simpler routing, capacity waits, branch checks and publishers.** Use `teuet route ITEM prefer:RUNTIME` to favor a runtime; hard pins warn when another runtime can take work now, and available pools go ahead of quota-waiting pools. Runs and items waiting for capacity behind live work on an online machine have no wait deadline and no longer trigger stall alerts or overdue questions, and writers and checks share the same memory threshold. Full branch suites run at most once in 24 hours when something landed, rerun only failed checks after a repair lands, and wait among item checks by age. Revising an item updates its open external change on the next approved delivery and reports duplicates to the supervisor.
- **Clearer cost, usage, quota and fleet views.** Prompt cache writes are counted on their own and can use a declared `cache_write` price rate; without one, estimates price cache writes as input and say so. Cost per confirmed item averages fully priced items and overhead uses priced runs, with coverage and missing shared spending noted. Token-waste readings rank causes by estimated US dollars when declared prices cover all measured usage, and ask the key result's supervisor once when spending outruns progress. Efficiency compares elapsed time from first worker start to first confirmation across adjacent windows, and shows the median time from landing to confirmation and how many landings still await confirmation. Status and Fleet show all reported quota windows with reset times and mark the governing window, and Fleet lists each machine's CLIs by role alongside its hosted supervisors.
- **Internal repairs.** Nodes fall back to an allowed worker line or changed-area message when commit wording is unusable, heartbeats read only pending merges, unleased rounds no longer affect recorded worker causes, and audits and finding decisions share one rule requiring a concrete delivery fault.

### Known limits

- Ordinary Git deliveries land on the working branch before checks and review finish, so unconfirmed commits can sit on that branch until a follow-up commit fixes a failure or a person cleans up a cancelled or parked item. The branch suite checks interactions after landing, and its history search can miss a failure repaired between tested commits. Publisher deliveries and irreversible items still check the result before landing.
- With several repositories, the automatic scoped Go check reports failing bases. Use required command checks to test changes that depend on more than one repository.
- A merge across several repositories publishes one target at a time. If a later target fails, earlier targets stay landed.
- The server and hosted supervisor run on Linux, macOS or WSL. Native Windows workers require Windows 11.
- Estimates use the prices declared now, including for earlier runs. Changing those prices can change past estimates. Runs recorded before v0.11.0 do not report prompt cache writes separately, and without a `cache_write` price rate estimates price cache writes as input.
- The first automatic upgrade of a hosted supervisor from v0.10.0 or earlier still changes its lease.

### Breaking

- **The target of an item is now a working branch that can hold unconfirmed commits.** If you currently release from that branch, before upgrading create an integration branch, register it with `teuet repo add --target` and name it in new items. Move your release branch yourself, to a commit whose items are confirmed and whose full checks passed.
- **Read contract 8 and extension pins.** Versioned HTTP views now report `contract_version: 8` (up from `7`). Pin unmarked extensions and runtime adapters to `v0.11.0`. The runtime handshake keeps marker `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).
- **Runtime usage.** Report cache writes in `usage.cache_write` and exclude them and cache reads from `usage.input`. If the runtime cannot separate writes, omit `cache_write` and keep them in `input`.
- **Publishers.** Find the open change by `op_id` and `target` across nodes, even if the source branch was deleted. Return the same `external_ref` when updating it, including after a goal revision.
- **Nodes refuse to start when their contract differs from the server.** Upgrade the server, command line and nodes together.
- **Removed post-merge decision, wake and question interfaces.** The coordinator decision `close_check` (with its `check_id` and `commit` fields), the wake cause `post_merge_failure` and the question `post_merge_regression:` are gone; a failure after landing is an ordinary failed check. Ledgers keep their old records readable.
- **Node leases.** Drop `CanRedeliver`. Compare the worker's result with the last delivery. `EarlierCommits` gives its commit hashes by repository when they differ from the starting commits.
  For repositories in `LandedRepoIDs`, resume at the current target tip. `DeliveryBases` gives the original base commit for each repository.
  Send those bases in the receipt's `delivery_bases` for unchanged entries. For changed entries, send the base the worker used. Without a recorded base, a delivery that needs a verifier must pass checks before landing.
- **Removed and renamed efficiency and metrics fields.** `core_object_count` is removed from `teuet metrics`, the efficiency view and documentation. `working_seconds` and `waiting_seconds` on `TokenGroup` are replaced by `item_elapsed` in `EfficiencyView` (read contract 8), where `landing_to_confirmation` holds the new measure and the `merge` part of `item_elapsed` (formerly `landing`) holds merge execution time. `unmeasured_kind_rounds` is removed from `TokenWasteShare`. The web view no longer shows cost totals per objective or the CSV and JSON download of item costs.
- **Metric definitions.** Check `metric_def_ver` before comparing releases (it goes from 4 to 7), and check `unit` on token-waste readings where `share` is a percentage of estimated cost for `usd` or of tokens for `tokens`. The first-pass rate now counts the first delivery of every goal revision (excluding deliveries still awaiting a result), recording a failed check or rejection at once as a miss even if the goal is later edited. A rule comparison counts a landed delivery that then fails as a problem, and rejections made with reviewer repairs count as rejected in wasted tokens.
- **Invitations expire after 24 hours.** Every invitation now expires after 24 hours, including tokens from `teuet token mint --invite` and unused invitations made before v0.11.0. Nobody else can invite a name that is already a member.

### Upgrade from v0.10.0

SQLite and Postgres go from schema `202612281801` to `202612301300`. The new migrations in both `internal/store/migrations` and `internal/store/pgmigrations` are:

| Schema | Migration |
| --- | --- |
| `202612301200` | `202612301200_cache_write_tokens.sql` — add `cache_write_tokens` column to `runs` |
| `202612301300` | `202612301300_side_effect_merge_probes.sql` — add `side_effects_merge_probes` index for pending merge probes |

Before migrating a SQLite ledger, the v0.11.0 server keeps a copy beside it (`ledger.sqlite.before-upgrade-v<N>`) and refuses to migrate without one, keeping the two newest copies. A Postgres ledger has no automatic copy; step 2 covers its backup.

1. **Prepare release branches if needed.** If you release directly from an item target branch, set up a separate integration branch before starting v0.11.0.
2. **Stop nodes and hosted supervisors, then the server.** Stop worker and supervisor services (`teuet node service uninstall` and `teuet node service uninstall --host-l3`) or foreground processes while the server is still running so active runs finish and report. Uninstalling the supervisor service ends its hosted session. Stop any standalone `teuet deadman`, then stop the server (for Postgres, every server that uses the ledger). For Postgres, dump the stopped primary with `pg_dump -Fc`, check it by restoring into an empty database, and note the tips of target branches.
3. **Install v0.11.0 everywhere.** Update the server, nodes, hosted supervisors, command line and bundled runtime adapters. See [Setup](docs/SETUP.md) for installation commands.
4. **Start the v0.11.0 server first.** Startup applies the migrations; for SQLite, `teuet serve` prints the old and new schema versions and the backup path. Check that `GET /healthz` reports `"contract_version":8`.
5. **Start the upgraded nodes and hosted supervisors.** Restart foreground processes. Reinstall services with `teuet node service install` for workers and `teuet node service install --host-l3` for hosted supervisors.
   Run `teuet version`, `teuet node doctor`, `teuet status --all` and `teuet team` to verify health. To price prompt cache writes separately, add `"cache_write"` to a model's `price` object in `node.json`.

**To go back to v0.10.0:** stop the nodes and hosted supervisors, then stop every server that uses the ledger, and reinstall v0.10.0 everywhere. The v0.10.0 server refuses the migrated schema. For SQLite, move `ledger.sqlite` and any `ledger.sqlite-wal` and `ledger.sqlite-shm` files aside, then copy the `ledger.sqlite.before-upgrade-v<N>` file named at startup into place as `ledger.sqlite` with mode `0600`. For Postgres, restore your manual dump into a new empty database, never into the migrated one, and start the v0.10.0 server with its address and the same home and artifacts. Start the v0.10.0 server first. Restoring a backup disboxs ledger changes recorded after it, and does not take back Git commits or anything published outside that landed after the backup. Compare target branch tips with the ones noted at backup and settle later landings before starting the old workers. Then restart foreground nodes and supervisors. Reinstall services with `teuet node service install` and `teuet node service install --host-l3` as applicable.

## [0.10.0] - 2026-12-29

### What changes for you

- **See what an item cost.** Teuet uses measured dollar amounts when available. Otherwise it estimates cost from recorded input, cache-read and output tokens at each model's declared prices. The item and efficiency views label estimates. If recorded usage cannot be priced, the cost is unavailable and the view says why.
- **Run delivery checks before handing in work.** The worker brief lists the item's acceptance checks and the commands it can run. For a single-repository Go delivery with pre-merge verification, it also gives `teuet scoped-test <target-commit>` to run the same selection of affected packages from the worker's checkout.
- **Send lasting outside check failures back to the delivery worker.** A publisher can report a check that failed again on the delivered commit and is not failing on the target branch. Teuet prefers to resume the same worker session and leaves the published change open. A check that passes on retry causes no rework.
- **Keep a live hosted supervisor session when the host restarts.** The host marks its own tmux session and finds it again by that mark. This also works with older tmux versions such as 3.1c.
- **See when only the supervisor is online.** Its node stays visible as supervisor-only. A stopped worker that held work still raises a lost-worker alert.
- **Keep review after a failed base check.** A small delivery still needs approval if one required `fail_on_base` check failed, even when another passed in the same run and the failed check later passes on retry.
- **See deadlines for system waits.** Status and the item page show the wait deadline when known. An overdue system wait can ask the supervisor, and an idle hosted supervisor gets reminders about blocking questions.
- **Send a conflict found by a scoped retry back to work.** If a newer target conflicts with the delivery, the worker gets the conflicting files. The earlier approval stays in the item's history.

### Known limits

- Required checks for a Git merge cover the delivery before rebase. The branch suite checks interactions after landing, and its history search can miss a failure repaired between tested commits. Publisher deliveries still check the published result before confirmation.
- With several repositories, the automatic scoped Go check reports failing bases. Use required command checks to test changes that depend on more than one repository.
- A merge across several repositories publishes one target at a time. If a later target fails, earlier targets stay landed.
- The server and hosted supervisor run on Linux, macOS or WSL. Native Windows workers require Windows 11.
- Estimates use the prices declared now, including for earlier runs. Changing those prices can change past estimates.

### Breaking

There are no breaking changes, and the server, command line and nodes should be upgraded together.

### Upgrade from v0.9.0

The SQLite and Postgres schema stays at `202612281801`. Rolling back to v0.9.0 needs no ledger restore.

1. Stop the workers and hosted supervisors, then stop the server. Install v0.10.0 on the server and each node, and update the command line and runtime adapters. See [Setup](docs/SETUP.md) for installation commands.
2. To enable estimates, find the runtime in the `runtimes` list in `node.json` and add `price` to an entry in its `models` list. Set all three rates in US dollars per million tokens. For example, a model entry can be `{"name":"example-model","price":{"input":2,"cache_read":0.2,"output":10}}`. Keep any existing routing `cost` in the same entry.
3. Start the v0.10.0 server first, then start the upgraded workers and hosted supervisors. Run `teuet version` to check the installed release.

## [0.9.0] - 2026-12-29

### What changes for you

- **A checked and reviewed Git delivery can land without another check run.** The node rebases it onto the current target and updates the branch. If the target moves during the merge, the node retries the rebase and keeps the passed checks and review.
- **A temporary merge failure keeps the delivery.** The node tries again with a delay and keeps the passed checks and review. If the remote refuses the push or the credential lacks permission, fix the cause and choose `retry` to continue with the same delivery. A Git conflict sends the item back with the conflicting files.
- **Required command checks go before delivery review.** Reviewers see the results and failure output. A scoped Go check waiting only for a red base can let review proceed. After a check fails on an approved delivery, the next review prefers a stronger available reviewer until an approved delivery passes its checks. A review limited to conflict resolution keeps its usual tier.
- **A check that passes on its second run counts as a pass.** Required checks retry by default. Use `"final": true` in a command check to make its first conclusive failure count. Scoped Go checks retry named failures and compare them with the base. The receipt shows new failures, failures already on the base and failures that did not repeat.
- **A red base can hold a completed scoped check.** When the base alone prevents a verdict, passed checks and the review stay in place. The scoped check runs again when the target advances beyond the recorded comparison base. The wait uses no item budget. If the branch stays put, the supervisor sees the wait.
- **Repeated checks without a verdict ask the supervisor.** Two inconclusive results with the same evidence open a question. If the results keep differing, three inconclusive rounds lead to a node wait and one delayed retry before escalation. The item pauses checks and review while the question is open. The supervisor can retry, and the owner can revise acceptance or park the item. Red-base waits follow branch movement. A second scoped Go timeout tells the supervisor which tests were still running. If the same test was running at both time limits, the check fails.
- **An unchanged patch can be checked again.** After a failed required check, a clean correction at the same commit can rerun the failed checks once. The supervisor can also choose `rerun_check` where offered. If a failed or missing required check sent the patch back and the worker returns it on a strictly newer target base, it counts as a new delivery. Required checks run on the new commit, and any applicable approval carries over.
- **The branch suite checks what landed.** Where full-suite scripts are configured, the next full suite after a green run starts after ten new merges or 15 minutes without another merge. A pending merge after a red or inconclusive suite makes it due immediately. Shared Git branches count even when the registered checkout has no matching local branch. A Go delivery that lands at a different commit from the one checked also gets a short pass. It compiles the module and runs added or changed tests. A queued branch check gets the next available check place.
- **Branch checks can reopen the item that broke the branch.** Short and full passes retry failures before tracing them to recorded merges. The owner gets the failing output when the suite proves which merge broke the branch. The repair starts from the current target. If the suite cannot prove a culprit, it says why. Later runs report only newly seen failures, and a green full suite notifies affected owners.
- **Leave a message without stopping a delivery.** Messages sent with `teuet say` stay visible in Confirm and in `teuet dossier show` while checks, review and merge continue. Use `teuet say --rework` to take the delivery back.
- **See what is running and why something is waiting.** `teuet status` and `teuet show` put live runs and waits first. Filing an item or changing its routing warns when no registered candidate can take a step, names the rule, and shows how to change it.
- **Nodes adjust starts to machine load.** Memory headroom uses measured peaks by repository and role, plus each live run's recent use. CPU or memory pressure can hold new starts while work in progress continues. Checks share CPU capacity. `concurrency` caps writers, and `verifier_concurrency` caps verifier runs and their parallel commands. Automatic admission uses a ceiling of two where host memory or CPU pressure readings are unavailable.
- **Reserve named resources for local commands.** Give each resource a number of places in the `resources` map in `node.json`. Use `teuet use NAME[:COUNT] -- COMMAND` to hold places until the command exits. When a resource is full and a run is waiting for it, another eligible writer can go first without costing the waiting writer its queue position.
- **See resource costs and shortages.** Status and the supervisor brief show capacity waits and estimate how many writers the remaining pool quota can sustain until reset. `teuet efficiency` reports CPU time, peak memory and time spent waiting by cause. Missing measurements show a reason.
- **Measure wasted tokens as one daily share per person.** Each token counts at most once across idle command polling, long histories, repeated or unfinished rounds, unusually costly runs and hosted supervisor overhead. The share and its largest contributors appear in `teuet efficiency`. An alert opens above 15% of recorded tokens when at least five worker or reviewer rounds finished in the last 24 hours. Use `teuet ask answer --alert ID` to answer it.
- **Judge a token-waste fix after it lands.** Link the fix with `--item ITEM` when answering `changed`. The first full day after landing must show less waste without a higher share of repeated rounds or problems found after merge. The comparison uses the day before the answer, or the day before landing if the fix was already on the target. The alert reopens if the comparison fails or lacks evidence. Without a linked item, only waste is compared, starting from the answer.
- **The weekly blind draw is capped at five items.** The draw uses items confirmed in the last complete UTC week. The default is 5%, with at least one when there are eligible items. Earlier draws keep their selections. Items under a key result with its own recheck rate are drawn separately when they close.

### Known limits

- Required checks for a Git merge cover the delivery before rebase. The branch suite checks interactions after landing, and its history search can miss a failure repaired between tested commits. Publisher deliveries still check the published result before confirmation.
- With several repositories, the automatic scoped Go check reports failing bases. Use required command checks to test changes that depend on more than one repository.
- A merge across several repositories publishes one target at a time. If a later target fails, earlier targets stay landed.
- The server and hosted supervisor run on Linux, macOS or WSL. Native Windows workers require Windows 11.

### Breaking

- **Upgrade the server, command line and nodes together.** Start the new server first, then the upgraded nodes immediately after it. Keep old nodes stopped so none can take a merge in between. Versioned HTTP views now report `contract_version: 7`. Pin unmarked extension contracts to v0.9.0. The runtime handshake still uses `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).
- **Git merges no longer use the installed branch protection hook or the member preference `authorization_prefs.protected_merge`.** Drop `protected_merge` from member settings. Use Git branch permissions or remote branch protection for branch access, and required checks and review for delivery gates. `teuet join --install-hooks` is still accepted and can be dropped from scripts. The merge node restores the earlier hook setup when it next merges in that checkout.
- **Node clients must use the new merge fields.** Send `Publish.NewOID` for the candidate and guard the branch update against the observed tip. On retry after a refused ref update, send the previous candidate as `Publish.NotAppliedOID`. Drop `Publish.OldOID` from the permission request and `Conflict` from the result request. For an actual rebase conflict, send `Reason: "rebase_conflict"` and `ConflictPaths`. For a Go delivery replayed at landing, report its common ancestor with the landed commit in `GoLandingBase`. Merge briefs carry one delivery or a `Repositories` array of deliveries, each with its commit and target.
- **Verifier clients should use the delivery and its target.** The lease no longer supplies `main_head`, `replay` or `scoped_base`. Compare against the target merge base on the first run. A retry after a red base can carry `scoped_retry` with the target commit and the previous comparison base. Report the base used for comparison in `ScopedBase`. Read required checks from the item.
- **Read delivery checks and merge history through the item.** Use `side_effects` for merge history, `probe_commits` for tested commits and `probe_failures` for check failures. Audit history stays readable.
- **Late messages need explicit rework.** Scripts that used `teuet say` or a live note sent through the API to take back a delivery must pass `--rework` or set `payload.rework: true`, respectively.

Existing v0.8.0 commands, `node.json` keys and HTTP routes remain accepted. Review node concurrency settings before restarting. A configured `concurrency` limit now applies to writers.

### Upgrade from v0.8.0

SQLite and Postgres go from schema `202612241907` to `202612281801` with
`202612281801_token_waste_alert_history.sql` as the last migration.
The new migrations in order are:

| Schema | Migration |
| --- | --- |
| `202612260004` | Index item path claims |
| `202612260057` | Index item decisions and their replacements |
| `202612260109` | Index terms for recall |
| `202612260140` | Store scoped check timeouts |
| `202612260835` | Store whether an item asks for design first |
| `202612270231` | Store check progress |
| `202612270830` | Store model step usage |
| `202612271001` | Store answers to alerts |
| `202612271610` | Move old merge records into item history |
| `202612271704` | Release old merge holds |
| `202612271720` | Store run resource measurements and index run endings and wait starts |
| `202612281200` | Fill in repository IDs for past runs where known and index measured memory peaks |
| `202612281800` | Fill in and index the queue partition for coordinator wakes |
| `202612281801` | Index alert history, accepted waste causes and audit events by time |

1. **Back up the ledger first.** For SQLite, run `teuet ledger backup --to DIR` and `teuet ledger verify DIR` with the v0.8.0 binary. Use a new backup directory or one with mode `0700`. For Postgres, take a custom-format dump with `pg_dump -Fc` and verify it by restoring to a separate empty database. Keep a copy of each `node.json`.
2. **Stop the workers and hosted supervisors, then the server.** Use `teuet node service uninstall` for worker services and add `--host-l3` for supervisor services. For foreground processes, stop them and let any active runs finish. Stop any standalone `teuet deadman`. Take and verify a final backup with the server stopped to include all writes before the upgrade.
3. **Install v0.9.0 everywhere.** Replace the server, CLI, workers, supervisor hosts and bundled runtime adapters. For Linux, macOS and WSL, use the versioned installer below. On Windows 11, download the installer and run `.\install.ps1 -Version v0.9.0` as shown in [Windows setup](docs/SETUP.md#windows-11-worker).

   ```sh
   curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh -s -- --version v0.9.0
   ```

4. **Start the v0.9.0 server first.** Use your usual server command and settings. Startup applies the migrations. Check that `GET /healthz` reports `"contract_version":7`, then start the upgraded workers and hosted supervisors immediately. For services, use `teuet node service install` and `teuet node service install --host-l3`, respectively.
5. **Check the upgrade.** Run `teuet version` on every machine, `teuet node doctor` on each worker, and `teuet status --all --json` and `teuet l3 status` to check node, pool and supervisor health.

**The way back is the v0.8.0 backup.** The v0.8.0 server refuses the migrated ledger. Stop the nodes and server, reinstall v0.8.0 everywhere, and restore the backup. For SQLite, move the migrated `ledger.sqlite` and any `-wal` and `-shm` files aside before copying the verified snapshot to `ledger.sqlite` with mode `0600`. For Postgres, restore the dump into an empty database and point the server at it. Start the server before the v0.8.0 nodes. The restored ledger contains writes only through the backup.

### Fixed

- A duplicate hosted supervisor is refused locally. A host that shuts down cleanly releases its lease so the next host can resume the session.
- Workers stop asking for new runs while draining. The drain waits for the run wall limit and leaves time to report the result.
- A clean worker exit delivers the Git-visible work left in its checkout. The node keeps existing commits and uses the repository's Git identity to commit remaining changes. If the identity or a usable message is missing, it leaves the work in the checkout and reports the problem. A resumed checkout that only replays an earlier patch no longer creates a duplicate delivery.
- A conflict-only review looks at the changes made to resolve the conflict when the earlier review still applies. The item keeps the earlier review in its history.
- Windows workers retry transient failures when starting Git. The native Windows check runner reruns failing tests in isolation to see whether they fail again.
- Worker heartbeats preserve live leases during ledger writer stalls. During automatic upgrade, the old node can keep taking work until its replacement is ready.
- Coordinator work can use another pool when one is fully reserved. Stored coordinator decisions redact secrets in finding reasons and evidence as well as the brief.
- Truncated Go check output keeps failed test names and package results where possible. A retry uses the full scope if the output cannot identify all the failures.
- Local metrics reads use the configured Postgres replica. Item status reads focus on the item and its dependencies. Routine ledger maintenance holds the writer for less work.
- The bundled Grok adapter preserves live progress and partial answers when the runtime streams fragments.

### Changed

- Independent checks can run in parallel in separate checkouts. Disposable checkouts and temporary files stay in the verifier's run directory and are removed with it. Run each check's outputs into its own directory or an independent destination.
- Continued work, including rework and conflict resolution, gets priority over new worker runs where both can use the same available capacity.
- Merge dependencies wait for the upstream item's current delivery. Rework briefs include the question that led to rework and the reason given in the answer.
- Recall uses specific paths and names from the item and later messages to find earlier conclusions. Common words carry less weight.
- Usage reports show tokens by model call where measured. The first sweep resolves alerts from the old token-waste rules and keeps their answers in history.

## [0.8.0] - 2026-12-26

### What changes for you

- **Join a team with a native Windows 11 worker.** It can take an item, write changes, run checks, deliver and merge. Run the server and hosted supervisor in WSL or on another machine. Use `install.ps1` to verify and install the x64 or Arm64 release ZIP, then join from the worker's own Windows checkout. Install the per-user logon service with `teuet node service install`. Use `teuet node upgrade --to VERSION` and `teuet node upgrade --rollback` to manage the worker and bundled adapters. See [Windows setup](docs/SETUP.md#windows-11-worker).
- **See what a merge is waiting for.** Status, item details, the web views and the supervisor brief identify the preceding merge when known. A failed merge shows the recorded reason.

### Known limits

- The server and hosted supervisor do not run natively on Windows. Windows 10 is unsupported.
- A fresh round on Windows copies the repository's Git history. Allow disk space for each new copy.

### Breaking

- **Unknown keys inside `node.json` runtime entries now cause the file to be refused.** Fix or remove any extra keys in `runtimes` before starting 0.8.0. For example, change `resreve` to `reserve` if you intended to set a quota reserve. Run `teuet node doctor` to find invalid keys.
- **Extension contracts are pinned to v0.8.0.** The runtime handshake still uses `1.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

No v0.7.0 command, option, supported settings key, HTTP route or JSON field was removed or renamed.

### Upgrade from v0.7.0

There are no new database migrations. SQLite and Postgres stay at schema `202612241907`.

1. **Back up the server ledger and each `node.json`.** For SQLite, use `teuet ledger backup --to DIR` and `teuet ledger verify DIR`. The backup directory must be new or have mode `0700`. For Postgres, use `pg_dump` and check the dump.
2. **Stop the workers and hosted supervisors, then the server.** Use `teuet node service uninstall` for a worker service and `teuet node service uninstall --host-l3` for a hosted supervisor service. Allow up to 75 minutes for worker runs to drain. Stop any standalone `teuet deadman` as well. Take the final ledger backup with the server stopped if you need all writes up to the upgrade.
3. **Fix extra keys in `node.json` runtime entries and install v0.8.0** on the server, workers, supervisor hosts and command lines. Update the bundled runtime adapters with the workers.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh -s -- --version v0.8.0
   ```

4. **Start the server, then the workers and supervisors.** For services, use `teuet node service install` and `teuet node service install --host-l3`, respectively. Follow [Windows setup](docs/SETUP.md#windows-11-worker) to add a native worker.
5. **Check the upgrade.** `teuet version` prints `v0.8.0` and the server's `GET /healthz` reports `"contract_version":6`. Run `teuet node doctor` on workers and check node and pool health with `teuet status --all --json`. Use `teuet l3 status` to check the supervisor.

**The way back.** Stop the services and server as above, reinstall v0.7.0 and restart the server, then the workers and supervisors on their supported platforms. The older server can open the current ledger. To disbox writes since the upgrade, restore the backup with the server stopped. Move the current SQLite file and any `-wal` and `-shm` files aside before restoring `ledger.sqlite` with mode `0600`, or restore the Postgres dump. Keep native Windows workers stopped and update any pending item's routing that requires `windows` before resuming it on another platform.

### Fixed

- Workers recognize a successful Codex sign-in status even when a warning appears first.
- A busy disk no longer delays lease heartbeats while the node scans repository usage. Standalone workers still check repository hooks on their normal schedule, and the node reports a missing checkout when it sees it during an external-change scan.
- Hosted supervisors receive long messages over as many bounded wakes as needed. An automatic node upgrade reports installation failures to the owner and restores the previous binary and adapters if the replacement fails to start or report in.
- A branch bound to an item delivers the eligible new tip from that item's repository. Repeated item folds keep earlier attempts and runs in history.
- When an item moves to a new owner, a question shared with other items gets a separate copy for the transferred item. A revised goal can proceed without answering a regression question about its superseded delivery.
- Policy rollback preserves the current checks on personal rules. Audit findings about behavior survive citations to requirements, and rewritten reviewer rules reach a reviewer from another vendor.
- Windows workers end whole command trees, launch npm-installed agents and use the shell from Git for Windows for existing shell checks. Deliveries preserve file bytes and executable modes, cleanup retries when files are busy, and an idle worker can start one run with 2 GiB available.

### Changed

- Windows nodes register the `windows` capability automatically. Workers, verifiers and merges use those nodes only for items that request it. File those items with `teuet do --capability windows`. If the repository is served only by Windows nodes, `teuet do` and `teuet status` show the routing command to update an existing item. Review and audit ignore this capability.
- On the same filesystem outside Windows, stock adapters and local checks can share Git objects across round directories, saving disk space. Custom runtime commands and wrappers keep their own copies.
- SQLite sweeps and status views write far less temporary data when reading audit history.
- A [disposable Windows trial](docs/SPEC.md#83-leases-and-fencing-epochs) walks through joining, delivery, merge, interrupted-run cleanup, upgrade and rollback using a separate node home.
- SQLite sweeps and status views write far less to disk when reading audit history.
- Plain required checks now reuse recorded passes in the combined test before a merge and across the post-merge check on the same tree.
- Failed batch checks now name verified culprit merges and send their owners one linked notice per affected item.

## [0.7.0] - 2026-12-26

### What changes for you

- **Hosted supervisors compact only at a safe point when it pays.** Compaction (and `rotate`) now requires an idle session after a `--ready` journal save (valid only until the session works again, with no reminder code) and cache-read payback reckoned from session usage and the vendor runtime adapter's cache write-to-read ratio (including 1-hour ephemeral writes when reported), with the 12% nearly-full warning as the only exception. The 35% soft threshold and `host_l3.context_remind_tokens` are removed.
- **The owner's later directions stand over the goal.** If the owner or their supervisor acting for them gives a reason with `continue` or `reject` after the goal was written, both briefs include it. The author and reviewer follow it where it differs from the goal. A reviewer's rejection stays an objection.
- **A supervisor cannot pass its own report.** Its approval replaces the review of a report only when L0 recorded that a node started the run that delivered it, in a session other than the supervisor's; otherwise the review stays and `teuet approve` says why.
- **Tokens per confirmed item now also breaks down by task type.** `teuet efficiency` (text and JSON) and the web Efficiency view show mean and median confirmed tokens per task type alongside the overall total, and the default supervisor guide in [docs/L3.md](docs/L3.md#how-to-hand-out-work) is tightened to five steps.

### Breaking

- **`host_l3.context_remind_tokens` is removed from `node.json`.** Delete `context_remind_tokens` from `host_l3` in `node.json` on every hosted-supervisor machine before starting 0.7.0; configurations that still hold it are refused.
- **Unmarked extension contracts** are now tested against `v0.7.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

No 0.6.0 CLI command, option, HTTP route, JSON field, or other `node.json` key was removed or renamed. Versioned views stay at `contract_version: 6` (with new optional `by_task_type` on `token_report.confirmed` in `EfficiencyView`, and optional `cache_write_read_ratio` and `cache_write_read_ratio_1h` on runtime adapter handshakes), and there are no new database migrations.

### Upgrade from v0.6.0

Works for both SQLite and Postgres ledgers; 0.7.0 adds no database migrations.

1. **Back up the ledger** on the server and check the copy. For SQLite, the backup directory must be new or have mode `0700`; for Postgres, use `pg_dump`. Keep a copy of each `node.json` too.

   ```sh
   teuet ledger backup --to /path/to/backups
   teuet ledger verify /path/to/backups
   ```

   What happens after the backup is missing on the way back. Take it again after step 2 to lose nothing; it also works while the server is stopped.
2. **Stop every node and every host, then the server.** For a service: `teuet node service uninstall`, and with `--host-l3` for the host of a supervisor. A node finishes its runs first, which can take up to 75 minutes. Items may stay open. Also stop a standalone `teuet deadman` if one is running.
3. **Remove `context_remind_tokens` from `host_l3` in `node.json`** on any machine that sets it; 0.7.0 refuses the file otherwise.
4. **Install 0.7.0 on every machine**: server, nodes (with their runtime adapters), hosts and command lines.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh -s -- --version v0.7.0
   ```

5. **Start the server.** There are no new migrations: both SQLite and Postgres stay at schema `202612241907`.
6. **Start the nodes, then the hosts**: `teuet node service install`, and with `--host-l3`, or the command you use.
7. **See that it worked.** `teuet version` prints `v0.7.0` on every machine, and `GET /healthz` of the server answers `"contract_version":6`. Run `teuet status --all --json` and check `status` for open items, `nodes` for health and `pools` for registered runtime pools. `teuet node doctor` checks a node, and `teuet l3 status` shows the supervisor's lease, runtime, host, and any reported problem.

**The way back.** Stop everything as in step 2 and install 0.6.0 everywhere (`--version v0.6.0`). Because 0.7.0 adds no migrations, 0.6.0 can open the ledger as it is. To disbox changes made after the upgrade, in the home of the server move `ledger.sqlite` (and, if they exist, `ledger.sqlite-wal` and `ledger.sqlite-shm`) away and copy the backed-up `.sqlite` file there as `ledger.sqlite` with mode `0600` (or restore the Postgres dump), leaving `cas` as it is. Restore the backed-up `node.json` if you want `context_remind_tokens` back. Start the server, then the nodes and hosts.

### Fixed

- The `grok` runtime adapter joins consecutive streamed text pieces verbatim and flushes buffered text on errors or cut-off streams, so its reviews and audits are read instead of split across lines. Live progress shows readable lines or chunks as the text arrives.
- A failed combined test raises the reviewer tier only while it is the latest combined-test result on that approved delivery; a later pass on the same commit clears the failure.
- Closed items drop from open `upstream_changed` alerts (and single-item `token_waste` alerts resolve on close), and an item waiting on an earlier external change with a newer goal or delivery now says so.
- Transient errors during a local merge's publish fence check are retried instead of leaving the publish outcome unknown and stranding a foreground follower.

### Changed

- Login and quota alerts from a failing run now go to the owner of the node that ran it rather than the owner of the item (falling back to the item's owner when the node has none).
- A second rework no longer starts an audit; audits at half of the budget, at delivery, and by random sample stay. Stored runs with the earlier `second_rework` trigger remain readable.

## [0.6.0] - 2026-12-25

### What changes for you

- **An unconfigured runtime picks models by difficulty.** The built-in adapters offer `low`, `mid` and `strong` model and effort profiles for easier to harder work. Tiers may share a model or price. The node can skip a default reported as an unknown model and still use the others.
- **Every supervisor gets the short guide on handing out work.** Hosted and standalone briefs carry the default guidance from [docs/L3.md](docs/L3.md#how-to-hand-out-work) — including settling the goal first and grouping small related changes into one item — while a local `l3-guidance-<member>.md` file still wins over it.
- **Your supervisor gets news when there is something to act on.** The host retries a tmux wake that stays in the input line and reports failure if it cannot submit it. Teuet groups routine closings while other items are open and sends news at once when the last item closes. An open decision no longer wakes the supervisor again just for token counts, percentages, ages, display order or its own steer, park or journal write. New questions, changed options, answers by others and passed deadlines still wake it.
- **Move a SQLite ledger to Postgres without starting over.** `teuet ledger move --pg DSN` copies a stopped SQLite ledger into an empty Postgres database and compares every table; `teuet ledger compare --pg DSN` repeats the comparison ([steps](docs/DEPLOY.md#21-moving-a-sqlite-ledger-to-postgres)).
- **A supervisor's approval can replace the review of a report.** With an `acceptance` grant, `teuet approve` can mark an eligible worker report "seen by the L3, no separate review". It must be the current delivery and either a file bundle or a commit that only changes individual files named in `paths_hint` at filing with `--task-type report`. Required checks still apply. If review stays, the answer says why.
- **Joining a second home and diagnosing refusals are clear.** When the server refuses `teuet join`, it prints the reason and what to do instead of asking to repeat the invitation, clears the staged join state, and the docs show joining a second home with the member's own `human.token`.

### Breaking

- **Runtime adapter handshakes replace `default_model` with `default_models`.** Where a 0.5.0 adapter emitted `"default_model":{...}`, it must now emit `"default_models":[...]` with at most one entry each for `low`, `mid` and `strong`, each shaped `{"model":"<cli-model>","effort":"<level>","tier":"low|mid|strong","cost":<cents>}` (`model` non-empty, `effort` and non-negative `cost` optional; `cost` is US cents per million tokens). Adapters that still emit `default_model` have that field ignored when `node.json` omits `models`. `probe` requests may also carry an optional `effort` string. Upgrade built-in adapters (`claude`, `codex`, `agy`, `grok`) together with `teuet` on every node.
- **Unmarked extension contracts** are now tested against `v0.6.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

No 0.5.0 CLI command, option, `node.json` key, HTTP route, or JSON field was removed or renamed. Versioned views stay at `contract_version: 6` (with new optional fields `guidance` on `L3Brief`, and `seen_by_l3` and outcome kind `seen` on `DossierView`), and there are no new database migrations.

### Upgrade from v0.5.0

Works for both SQLite and Postgres ledgers; 0.6.0 adds no database migrations.

1. **Back up the ledger** on the server and check the copy. For SQLite, the backup directory must be new or have mode `0700`; for Postgres, use `pg_dump`. Keep a copy of each `node.json` too.

   ```sh
   teuet ledger backup --to /path/to/backups
   teuet ledger verify /path/to/backups
   ```

   What happens after the backup is missing on the way back. Take it again after step 2 to lose nothing; it also works while the server is stopped.
2. **Stop every node and every host, then the server.** For a service: `teuet node service uninstall`, and with `--host-l3` for the host of a supervisor. A node finishes its runs first, which can take up to 75 minutes. Items may stay open. Also stop a standalone `teuet deadman` if one is running.
3. **Install 0.6.0 on every machine**: server, nodes (with their runtime adapters), hosts and command lines.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh -s -- --version v0.6.0
   ```

4. **Start the server.** There are no new migrations: both SQLite and Postgres stay at schema `202612241907`.
5. **Start the nodes, then the hosts**: `teuet node service install`, and with `--host-l3`, or the command you use.
   If v0.5.0 filled in a runtime's model settings at join, remove the saved `models` and `model_capabilities` from that runtime in `node.json` before starting the node to use the new defaults. Keep any model settings you chose.
6. **See that it worked.** `teuet version` prints `v0.6.0` on every machine, and `GET /healthz` of the server answers `"contract_version":6`. Run `teuet status --all --json` and check `status` for open items, `nodes` for health and `pools` for registered runtime pools. The node has a `run_limit` when available. `teuet node doctor` checks a node, and `teuet l3 status` shows the session of a supervisor.

**The way back.** Stop everything as in step 2 and install 0.5.0 everywhere (`--version v0.5.0`). Because 0.6.0 adds no migrations, 0.5.0 can open the ledger as it is. To disbox changes made after the upgrade, in the home of the server move `ledger.sqlite` (and, if they exist, `ledger.sqlite-wal` and `ledger.sqlite-shm`) away and copy the backed-up `.sqlite` file there as `ledger.sqlite` with mode `0600` (or restore the Postgres dump), leaving `cas` as it is. Start the server, then the nodes and hosts.

In an empty home on Linux, the published v0.5.0 binaries and a build of main were used to rehearse the SQLite upgrade.
Both live and stopped-server backups passed verification (schema v32). After restart, health reported contract version 6, no new migrations ran (`schema_migrations` stayed at 32 entries, max `202612241907`), and the restarted foreground worker node qualified its runtime and reported its pool.
`teuet dossier show` found the original item under its existing ID, and the upgraded server accepted and showed a second item.
After stopping the upgraded server, v0.5.0 opened the ledger directly and read the original item, and also read it after restoring the stopped-server backup.
The rehearsal used a foreground worker node without a hosted supervisor and checked item creation and reads.

### Fixed

- Questions an older version left open about a sign-in, a session or a node, with "acknowledge" as the only answer, now go away with their cause.
- With `isolate_user_config`, runs with agy no longer load the owner's instructions, skills, extensions and MCP servers; sign-in and saved sessions stay usable.
- The fake publisher writes state files atomically and retries file locks interrupted by signals, so stopping a node mid-query no longer leaves a truncated state file.

### Changed

- Status, brief, and news lines for a Key Result with no remaining work name `teuet kr close <id>`.
- The Claude runtime adapter's default models use the `haiku`, `sonnet`, and `opus` CLI aliases so each tier tracks the current model in its family.
- When a required check was wrong and is repaired, `rerun_check` on the question about it checks the delivered commit again without a worker; a correction that ends without a new commit does so by itself, once per commit.
- The reminder about a cheaper worker model compares the median cost of finished items, rework and review included, and only items under the same policy version; the first-pass rate no longer decides.
- The attention list of your supervisor says in one line per runtime which items it restricted to a runtime without quota while another could take them, with the commands that lift this; restrictions a person made are left out.
- A reviewer brief asks to name a changed file in the conclusion; if a complete review names none, the node asks the same session once before failing the run.
- A refused relayed or delegated verdict says what is missing and what to do instead, and the help of `teuet route` says that the single entry `none` removes all entries.
- A release is no longer held when GitHub has no macOS machine for its test; the run then warns that macOS was not checked, while a failed test still holds it.

## [0.5.0] - 2026-12-25

### What changes for you

- **`continue` on a question about review comments brings exactly one rework.** The author reads the reviewer's reason for each comment you were asked about, and the reason you gave with the answer.
- **What waits for you is one list.** `teuet status`, the web pages and the brief of your supervisor show the same lines. What needs somebody else stands under "waiting" with their name.
- **You are asked only where there is a choice.** What could only be acknowledged is now an alert, and it goes away with its cause.
- **Your supervisor no longer misses news.** The host wakes the session when it is idle and something is unread, with everything in one message, and after every compaction.
- **A run leaves nothing behind.** Its temporary files and all processes it started end with it.
- **Less comes back to you, and less starts from nothing.** A review no longer returns work for the wording of a report, a closed item is reopened only for a fault of the product, and returned work goes on in its last session when that is still fresh.
- **You see what a supervisor costs.** `teuet show` sets its tokens for an item beside those of the workers, and one alert says when they pass 30 percent.
- **One outage gives one message.** `teuet deadman`, or a node with `deadman_notifier`, reports from another machine that the server is gone, once and not again and again.

### Breaking

In short:

- A Postgres ledger made by 0.4.0 is not converted.
- The bucket of an S3 store is part of `--cas-url`.
- The dead-man watcher has fewer options and other JSON, and `--bind-im` of an earlier join has to be set again.
- Each member has one supervisor, known by the ID of the member, and the restricted kind is gone.
- What waits for a member has one form in all views, and versioned views have `contract_version: 6`.
- A question whose only answer is "acknowledge" no longer exists.
- Commits made outside teuet are no longer collected for somebody to claim.
- Aliases, the emergency flag, the external snapshot and the cold-start gate of audit lenses are gone.
- Server, nodes, hosts and command lines have to be upgraded together.

No stored row is dropped by any of this.

**What you have to do**

- **Postgres:** `--pg`, `--pg-replica`, `TEUET_PG` and `TEUET_PG_REPLICA` stay, but the server refuses a Postgres ledger made by 0.4.0. Give it a new, empty database, or stay on 0.4.0.
- **S3:** replace `--s3-bucket team --s3-prefix teuet` with `--cas-url s3://team/teuet`. The other `--s3-*` options and the `AWS_*` variables stay, and the objects are found where they are.
- **Dead-man watcher:** `teuet join --bind-im` of 0.4.0 wrote the command to `remote.json`, which is no longer read. Set `deadman_notifier` in `node.json`; a new join with `--bind-im` does that. The command gets no `recipient`, so it needs a destination of its own.
- **Tokens made with `--headless-l3` now have all rights of the supervisor.** List them with `teuet token list` before the upgrade, where their scope says `headless_l3`, and end those you do not want with `teuet token revoke`. Other supervisors go on with their token, items and grants.
- **HTTP clients** have to expect `contract_version: 6` and must not send fields that are gone, because a request with an unknown field is refused. A 0.4.0 command line cannot read the views of a 0.5.0 server.
- **Emergency objectives** now go by their priority: set it with `teuet objective priority`.

**Commands and options**

| Gone or changed | Use now |
|---|---|
| `serve`, `watch`: `--s3-bucket`, `--s3-prefix` | `--cas-url s3://BUCKET[/PREFIX]` |
| `deadman`: `--schedule`, `--grace`, `--period`, `--addressee` | none; it reports when no daily digest was delivered for 25 hours |
| `join`, `member set`, `token mint`: `--headless-l3` | none |
| `join --l3` | none; the supervisor has the ID of its member |
| `token mint --kind l3 --principal NAME` | leave out `--principal`; another name than the member is refused |
| `grant add --grantee` with the name of a supervisor | the member |
| `claim`, `unclaimed` | `teuet do`; for commits by hand, first give the item its branch with `teuet repo bind` |
| `alias set` | none; use handles, also former ones |
| `objective emergency`, `objective add --emergency` | `teuet objective priority` |
| `snapshot export`, and its button in the web page | none; `serve --demo` stays |
| `eval cold-start` | none; an active audit lens reaches the auditor at once, and `eval add` stays for `teuet proposal replay` |
| `ask open` with "acknowledge" as the only option | refused; give a real choice or use `teuet say` |
| `calibrate`: rows `unclaimed_ttl` and `delivered_unconfirmed` | none |

**HTTP routes**

| Gone or changed | Use now |
|---|---|
| `GET /api/v1/views/mine` | `GET /api/v1/views/attention`, or `GET /api/v1/views/board` for every item |
| `POST /api/v1/unclaimed/{id}/claim`, `POST /api/v1/aliases`, `GET /api/v1/snapshot`, `POST /api/v1/audit/cold-start` | none |
| `POST /api/v1/objectives/{id}/emergency` | the priority of the objective |
| `POST /node/report-login-challenge` returned a question | returns an alert |

`GET /api/v1/asks/{id}` is new and returns one question.

**JSON fields**

| Where | Gone | Use now |
|---|---|---|
| attention view | `items` | `owner` and `l3` |
| lines of `owner` and `l3` | `kind`, `summary`, `ask_id`, `ask_kind`, `finding_id`, `uniquely_human`, `options`, `deadline`, `probes`, `review`, `open_findings`; changed meaning of `since` and `question` | Read `why`, `reason`, `next` and `ref`. Use `since` for the age of the status line. When `ask` is present, read `ask.opened_at` for the question's opening time and `ask.question` for its full text. The line's own `question` can be shortened or absent. |
| `idle.last_landed` | `alias`, `ask_id`, `deadline` | none |
| status view (`views/now`) | `supervisor_asks` | the status lines |
| status view, `teuet status --json` | `unclaimed` | none |
| supervisor brief and its `totals` | `escalations`, `open_asks`, `open_findings` | `waiting` |
| handles, board, dependency graph | `alias` | `handle` |
| objectives | `emergency` | `priority` |
| members, team view, tokens (`scope`), join request | `headless_l3` | none |
| join request | `l3_principal_id` | none |
| team view | `active_l3_count` | none |
| audit health | `cold_start_eval` | none |
| metrics | `backfill_rate`, `expired_unclaimed_rate` | none; `linkage_rate` stays |
| signed upload addresses | `headers` | none; it was never filled |
| `teuet deadman --json` | all but `checked_at` | `findings`, each with `fault`, `since`, `message`, `reported` and `unsent` |

**Events and alerts:** the events `unclaimed.*`, `okr.alias_set`, `okr.emergency_set` and `audit.lens_evaluated` are no longer written. The alerts `zombie` and `delivered_unconfirmed` are no longer raised, and open ones resolve by themselves; items are parked as before.

**Behavior:**

- The Inbox page is gone. Work and `teuet status` show what it had.
- Texts name a supervisor as `alice (supervisor)`.
- A merge no longer renumbers migration files. Give them names that cannot collide.
- Unmarked extension contracts are now tested against `v0.5.0`. See [EXTENSIONS](docs/EXTENSIONS.md).

### Upgrade from v0.4.0

Not for a ledger in Postgres: the server refuses it. Give 0.5.0 a new, empty database, or stay on 0.4.0.

1. **Back up the ledger** on the server and check the copy. The directory must be new or have mode `0700`. Keep a copy of each `node.json` too.

   ```sh
   teuet ledger backup --to /path/to/backups
   teuet ledger verify /path/to/backups
   ```

   What happens after the backup is missing on the way back. Take it again after step 2 to lose nothing; it also works while the server is stopped.
2. **Stop every node and every host, then the server.** For a service: `teuet node service uninstall`, and with `--host-l3` for the host of a supervisor. A node finishes its runs first, which can take up to 75 minutes. Items may stay open. Also stop a `teuet deadman` that runs by itself, or it reports the pause as an outage.
3. **Delete what is refused now** from service files, scripts and timers: `--s3-bucket` and `--s3-prefix` (use `--cas-url s3://BUCKET[/PREFIX]`), `--headless-l3`, `--l3`, `--emergency`, and `--schedule`, `--grace`, `--period` and `--addressee` of `teuet deadman`. If you joined with `--bind-im`, set `deadman_notifier` in `node.json`. No key of a 0.4.0 `node.json` has to go.
4. **Install 0.5.0 on every machine**: server, nodes, hosts and command lines.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/teuet/teuet/main/scripts/install.sh | sh -s -- --version v0.5.0
   ```

5. **Start the server.** It migrates a SQLite ledger at startup:
   - `202612241451_hosted_usage_readings` adds a column with the token readings of a hosted supervisor, by which its tokens are counted for an item.
   - `202612241907_hosted_l3_problem` adds a column that says why the session of a hosted supervisor is not up or has no brief.
6. **Start the nodes, then the hosts**: `teuet node service install`, and with `--host-l3`, or the command you use.
7. **See that it worked.** `teuet version` prints `v0.5.0` on every machine, and `GET /healthz` of the server answers `"contract_version":6`. `teuet status` lists the items that were open and shows each node as `automatic`, or with its limit, within about a minute. They go on by themselves. `teuet node doctor` names what is missing on a node, and `teuet l3 status` shows the session of a supervisor.

**The way back.** An older binary refuses the migrated ledger, so you need the backup. Stop everything as in step 2 and install 0.4.0 everywhere (`--version v0.4.0`). In the home of the server, move `ledger.sqlite` and, if they exist, `ledger.sqlite-wal` and `ledger.sqlite-shm` away, and copy the `.sqlite` file of the backup there as `ledger.sqlite` with mode `0600`. Leave the `cas` directory as it is. Put back the options from step 3 and the old `node.json`: 0.4.0 refuses the new key `context_remind_tokens`. Start the server, then the nodes. Commits that landed meanwhile stay in Git, but the ledger does not know them.

In an empty home on Linux, the published v0.4.0 binaries and a v0.5.0 build of main were used to rehearse the SQLite upgrade.
Both backups passed verification. After restart, health reported contract version 6, both migrations were recorded, and the restarted node reported automatic capacity.
`teuet dossier show` found the original item under its existing ID, and the upgraded server accepted and showed a second item.
The old server refused the migrated ledger and could read the original item again after restoring the stopped-server backup.
The rehearsal used a foreground worker node without a hosted supervisor and checked item creation and reads.

### Fixed

Questions, reviews and corrections:

- An answer to a question about review comments that can no longer be carried out is refused and says why, and a resumed author no longer gets the text of the comments.
- A correction after a merge conflict names the files that Git reported. It names the declared files only when Git reported none, and then says so.
- A delivery sent back by the merge or from outside gets the correction as its approach, and the brief no longer repeats the settled findings of the round before.
- A new goal voids what L2 was woken for about the old one: its late answer no longer uses up a rework of the new goal or replaces the approach of its worker.
- The Review stage shows the decision on the current delivery, and why a small one needs a review.
- An item that others were folded into no longer shows their runs and reports as its own. They stay in the list of attempts.

Merges and checks:

- A delivery that removes a whole Go package is no longer sent back because the scoped check names that package. One that still imports it is tested and fails.
- A defect again holds deployments and other effects of related work.

Nodes and runtimes:

- A runtime gets no model run before its first check has passed, also one that you add to a running node. Such runs were started and cancelled over and over.
- Readings of one account reach the server in order.
- With `isolate_user_config`, a Codex session can be resumed, and Claude runs no longer load the connectors of the owner's account.

Supervisors:

- The host of a supervisor runs its own program and not the `teuet` on the PATH, also on macOS after the file was replaced or removed. It starts the session also when its brief cannot be rendered.
- `teuet l3 status` and `teuet status` say why a session is not up or has no brief.
- A token that is revoked during `teuet l3 wait` gets no answer from it.

Server:

- The alert about an item that is delivered again and again counts only deliveries after a failed check or a rejection, and says how often each sent the item back.
- Each call that ends with status 500 leaves one line in the server's log, with method, route pattern and redacted cause.
- The ledger grows more slowly: audit events no longer repeat unchanged attempts and long texts, and renewing the lease of a hosted supervisor writes none. Existing events stay and are still read.

### Changed

What waits for you:

- Now alerts: a sign-in, a session that waits on a prompt, the configuration or upgrade of a node, a stopped merge, and an external change that nobody wants any more. Questions that are still open can be answered as before.
- An item with a stopped merge waits for its supervisor until the goal changes. Acknowledging no longer hides it.
- `teuet status` counts the repairs by a reviewer and the continued sessions of the last 24 hours that failed, and `teuet show` names the cause at the run.

Workers and reviewers:

- A returned worker and a second review go on in their last session when runtime and model are the same, it holds at most 200,000 tokens and stopped less than an hour ago. Otherwise a new one starts.
- A worker starts with less context: each block of its brief has its own limit, and a cut names the command that shows the rest. The last rejection, the newest answer and what was said after the goal always stay.
- The brief of a coordinator and of the next worker says what failed in a failed check: the failed tests with their messages, or the end of the output, and the commit.
- A worker runs by name only the tests of its own change and leaves whole packages to the required checks. A finding about its report, or a wish about process or length, is recorded and does not block. A space whose instructions were never edited gets both texts with the server upgrade.
- A repair by the reviewer lands inside the author's last commit, with a `Co-Authored-By` trailer for the model that made it, and no longer as a commit of its own.

Merges and checks:

- Before a merge onto a newer main, a delivery is tested with the item's required command checks, in any language. Without one a Go module is tested with `go test`, and for any other repository `teuet show` says at the merge that nothing was tested.
- An item that declares `scoped-go-test` beside other checks gets its affected Go packages tested on the merged code too. A pass is reused on the same node for the same Git tree when it tested every package that is due.
- The suite after merges runs for each repository and branch, also across a restart of the server, and a red run names the repository and the merges since its last green one.
- The alert `base_broken` also covers items that change several repositories. These merge only after a verifier run, even without a command check. An alert about items of several people reaches each owner, or everybody when it has none.
- Verifier and merge runs no longer count as routing observations.

Defects and closed items:

- A finding about a closed item reopens it only when it names a fault of the product. A wish for one more check, a report or a record is noted on the item.
- After a fault a merge is held only when both items changed the same code; the change log and documents do not count. It goes on by itself once the item with the fault is closed again, its repair is closed, or its own required checks have passed on the merged tree. You are asked only when these checks fail or cannot run.
- `teuet defect report --repaired-by ITEM` names the item that repairs the fault. The supervisor of the item's owner may report a defect on a closed item too.

Nodes:

- Each run gets its own temporary directory below the `TMPDIR` of the node, no longer in `XDG_RUNTIME_DIR`. The node removes it when the run ends, or at its next start after it was killed. Directories of earlier versions are not touched.
- When a command of a run returns, and when the run ends, every process it started ends too, also one in a process group of its own. After a node was killed this happens at its next start. On systems other than Linux only the process group ends. Programs that somebody else runs in a worktree are no longer stopped.
- `teuet node doctor` says when a node has no command to report an outage, and how to set one.

Supervisors:

- The host waits for news itself, so a hosted session no longer runs `teuet l3 wait`; that stays for a session that nobody hosts. Before it wakes the session, the host leaves out what was settled meanwhile. The message names an open decision only when it is new or has changed, and counts the others.
- `teuet l3 wait` gathers news that only informs for up to 60 seconds. It returns at once when an item is refused a second time, and no longer for your own changes to an upstream item or a new count in a standing alert. With `--json`, `open` lists all open decisions and `events` the items with other news.
- `teuet await` wakes when the item closes, stops or needs a person, no longer when it is delivered.
- `context_remind_tokens` in `host_l3` reminds a session to compact at a number of tokens.
- Tokens of a supervisor that belong to no item stay "not assigned" in `teuet efficiency`.
- The guidance for supervisors asks for a human check only when the owner wants to judge the item, no longer for every document or visual.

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
  its branch when it is created, `--repo-target '{"repo_id":"<ID>","branch":"integration"}'`,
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

See [SETUP](docs/SETUP.md#upgrade-from-v020) for the Postgres exception and a publisher check.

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

[Unreleased]: https://github.com/teuet/teuet/compare/v0.20.0...HEAD
[0.20.0]: https://github.com/teuet/teuet/compare/v0.19.0...v0.20.0
[0.19.0]: https://github.com/teuet/teuet/compare/v0.18.0...v0.19.0
[0.18.0]: https://github.com/teuet/teuet/compare/v0.17.0...v0.18.0
[0.17.0]: https://github.com/teuet/teuet/compare/v0.16.0...v0.17.0
[0.16.0]: https://github.com/teuet/teuet/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/teuet/teuet/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/teuet/teuet/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/teuet/teuet/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/teuet/teuet/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/teuet/teuet/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/teuet/teuet/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/teuet/teuet/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/teuet/teuet/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/teuet/teuet/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/teuet/teuet/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/teuet/teuet/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/teuet/teuet/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/teuet/teuet/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/teuet/teuet/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/teuet/teuet/releases/tag/v0.1.0
