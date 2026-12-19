package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// fenceSpeculativeMergeRejection records one fresh merge run for d, fences it with
// merge.ReasonSpeculativeRejected, and reports its overall outcome as failed, mirroring one
// round of the node's two-call report (side effect, then receipt) that a speculative
// rejection produces in practice. conflict is RecordSideEffectRequest.Conflict: false is the
// ordinary, unconfirmed guess that still gets the exponential backoff; true is the node's own
// right-away recheck confirming a genuine conflict, which routes straight to rework instead
// (dossier goal, requirements 1-2). The clock is advanced first by the exponential backoff for
// this round's streak position (dispatch.SpeculativeMergeBackoff), so each round lands past
// its own hold the way real, non-atomic node round-trips would; a confirmed conflict reworks
// before that backoff (or the receipt below) is ever reached.
func fenceSpeculativeMergeRejection(t *testing.T, ff *fleetFixture, d domain.Dossier, round int, conflict bool) domain.Run {
	t.Helper()
	ctx := t.Context()
	base := strings.Repeat("c", 40)
	nonce := string(ff.ids.NewID())
	run := domain.Run{
		ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
		LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
		PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, run.ID, run)
	opID := domain.Hash(strings.Repeat(string("0123456789abcdef"[round%16]), 64))
	put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
		OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
		Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
		RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
	})
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: opID, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
		State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonSpeculativeRejected,
		Conflict: conflict,
	}))(t)
	if !conflict {
		// Let this round's own backoff elapse before the run's overall receipt arrives, the
		// same exponential delay the kernel holds the requeue for in practice.
		ff.clock.at = ff.clock.at.Add(dispatch.SpeculativeMergeBackoff(round + 1))
	}
	// Routed to rework already, inside RecordSideEffect, when conflict is true; the run's own
	// overall receipt still arrives afterward, the same two-call report either way, and simply
	// ends the run without enqueuing anything more (tryEnqueue is a no-op once a rework has
	// already made the merge role ineligible).
	unwrap(ff.svc.RecordReceipt(ctx, actorFor(run), RunReceipt{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed,
	}))(t)
	return run
}

func queuedMergeRunCount(ff *fleetFixture, dossierID domain.ID) (n int) {
	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunMerge && run.DossierID != nil && *run.DossierID == dossierID && run.EndedAt == nil {
			n++
		}
	}
	return n
}

func reworkRunCount(ff *fleetFixture) (n int) {
	for _, run := range ff.db.tx.runs {
		if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
			n++
		}
	}
	return n
}

// endQueuedMergeRun marks dossier d's freshly queued merge run as succeeded, directly in the
// store rather than through RecordReceipt, so the next round's fenceSpeculativeMergeRejection
// starts from a clean slate the way TestSpeculativeMergeRejectionRequeuesMerge does.
func endQueuedMergeRun(ff *fleetFixture, dossierID domain.ID) {
	for id, r := range ff.db.tx.runs {
		if r.Role == domain.RunMerge && r.DossierID != nil && *r.DossierID == dossierID && r.EndedAt == nil {
			r.EndedAt = &ff.clock.at
			r.Outcome = ptr(domain.RunSucceeded)
			put(&ff.db.tx.runs, id, r)
		}
	}
}

// A speculative rejection the node never confirmed (Conflict: false, the ordinary,
// unconfirmed first-attempt guess merge.ReasonSpeculativeRejected has always been, SPEC §4.9)
// keeps requeuing on the kernel's exponential backoff, round after round, with no worker
// rework -- that path, for a conflict a node DOES confirm with its own right-away recheck, is
// TestSpeculativeConflictReworkOnFirstRejection, and the backoff path alone, well under the
// limit, is TestSpeculativeTransientRejectBacksOff. This test distinguishes the other half:
// once an unconfirmed streak alone has run up dispatch.SpeculativeMergeRunsPerHourLimit
// consecutive rejections, the per-hour bound still catches it as a safety net and routes the
// delivery to the existing merge-conflict rebase rework instead of requeuing forever, with no
// human steer needed (dossier goal, requirement 2).
func TestSpeculativeRejectConflictRoutesToRebase(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/kernel/board.go"}}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	introRev := d.Intent.Rev

	for round := 0; round < dispatch.SpeculativeMergeRunsPerHourLimit-1; round++ {
		d = ff.dossier(d.ID)
		d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
		put(&ff.db.tx.dossiers, d.ID, d)

		fenceSpeculativeMergeRejection(t, ff, d, round, false)

		d = ff.dossier(d.ID)
		if n := queuedMergeRunCount(ff, d.ID); n != 1 {
			t.Fatalf("round %d: want exactly one freshly queued merge run below the limit, got %d", round, n)
		}
		if reworkRunCount(ff) != 0 {
			t.Fatalf("round %d: a worker rework was scheduled before the limit was reached", round)
		}
		endQueuedMergeRun(ff, d.ID)
	}

	// The limit-th consecutive rejection: no further merge run, a rebase-only worker rework
	// instead, and no human steer.
	d = ff.dossier(d.ID)
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
	put(&ff.db.tx.dossiers, d.ID, d)
	fenceSpeculativeMergeRejection(t, ff, d, dispatch.SpeculativeMergeRunsPerHourLimit-1, false)

	d = ff.dossier(d.ID)
	if n := queuedMergeRunCount(ff, d.ID); n != 0 {
		t.Fatalf("want no fresh merge run once the per-hour limit is reached, got %d", n)
	}
	if n := reworkRunCount(ff); n != 1 {
		t.Fatalf("want exactly one rebase rework queued once the limit is reached, got %d", n)
	}
	equal(t, "routed to a worker, not held", d.State, domain.DossierRunning)
	if d.WaitingOn == domain.WaitHuman {
		t.Fatalf("the bounded streak held the dossier on a human instead of rebasing")
	}
	equal(t, "intent rev does not grow from a merge retry", d.Intent.Rev, introRev)

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	for _, ask := range asks {
		if ask.State == domain.AskOpen {
			t.Fatalf("routing to rework opened an ask %+v", ask)
		}
	}
}
