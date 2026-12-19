# Design note: process identity for irreversible side effects

Status: implemented in M6 (per-lease nonce checked by the side-effect fence). Kept as the design rationale. Source: SPEC §4.10, §8.3, §8.4, §9.2; AGENTS.md K1, K3, K5, K6.

## 1. Problem

SPEC §4.10 fences an external side effect by `lease_epoch`. The epoch proves one thing: at the moment of the check, this epoch was the current one for the run. It does not prove that the process now pushing, merging or deploying is the process the lease was granted to. A comparable system was bitten by exactly this gap. It identified an actor by PID, the PID was reused or the process drifted, and a stale actor was trusted as the one that had performed an irreversible action.

Our epoch is kernel-issued and monotonic, not a PID, so it is stronger. Two gaps remain:

- **Check-then-act window.** The fence validates the epoch, then the action runs. A stale process holding a copy of `{run_id, epoch}` that happens to be current (the restarted successor shares the node and run token) cannot be told apart from the real actor.
- **Attribution after the fact.** If a receipt is lost (§4.10 step 4), the op record says "epoch N did it". It cannot say which process incarnation under that epoch did, and the §8.4 successor has to guess.

## 2. Proposal

Make identity a kernel-issued secret per lease, never an OS fact. Three parts, all on existing objects:

1. **Node token (exists, §9.2).** Authenticates the node to pull leases and heartbeat. Unchanged. It names the host, not the actor, and authenticates the fence request but does not prove lease ownership.
2. **Run id (exists).** Already in `{dossier_id, run_id, lease_epoch, op_id}`. Unchanged.
3. **Lease nonce (on the run record, §8.3).** At grant, the kernel draws a random nonce (the ID source is injected, K2), stores its hash in the run row, and returns the nonce once to the node in the lease grant. A new epoch gets a new nonce, so reclaim (§8.4) invalidates the old holder.

Flow for an irreversible action:

- The node merge runner calls the kernel fence with `{run_id, lease_epoch, lease_nonce, op_id}`.
- The kernel checks run, epoch and `hash(nonce)` against the run row in one transaction with the §4.10 step 2 final check (K1, K6). On success it writes an **op record** `{op_id, run_id, lease_epoch, lease_nonce_hash, node_id, requested_at}` and its audit and outbox rows in the same commit (K3), then returns a grant.
- The nonce is **echoed back**: the action's receipt must repeat the lease nonce, and the kernel rejects a receipt whose hash differs from the op record. The external system still gets only `op_id` as its idempotency key; the nonce never leaves the kernel/node boundary (K5).
- A grant is single-use per `op_id`. A repeat from the same lease returns the same grant (idempotent). A repeat from any other nonce is rejected.
- On `outcome_unknown`, the successor reads the op record. It sees which lease incarnation was granted the action, and queries the target by `op_id` as §4.10 step 4 already requires.

No process fact (PID, start time, hostname) is ever an input to a decision. The nonce is the only identity, and the kernel alone decides whether it is valid.

## 3. Cost

- **Schema:** `lease_nonce_hash` on `runs` and `side_effects` in both baseline schemas. No new core object, plugin kind or config knob.
- **Latency:** the fence already makes one kernel round trip. This adds a ledger write to it, once per irreversible action only. Reversible actions and ordinary receipts are unchanged.
- **Code:** small and mostly in the kernel fence path, the node request shape, and the lease grant. Receipt validation gains one equality check.
- **Ops:** fence callers must pass the nonce through; the node merge runner needs the lease grant.

## 4. Failure modes

- **Nonce leak.** A process with the node credential and lease nonce can act as the run. This is comparable to a leaked run token, and the epoch bump on reclaim bounds the damage. Mitigate by keeping the nonce out of logs, artifacts and child shells that do not need it.
- **Same-lease double actor.** Two live processes both hold the current nonce (a forked worker). The nonce cannot separate them. Single-use grants per `op_id` stop a double action, but not two different actions. This is the residual risk, and it is accepted.
- **Lost grant response.** The kernel committed the op record but the run never saw the grant. The run retries; the idempotent repeat returns the same grant. No double action.
- **Crash between grant and action.** The grant exists, the action may or may not have run. This is the existing `outcome_unknown` path; the op record makes it diagnosable, not avoidable.
- **Kernel unreachable at the fence.** The fence fails closed and aborts. Availability drops during outages, the same trade §4.10 already makes.
- **False rejection.** A legitimate restart on the same lease loses the nonce held in memory and is rejected. The recovery is a re-dispatch with a new epoch, at the cost of a retry, not a blind action.

## 5. Not doing

- No PID, start-time, or host fingerprint checks: that is the failure being avoided.
- No signed tokens or PKI: a hashed random value checked by the sole writer is enough.
- No change to `op_id` or the idempotency contract.
