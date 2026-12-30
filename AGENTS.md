# Contributor instructions

## Prime directive: simple, elegant, clear

This principle outranks every other instruction in this file, every plan, and every contributed change. A change that works but makes the system harder to understand is a regression.

- **Fewer concepts beat more features.** Five core objects, one writer, one ledger. A new type, table, package, flag, state, or config knob must remove more complexity than it adds, or it does not go in.
- **Reuse before you write.** Search for an existing helper, type, or pattern first. Duplicated logic across packages is a defect, not a style issue.
- **One obvious way.** Each behavior has one code path. No parallel modes where one parameterized path would do; no compatibility shims for code that never shipped.
- **Small, flat, readable.** Short functions, shallow nesting, plain data, no speculative abstraction, no frameworks. Prefer deleting code to adding options.
- **Weight is observed, not legislated.** Simplicity is a judgment, not a line quota. `make size` reports production lines per package; a package that grows must be able to say why in one sentence, and a reviewer may reject a change because a simpler shape exists. Tests stay proportionate: test behavior through the narrowest public surface, share fixtures, no copy-pasted scenarios.
- **Review for removal.** Every review asks first: what can be deleted, merged, or made unnecessary?

## What we are building

A change that breaks one of these is rejected, however good its code is. Reviewers check them before the code.

1. One L0 serves one project space, with all its repositories and people. Spaces stay separate.
2. An item owns its whole context: goal, directory, code, every round, rejection and decision. Requirement, design, development, acceptance and rework happen in it, also after it landed or closed.
3. The item comes first and starts an agent when it needs one; a person and an L3 do it with the same command. Agents come and go; model and vendor can change at any time. There are no slots per vendor or machine, only one total set by load, quota and priority.
4. Agents run on their owner's machine. Each person has one L3. Working for others and sharing quota are options, off by default.
5. L3 decides, L2 handles events without state, L0 records and enforces and never decides for a person.
6. Closed is not the same as right. Claim only what was checked again.

## Working rules

- `docs/SPEC.md` is normative for behavior; `docs/DESIGN.md` for intent; `docs/ROADMAP.md` for what is done and what comes next. Design rationale for individual features lives in `docs/notes/`.
- Use one sentence per line in `docs/SPEC.md` and `docs/DESIGN.md` so that changes merge.
- In fleet runs, workers run gofmt and, while editing, run by name only new or edited tests or those directly covering changed lines. Once finished, run the commands listed in the brief, including the scoped Go tests when listed. Skip checks that already passed on the same content. Fix failures introduced by the change in-session and leave failures already on the base alone. Name any check left to the node because its prerequisites are missing or it would exceed the remaining time. The node's checks after delivery determine acceptance. Reviewers run at most one test to prove a finding if no check ran it on that commit.
- Otherwise build with `go build ./...` and run `make check` for gofmt, vet, and tests (with the local Go install: `make check GO="$HOME/.local/go/bin/go"`). Postgres tests run when `TEUET_PG_URL` is set; run them, and `-race`, before any release.
- Keep dependencies lean: Go standard library plus `modernc.org/sqlite` and `github.com/jackc/pgx/v5` only.
- Migrations are append-only from `0001_baseline.sql` (`internal/store/migrations` and `pgmigrations`; never edit shipped files): name new files `YYYYMMDDHHMM_<what>.sql` in both directories with matching tables and columns, using `COLLATE "C"` for Postgres text.
- Temporary files go below `$TMPDIR` and are deleted when done, never to a fixed path in `/tmp`; a migration is tried with `scripts/upgrade-trial.sh`.
- Use English in repository files. Keep secrets and personal or company information out of code, fixtures, logs, and commits.
- Keep changes scoped to the assigned task. Do not commit unless told. Process notes (plans, change notes, reviews) do not belong in the repository; the roadmap and the git history are the record.
- Keep integrations outside the deterministic core. Use the contracts in [docs/EXTENSIONS.md](docs/EXTENSIONS.md). Before 1.0, reject version mismatches explicitly and document breaking changes per [docs/RELEASE.md](docs/RELEASE.md). Update consumers, fixtures and pins together.

## Verification and publication

**Keep main green ahead of throughput.** A broken base wastes every dependent verification run. These rules govern maintenance of this repository.

- **Per change**, automate acceptance checks where possible. Outside fleet runs, test affected packages, reverse dependencies, callers and test doubles. Exercise affected UI flows in a browser.
- **Per batch**, integrate on the latest base and run the full suite once on the combined candidate. Reuse results only for matching trees, commands and environments. See [CONTRIBUTING.md](CONTRIBUTING.md) and [CI](.github/workflows/ci.yml).
- **Before publishing**, verify the candidate and check CI for the current remote main commit. Pending, missing or failed evidence blocks ordinary publication. Publish one batch at a time and confirm CI on it before the next. Deploy only a verified commit.
- **On failure**, pause ordinary merges and publication, including automation. Preserve work in progress. Find the first failing revision, reproduce the failure and look for others. Verify the smallest repair independently. Resume only after main passes and the cause is addressed; a retry alone is no fix.

## Supervisor continuity

On takeover or restart, read this file in full from the current base. Check owner decisions, holds and dispatch authority against the ledger, and the local and remote tips, CI, deployed revision and publishers against the live systems. Resolve discrepancies before dispatching or publishing. A new session does not lift a hold.

Keep transient state in the journal, one page rewritten in place: what is true, what is blocked, what comes next, with the reason and evidence of each decision. When a correction applies to future changes, update the relevant instruction or specification and add a regression check where practical.

**Keep one session.** A supervisor compacts and does not rotate; a fresh session is the fallback for a broken one. At a natural boundary with nothing unfinished, review progress against the goals, update the journal and any lasting rule, save the journal as ready so the host can compact when it pays, then reread this file and the journal.

## Convergence

- **Two rejections mean the design is wrong.** After a second rejection for related reasons, stop patching. Find the shared cause, cut the scope and restate the item. A fix that grows each round is the signal.
- **Never cancel and recreate an item** to get a fresh start.
- **Accept narrow risks in writing.** State which rare case is left open instead of adding machinery for it.
- **A blocked item blocks only itself** and what depends on it. Before waiting, check what else can move.
- **Find out why something was stopped before restarting it.**

## Commits and history

`main` is linear and never rewritten, so every commit that lands has to be the record we want.

- One commit per change. `main` only moves by fast-forward.
- Subject: `<area>: <what changed>` (<=72 chars, imperative mood). Body: plain sentences saying why, not how.
- Never reference a planning handle (`O<n>.KR<n>.W<n>`), a review round, a person, or a machine in a commit message.
- Fixtures use invented names (`alice`, `example.invalid`), never a real user, path, or secret.
- No WIP, fixup, or revert-of-a-revert commits on `main`; squash and resolve before it lands.
- Only release tags (`vX.Y.Z`) are pushed.

## Package map

A contributor owns the packages their change is assigned and touches others only for one-line wiring they report.

| Area | Packages |
|---|---|
| Kernel (L0, sole writer) | `internal/kernel`, `internal/domain`, `internal/store`, `internal/steer`, `internal/work`, `internal/observer` |
| Dispatch, cost, routing | `internal/dispatch`, `internal/broker`, `internal/coord`, `internal/inbox` |
| Self-review and evolution | `internal/audit`, `internal/genome`, `internal/evolution`, `internal/metrics` |
| Data plane | `internal/nodeagent`, `internal/merge`, `internal/cas` |
| Plugins | `internal/plugin`, `plugins/runtime/*` |
| Surfaces | `internal/api`, `internal/cli`, `cmd/teuet`, `internal/webui` |
| Drills | `integration`, `internal/testutil` |

## Kernel invariants (SPEC §1.3)

- **K1** All state mutations go through L0, the sole writer.
- **K2** L0 decisions are deterministic. Inject time and IDs and make no model calls.
- **K3** Commit every mutation with its audit and outbox rows in the same transaction.
- **K4** Compute business state in L0. Clients read and render it.
- **K5** Keep vendor and repository secrets outside the ledger.
- **K6** Reject stale base revisions and lease epochs.
- **K7** Represent missing measurements as unavailable with a reason.

- Test runtime quota, usage, and stream parsers against sanitized captures from the real CLI, and keep their fixture references covered by the parser guard.
- Give every numbered goal requirement a required acceptance check: use an executable check for everything that can be checked automatically, and add a human check only when the owner asked to judge the item.
- Set `TEUET_NAME_DENYLIST_FILE` to an external denylist to check tracked files for private names.
- No wall-clock assertions in the default suite; timing budgets run only under `TEUET_PERF=1` (deterministic proxies such as query counts, payload size and round trips stay in the default suite).
