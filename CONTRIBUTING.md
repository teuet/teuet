# Contributing to teuet

Thanks for your interest in teuet, a single-binary, white-box agent-fleet
orchestrator.

## Prime directive: simple, elegant, clear

Before anything else, read [AGENTS.md](AGENTS.md) (the contributor guide). Its prime directive —
*simple, elegant, clear* — outranks every other rule here. A change that works
but makes the system harder to understand is a regression. Fewer concepts beat
more features; reuse before you write; prefer deleting code to adding options.

## Build and test

The toolchain is standard Go (see the version in `go.mod`). The build, cross, and release targets build a
pure-Go static binary with `CGO_ENABLED=0` — teuet uses modernc SQLite, so there
is no CGO dependency for those builds. The race detector requires CGO.

```sh
make build      # static binary into ./bin/teuet
make test       # go test ./...
make test-race  # go test -race ./..., or one part as CI runs it: PART=2/4
make lint       # gofmt -l + go vet ./...
make check      # the gate: gofmt + vet + test
make size       # production line counts per package
```

If your `go` is not on `PATH`, pass it in: `make check GO=/path/to/go`.

### Windows worker CI

Windows 11 supports the native worker node. Run the server and hosted
supervisor in WSL or on another machine.

The Windows job blocks on build failures, early package exits, and test failures
outside [the exception list](.github/windows-test-exceptions.txt). Give each
exception the full package import path, the exact test or subtest name, and a
short reason the failure belongs to the test. If a listed test passes, the job
fails and names the line to remove. Use diagnostic assertions such as
`t.Error` or `t.Fatal` for failures in a parent test so the gate can distinguish
them from failures inherited from a subtest.

### Postgres tests

The Postgres-backed tests skip cleanly unless `TEUET_PG_URL` points at a
database. To run them, start a Postgres 16 and export the DSN, for example:

```sh
export TEUET_PG_URL='postgres://teuet:teuet@127.0.0.1:55432/teuet?sslmode=disable'
make test
```

Run the Postgres tests and `make test-race` before any release.

## Commits and pull requests

- **One logical change per commit, and `main` stays linear.** Keep iterative
  work (refinements, review fixes) squashed into the single commit that
  represents the change — don't ship intermediate states, WIP/fixup commits, or
  a revert of a revert. Subject line `<area>: <what changed>` (<=72 chars,
  imperative); body says why. See AGENTS.md's "Commits and history" for the
  full rules, including why planning handles, review rounds, and people or
  machine names never belong in a commit message.
- Write commit messages in English. Keep secrets and personal information out of
  code, fixtures, logs, and commits; fixtures use invented names (`alice`,
  `example.invalid`), never a real user or path.
- Keep changes scoped to one concern. Process notes (plans, lane notes, reviews)
  do not belong in the repository — the roadmap and git history are the record.
- Changelog entries from parallel changes merge automatically, so check their
  order when preparing a release.
- Open a pull request against `main`. CI runs gofmt, vet, build, tests, `-race`,
  a cross-compile, and the Postgres integration suite; keep it green.
- By submitting a contribution you certify that you wrote it or have the right to
  submit it under the project's Apache-2.0 license (the
  [Developer Certificate of Origin](https://developercertificate.org/)). A
  `Signed-off-by` line (`git commit -s`) is welcome but not required for a small
  project.

## Where things live

`docs/SPEC.md` is normative for behavior, `docs/DESIGN.md` for intent, and
`docs/ROADMAP.md` for what is done and what comes next. Design rationale for
individual features lives in `docs/notes/`.
