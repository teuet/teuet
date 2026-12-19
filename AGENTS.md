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
- Build with `go build ./...`. Run `make check` for gofmt, vet, and tests (with the local Go install: `make check GO="$HOME/.local/go/bin/go"`). Postgres tests run when `TEUET_PG_URL` is set; run them, and `-race`, before any release.
- Keep dependencies lean: Go standard library plus `modernc.org/sqlite` and `github.com/jackc/pgx/v5` only.
- Migrations are append-only from the baseline: `0001_baseline.sql` in `internal/store/migrations` and `internal/store/pgmigrations` is the current schema, squashed once from the original incremental history; never edit a shipped file, including the baseline; add the next number starting at `0002`.
- Use English in repository files. Keep secrets and personal or company information out of code, fixtures, logs, and commits.
- Keep changes scoped to the assigned task. Do not commit unless told. Process notes (plans, change notes, reviews) do not belong in the repository; the roadmap and the git history are the record.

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
- Give every numbered goal requirement a required acceptance check, including human checks when appropriate.
- Set `TEUET_NAME_DENYLIST_FILE` to an external denylist to check tracked files for private names.
- No wall-clock assertions in the default suite; timing budgets run only under `TEUET_PERF=1` (deterministic proxies such as query counts, payload size and round trips stay in the default suite).
