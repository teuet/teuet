# Contributor instructions

## Prime directive: simple, elegant, clear

This principle outranks every other instruction in this file, every plan, and every contributed change. A change that works but makes the system harder to understand is a regression.

- **Fewer concepts beat more features.** Five core objects, one writer, one ledger. A new type, table, package, flag, state, or config knob must remove more complexity than it adds, or it does not go in.
- **Reuse before you write.** Search for an existing helper, type, or pattern first. Duplicated logic across packages is a defect, not a style issue.
- **One obvious way.** Each behavior has one code path. No parallel modes where one parameterized path would do; no compatibility shims for code that never shipped.
- **Small, flat, readable.** Short functions, shallow nesting, plain data, no speculative abstraction, no frameworks. Prefer deleting code to adding options.
- **Weight is observed, not legislated.** Simplicity is a judgment, not a line quota. `make size` reports production lines per package (kernel, data plane, plugins, CLI) so growth is visible; a package that grows must be able to say why in one sentence, and a reviewer may reject a change because a simpler shape exists even when it is "within" any number. Tests stay proportionate: test behavior through the narrowest public surface, share fixtures, no copy-pasted scenarios.
- **Review for removal.** Every review asks first: what can be deleted, merged, or made unnecessary?

## Working rules

- `docs/SPEC.md` is normative for behavior; `docs/DESIGN.md` for intent; `docs/ROADMAP.md` for what is done and what comes next. Design rationale for individual features lives in `docs/notes/`.
- Inside a fleet run, a worker or reviewer runs gofmt, vet and tests for the changed packages and their reverse dependencies, plus the item's own checks. Do not run `make check` there and do not chase a moving `main`: the merge step rebases, and CI runs the full suite per batch.
- Otherwise build with `go build ./...` and run `make check` for gofmt, vet, and tests (with the local Go install: `make check GO="$HOME/.local/go/bin/go"`). Postgres tests run when `TEUET_PG_URL` is set; run them, and `-race`, before any release.
- Keep dependencies lean: Go standard library plus `modernc.org/sqlite` and `github.com/jackc/pgx/v5` only.
- Migrations are append-only from the baseline: `0001_baseline.sql` in `internal/store/migrations` and `internal/store/pgmigrations` is the current schema, squashed once from the original incremental history; never edit a shipped file, including the baseline; add the next number starting at `0002`.
- Use English in repository files. Keep secrets and personal or company information out of code, fixtures, logs, and commits.
- Keep changes scoped to the assigned task. Do not commit unless told. Process notes (plans, change notes, reviews) do not belong in the repository; the roadmap and the git history are the record.
- Keep integrations outside the deterministic core. Use the contracts in [docs/EXTENSIONS.md](docs/EXTENSIONS.md). Before 1.0, reject version mismatches explicitly and document breaking changes per [docs/RELEASE.md](docs/RELEASE.md). Update consumers, fixtures and pins together.

## Verification and publication

**Keep main green ahead of throughput.** A broken base wastes every dependent verification run. These rules govern maintenance of this repository.

- **Per change**, tie each acceptance criterion to an executable check where possible. Reserve human checks for judgment. Test affected packages and reverse dependencies, including callers and test doubles of changed interfaces. For UI changes, exercise the affected browser flows. A build alone misses broken behavior.
- **Per batch**, integrate on the latest base and run the full suite once on the combined candidate. Two changes can pass independently and fail together. Reuse results only for matching trees, commands and environments. Revalidate after changes. See [CONTRIBUTING.md](CONTRIBUTING.md) and [CI](.github/workflows/ci.yml).
- **Before publishing**, verify the candidate and check CI for the current remote main commit. Pending, missing or failed evidence blocks ordinary publication. Publish one validated batch at a time. Confirm CI on the resulting main commit before the next batch. Deploy only a verified commit.
- **On failure**, pause ordinary merges and publication, including automation. Preserve work in progress. Identify the last green and first failing revisions, bisect if needed, reproduce the failure and check for additional failures. Verify the smallest repair independently. Resume only after main passes and the cause is addressed. A retry alone does not establish a fix.

## Supervisor continuity

On takeover or restart, read this file in full from the current base. Check the latest owner decisions, active holds and dispatch authority against the ledger and live systems. Verify the local and remote tips, CI results, deployed revision and running publishers. Resolve discrepancies before dispatching or publishing. A new session does not lift a hold.

Before transferring control, record the decision, rationale, evidence, remaining risks and conditions for resuming in the journal. Keep transient state there. When a correction applies to future changes, update the relevant instruction or specification and add a regression check where practical.

**Keep one session.** In routine operation a supervisor compacts and does not rotate. At a natural boundary, or when about a third of the context is left, review progress against the goals, update the journal and any lasting rule, compact, then reread this file and the journal before acting. A fresh session is the fallback for a broken one. Rotation loses judgment, and compaction loses whatever was not written down first.

## Convergence

Most waste here has come from work that kept growing, not from work that was missing.

- **Two rejections mean the design is wrong.** After a second rejection for related reasons, stop patching. Find the shared cause, cut the scope and restate the item. A fix that grows each round is the signal.
- **One goal, one item.** Rework stays on the same item so its history and rejection count stay visible. Do not cancel and recreate to get a fresh start.
- **Accept narrow risks in writing.** State which rare case is left open instead of adding machinery for it.
- **A blocked item blocks only itself** and what depends on it. Before waiting, check what else can move.
- **Keep records short.** State lives in the ledger. A handover is one page, rewritten in place: what is true, what is blocked, what comes next.
- **Find out why something was stopped before restarting it.** Look for the decision, not only the process.

## Commits and history

`main` is linear and stays publishable as-is: it is never squashed or rewritten after the fact, so every commit that lands has to already be the record we want.

- One commit per change. `main` only moves by fast-forward.
- Subject: `<area>: <what changed>` (<=72 chars, imperative mood). Body: plain sentences saying why, not how.
- Never reference a planning handle (`O<n>.KR<n>.W<n>`), a review round, a person, or a machine in a commit message; the ledger is the record of who or what produced a change, git history is not.
- Fixtures use invented names (`alice`, `example.invalid`), never a real user, path, or secret.
- No WIP, fixup, or revert-of-a-revert commits on `main`; squash and resolve before it lands.
- Only release tags (`vX.Y.Z`) are pushed.
- Migrations stay append-only from the baseline (above) — history for the migrations directory is never squashed again.

## Package map

Parallel work is split along these boundaries; a contributor owns the packages their change is assigned and touches others only for one-line wiring they report.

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
