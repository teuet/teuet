# Design note: mutation-check in review

Status: implemented in M6 (opt-in `mutation` check kind, run by the verifier). Kept as the design rationale.

## 1. Problem

A passing acceptance probe (SPEC §2.1, §3.2 T4) shows that the tests pass with the fix in place. It does not show that the tests need the fix. A new test can be vacuous (asserts nothing that matters), mis-targeted (exercises a neighbouring path), or already green before the change. The dossier then reaches `confirmed` with a fix nobody has shown to matter.

A mutation check closes that gap. It reverts the fix, keeps the new or changed tests, and expects them to fail. It then re-applies the fix and expects them to pass again. A test that stays green without the fix is not evidence for the fix. A plain probe pass cannot catch that.

## 2. Where it plugs in

- Add one value to the existing `kind` enum of an acceptance Check (SPEC §2.1): `probe`, `human`, `spot_check`, plus `mutation`. The Check uses `{id, kind, spec, required}` with `fail_on_base` false. `spec` is JSON with a Go test `command` and the exact diagnostic `assertion`.
- Implement it inside the Verifier plugin role (SPEC §12.1, "Acceptance checks and deterministic mutation checks"). Like any probe, it runs in a sandbox and returns a receipt through the §12.2 contract. The kernel stays the sole writer: the plugin reports pass or fail, and the kernel records the result and applies T4 (all required checks pass).
- It is not a new plugin kind or a new core object. AGENTS.md says fewer concepts beat more features: the Check contract already means "run something, get a verdict", and a revert-and-retest is that with a different spec. A new object would add a lifecycle, a table and a state for no gain.
- Ordering: it runs against the delivered commit after the normal probes and before merge coordination (SPEC §4.9). It touches only a scratch checkout, never `fleet/*` or protected refs, and it makes no push, merge or deploy. It is therefore not an external side effect under §4.10. It needs no `op_id`, it is never counted as an irreversible action, and it must not trigger the §4.4 auto-upgrade.

## 3. Cost

Per mutation check, expect about two extra runs of the targeted tests (one reverted run, one re-applied run) plus checkout and setup. That is roughly 1.5 to 2.5 times the wall time and compute of the normal probe, depending on how much of the cost is build and setup. Running only the named tests, not the full suite, keeps the multiple down. The plugin spends no model tokens, because the check is deterministic and mechanical. The only token cost is the author writing a precise `spec`. Applied to every dossier it would roughly double verification cost, and it would buy little for docs, config or refactors where "tests fail without the fix" has no meaning.

## 4. Keeping it optional

- Default off. No dossier gets a `mutation` check unless one is added to its acceptance list explicitly.
- Opt-in comes from the brief author. For example, a `bugfix` tag can suggest one, since a bugfix has a clear before and after. A human can also request it.
- Weight does not turn it on. `light` dossiers (review off, SPEC §4.4) never get it implicitly. `standard` dossiers may add it as one more acceptance check, not as a second review round, so the one-round limit holds.
- It is a normal Check, so `required` decides whether it blocks T4. The suggested default is `required: false` (advisory) until its false-positive rate has been observed. This follows "weight is observed, not legislated": add it where it has earned its cost, and do not mandate it.
- No new mandatory gate and no new config knob. Presence in the acceptance list is the only switch.

## 5. Failure modes

1. **Unrelated failure during the revert step.** A flaky test or an environment fault (missing dependency, timeout) looks like "test correctly failed". The plugin must check the failure against the targeted assertions. A failure outside those tests counts as inconclusive, with failure class `environment` (SPEC §4.6). It is retried or reported, and never counted as a kill.
2. **Fix cannot be cleanly reverted.** The fix may be intertwined with unrelated changes, or revert to a broken build. The plugin should return "not applicable" with a reason (SPEC K7: unavailable with a reason), not pass or fail. The verifier keeps changed `_test.go` files and `testdata` paths and reverts the other changed paths.
3. **Cost blowup if applied broadly.** Across many dossiers the doubled runs consume sandbox capacity and the budget. Mitigations are opt-in only, targeted tests only, a per-check timeout, and watching the observed cost per check before widening use.
4. **False confidence from a buggy check.** A check that mis-reverts, or that re-applies the wrong tree, can report "kills the tests" when nothing was tested. That is a `verification_defect` (SPEC §4.6), a defect of the verifier and not of the delivery. The plugin must verify that the re-applied tree equals the original, byte for byte. It must record the revert diff and both run outputs in the receipt for audit. A surprising pass should get a human look before it is trusted.

## Open questions

- Do we need a structured way to name "the fix" versus "the tests" in `spec`, or is the current filename convention enough?
- Should an inconclusive result block T4 when `required: true`, or fall back to a `human` check?
