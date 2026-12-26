# Release checklist

teuet releases are tagged, pure-Go static binaries. A release closes the
ROADMAP M9 requirement: tagged binaries, this checklist, and a security baseline
review.

## Before tagging

1. **Gate is green.** `make check` passes, and with `TEUET_PG_URL` set so the
   Postgres tests run:

   ```sh
   export TEUET_PG_URL='postgres://teuet:teuet@127.0.0.1:55432/teuet?sslmode=disable'
   make check
   make test-race
   ```

   The gate includes `TestReleaseWalkthrough` in `integration`. It builds the real
   binaries and walks through join, items, reviews, publications and every option of
   `teuet do` with the command line alone, as a person with the release
   archive does. A step that fails there is a defect of the release: fix the product,
   do not bend the test. To run only this walk, which takes over a minute:

   ```sh
   go test -count=1 ./integration -run '^TestReleaseWalkthrough$' -v
   ```

2. **Security baseline review.** Confirm the invariants in `SECURITY.md` still
   hold:
   - No vendor or repository secrets in the ledger or in committed fixtures;
     runtime credentials are node-local or brokered at execution time (K5).
   - Redaction is applied to every payload shared outside the fleet.
   - The protected-reference hook rejects ordinary direct writes. Check upstream branch protection separately.

3. **Update the changelog.** In `CHANGELOG.md`, create `## [X.Y.Z] - YYYY-MM-DD`
   (rename `## [Unreleased]` if present), add a fresh empty `## [Unreleased]` above it, and
   update the link references at the bottom. For every breaking contract change,
   update its marker or, for an unmarked contract, its release pin in
   [EXTENSIONS.md](EXTENSIONS.md). Add a release note line describing the change
   and the new marker or pin. Pre-1.0 releases can break contracts with each
   release. Update the documented pin to the release being built.

## Cut the release

4. **Tag** the release commit. It must first be on `main` with a finished run of the
   workflow `macOS` (`.github/workflows/macos.yml`), which is not part of the result of
   CI. With the commit checked out, this lists the run if it passed:

   ```sh
   gh run list --workflow macos.yml --event push --status success --commit "$(git rev-parse HEAD)"
   ```

   A run that ended only because no macOS machine was available does not hold the
   release. If the test failed, do not release the commit. Then tag it:

   ```sh
   git tag -a vX.Y.Z -m 'teuet vX.Y.Z'
   git push origin vX.Y.Z
   ```

   Pushing a `v*` tag runs `.github/workflows/release.yml`, which does steps
   5 and 6 below automatically. It runs the macOS check on the tagged commit itself and
   publishes nothing if that fails or a person cancels the run. If GitHub had no macOS
   machine, it publishes and warns in the run that macOS was not checked. Run steps
   5 and 6 by hand only to build or inspect artifacts without publishing (e.g. a local
   sanity check before tagging).

5. **Build the artifacts** on a host with `tar`, `zip`, and `sha256sum`.

   ```sh
   make release VERSION=vX.Y.Z
   ```

   This produces, for linux/amd64, linux/arm64, darwin/amd64, and
   darwin/arm64, in `./dist`:

   - `teuet-vX.Y.Z-<os>-<arch>.tar.gz`: one tarball per platform containing
     the control-plane binary (`teuet`: `init`, `join`, `watch`,
     `node register`, the operator commands, …) and every runtime adapter
     plugin (`teuet-runtime-claude`, `teuet-runtime-codex`,
     `teuet-runtime-agy`, `teuet-runtime-grok`; `plugins/runtime/README.md`).
     A model-backed worker requires an adapter to launch the vendor CLI.

   The same command adds `teuet-vX.Y.Z-windows-amd64.zip` and
   `teuet-vX.Y.Z-windows-arm64.zip`. Each contains `teuet.exe` and the
   four `teuet-runtime-*.exe` adapters at the archive root. The Windows
   tarballs contain the same files for node upgrades and trials. `SHA256SUMS`
   covers every archive.

   `teuet version` prints the version stamped into the binary by this build
   (falls back to `dev` when built without `make`, e.g. a plain `go build`).
   CI's quick Unix cross-compile check uses the unpackaged binaries from
   `make cross`.

6. **Publish.** Create the GitHub release for the tag and attach every
   `dist/teuet-*.tar.gz` and `dist/teuet-*.zip` together with
   `dist/SHA256SUMS` (the release workflow does this on tag push; otherwise
   `gh release create vX.Y.Z dist/*.tar.gz dist/*.zip dist/SHA256SUMS`).
   Paste the changelog section for this
   version into the release notes. Point operators at
   [scripts/install.sh](../scripts/install.sh) (`README.md` Install) for a
   one-line install of `teuet` and the adapters into `~/.local/bin` and
   [scripts/install.ps1](../scripts/install.ps1) ([Windows setup](SETUP.md#windows-11-worker))
   for a per-user Windows install. To use an adapter from another directory,
   extract the archive by hand and pass its path when joining.

   ```sh
   teuet join <server> --runtime claude=/path/to/teuet-runtime-claude ...
   ```

   (repeat `--runtime` once per adapter the node should offer, or edit
   `runtimes` in `node.json`; see `plugins/runtime/README.md` for the full
   declaration, including options like `pool_id` or `models`).

## After release

7. Verify: run `scripts/install.sh` against the published tag in a scratch
   `$HOME` (or `--prefix`), confirm it rejects a deliberately-corrupted
   `SHA256SUMS`, and that the installed `teuet version` reports `vX.Y.Z`.
   On Windows 11, repeat with `install.ps1 -Version vX.Y.Z -Prefix DIR`
   and check that running it twice leaves a single user PATH entry for `DIR`.
