# Operator actions from the portal

The signed-in human acts from a phone with the operator's own `teuet_session` cookie, through the existing
write routes and kernel commands. There is no new actor, mutation kind, table or server-side "pending action".

- **Actions**: answer an Ask (`POST /api/v1/asks/{id}/answer`), approve/reject a delivery (`POST /api/v1/verdicts`,
  provenance=human), park/reactivate/priority/info note/cancel (`POST /api/v1/dossiers/{id}/steer`, one scope each), and
  acknowledge/dismiss a P0/P1 finding (`POST /api/v1/findings/{id}/decide`). The server checks are the control.
- **Replay key**: the client mints one token per intent (`portal:` prefix, kept in sessionStorage). Verdicts use it as
  `idempotency_key`; steer, Ask answer and finding decide carry `action_token`, stored with a request digest on the
  event's `detail.action` in the same transaction. Same token and request replays the original result and writes
  nothing; a different request under the token conflicts. Stale or refused attempts write nothing and carry no mark.
- **Lookup**: `GET /api/v1/actions/{token}` returns whether the caller recorded that token. A client whose request
  timed out checks first; "Send again" is offered only after an empty check and reuses the token.
- **Client**: `lib/actions.js` is the only writer; `lib/api.js` stays read-only. `lib/action-sheet.js` is the one
  confirm sheet; its weight (tap, reason, hold) comes from L0 facts (risk class, Ask kind), unavailable means hold.
- **Steer payloads**: priority carries a whole number, info an append-only note (no revision pinned), park its reason;
  cancel and reactivate carry nothing, so their reason, like an Ask answer's, is friction that stays on the device.
  Cancel is held (press ~1s, typed alternative) and its sheet shows the state and risk L0 recorded. A dismissal's
  reason is recorded with the finding decision.
- **Placement**: `lib/action-bar.js` is the one bar (Board peek, Dossier view): Approve/Reject or Reactivate, plus a
  "More" menu. Findings get Acknowledge/Dismiss on Now.
- **Ask answers record only the option**: `AskAnswer` has no reason field, so the sheet's reason on an Ask answer is
  friction that stays on the device (the sheet says so).
- **Deep links**: pushed items carry `#/now?ask=<id>` or `#/now`; the notifier stays one-way.
