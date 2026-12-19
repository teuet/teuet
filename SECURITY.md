# Security Policy

## Reporting a vulnerability

Please report security issues privately. Open a
[GitHub private security advisory](https://github.com/teuet/teuet/security/advisories/new)
for this repository, or email `bin646891055@gmail.com`. Do not open a public issue
for a vulnerability.

Please include a description, affected version or commit, and steps to
reproduce. We aim to acknowledge a report within a few days and will coordinate
a fix and disclosure timeline with you.

## Security posture

teuet is a white-box agent-fleet orchestrator built around a single writer (L0)
that commits every state mutation with its audit trail in one transaction.
Vendor and repository secrets are kept outside the ledger (kernel invariant K5):
runtimes use node-local or brokered credentials, never stored in the
state store. Snapshots and other data shared outside the fleet are redacted
before they leave. The Git reference-transaction hook blocks ordinary direct
writes to protected branches. A user who controls the checkout can disable
local hooks, so enforce upstream branch protection separately.

## Baseline review

Covered by `internal/api/security_baseline_test.go`, which exercises the real
mux and a real kernel.Service over a real on-disk ledger (not fakes), so a
regression fails the test, not just this note.

- **Route auth.** Every `/api`, `/node` and `/deadman` route walked from the
  live mux registration requires a valid credential, except `GET /healthz`
  (liveness, no state), `GET /api/v1/auth/demo/config` (public demo settings),
  and `DELETE /api/v1/auth/session` (clears only the
  caller's own cookie, same-origin checked, returns nothing). Demo mode also opens
  `POST /api/v1/auth/demo` for viewer sessions with optional Turnstile verification.
  The CAS object
  routes (`/api/v1/cas/objects/{sha256}`) register without the Bearer/session
  gate by design — they authenticate via a short-lived HMAC-signed URL instead
  — and still reject a request carrying neither. The test guards against
  a future route that forgets to wire in auth.
- **Static traversal.** The embedded SPA handler (`internal/webui`) resolves
  every request path with `path.Clean` against its embed root before any
  filesystem lookup, so `../`, `%2e%2e` (decoded by net/url before the
  handler sees it) and absolute-looking paths all collapse to a path inside
  the embed root or fail to resolve; it never serves a directory, only files
  or the SPA shell fallback.
- **Token storage.** Raw tokens are generated client-side and the kernel only
  ever receives their SHA-256 digest (`domain.Hash`); `PrincipalToken.TokenHash`
  is `json:"-"` and the `tokens` table has a `CHECK` constraint rejecting
  anything that isn't a 64-char lowercase hex digest. Verified end to end
  across a token mint, a join, and a run lifecycle against a real SQLite
  ledger file: no raw secret appears anywhere in it.
- **Redaction.** `domain.RedactText` runs on `RunReceipt.ErrorMessage` before
  it is written to the audit ledger, so a credential-shaped string injected
  into run output comes back from `GET /api/v1/audit` as `[REDACTED_SECRET]`,
  never in the clear.
- **Cross-member writes.** `role()` gates write routes by token kind, not by
  identity; run, node, and invite tokens are further scoped to their own
  run/node/member ID (checked in `internal/api/fleet.go` and `writes.go`).
  For unscoped human tokens, verdicts, steer and proposal approval are an
  intentionally team-wide capability (SPEC §9.2: the team shares one genome
  lineage) rather than per-member scoped — not a gap. Where the kernel does
  tie a write to a specific member (`RevokeGrant` requires the caller to be
  the grant's own creator), the API layer correctly surfaces a mismatch as
  403, confirmed by a test using two distinct human tokens.

## Supported versions

Security fixes are provided for the current release line.

| Version | Supported |
|---------|-----------|
| 0.x (current) | yes |
