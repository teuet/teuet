package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// A merge fenced with reason speculative_merge_rejected means the target moved out from under
// the candidate, not a proven content conflict: once its exponential backoff has elapsed, the
// kernel requeues the merge itself -- never a worker rework -- and the rejection never counts
// toward the merge-retry limit, because the runner's own fresh fetch already auto-rebases onto
// the moved target (dossier goal: a speculative rejection must requeue the merge, never stall
// the dossier or exhaust a rework budget meant for genuine conflicts). This exercises rounds
// well under dispatch.SpeculativeMergeRunsPerHourLimit, where every round still requeues;
// TestSpeculativeRejectConflictRoutesToRebase and TestSpeculativeRejectsBoundedPerHour cover
// what happens once the streak reaches that bound.
func TestSpeculativeMergeRejectionRequeuesMerge(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/kernel/board.go"}}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	base := strings.Repeat("c", 40)

	reworkRuns := func() (n int) {
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunWorker && run.Provenance != nil && *run.Provenance == domain.RunFromRework {
				n++
			}
		}
		return n
	}
	queuedMergeRuns := func() (n int) {
		for _, run := range ff.db.tx.runs {
			if run.Role == domain.RunMerge && run.DossierID != nil && *run.DossierID == d.ID && run.EndedAt == nil {
				n++
			}
		}
		return n
	}

	// A speculative rejection, round after round, well past the §4.5 rework escalation
	// threshold (2): every round must requeue a fresh merge run in place of the one that just
	// ended, never fall back to a worker rework, and never hold the dossier on a human.
	for round := 0; round < 5; round++ {
		d = ff.dossier(d.ID)
		d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
		put(&ff.db.tx.dossiers, d.ID, d)

		if queuedMergeRuns() != 0 {
			t.Fatalf("round %d: a merge run from the previous round is still queued", round)
		}

		nonce := string(ff.ids.NewID())
		run := domain.Run{
			ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunMerge, Runtime: "merge", NodeID: ff.node.ID,
			LeaseEpoch: 1, LeaseNonceHash: dispatch.LeaseNonceHash(nonce), RouterStateVer: dispatch.RouterStateVer,
			PolicyPackVer: d.PolicyPackVer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at,
		}
		put(&ff.db.tx.runs, run.ID, run)
		opID := domain.Hash(strings.Repeat(string(rune('a'+round)), 64))
		put(&ff.db.tx.sideEffects, opID, domain.SideEffect{
			OpID: opID, DossierID: d.ID, RunID: run.ID, LeaseEpoch: 1, IntentRev: d.Intent.Rev,
			Action: domain.ActionMerge, Target: "refs/heads/main", State: domain.SideEffectRequested,
			RequestedAt: ff.clock.at, UpdatedAt: ff.clock.at, LeaseNonceHash: run.LeaseNonceHash, NodeID: ff.node.ID,
		})

		// The node reports the one candidate it tried as fenced: the target moved before it
		// ever applied.
		unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
			OpID: opID, RunID: run.ID, LeaseEpoch: 1, LeaseNonce: nonce,
			State: domain.SideEffectFenceRejected, ResultRef: base, Reason: merge.ReasonSpeculativeRejected,
		}))(t)

		d = ff.dossier(d.ID)
		equal(t, "no rework for a speculative rejection", d.State, domain.DossierDelivered)
		if reworkRuns() != 0 {
			t.Fatalf("round %d: speculative rejection scheduled a worker rework", round)
		}

		// Let this round's own backoff elapse before the run's overall receipt arrives, the
		// same exponential delay (dispatch.SpeculativeMergeBackoff) the kernel holds the
		// requeue for.
		ff.clock.at = ff.clock.at.Add(dispatch.SpeculativeMergeBackoff(round + 1))

		// The merge run itself then reports its overall outcome: failed, same as the node's
		// receipt for the whole batch.
		unwrap(ff.svc.RecordReceipt(ctx, actorFor(run), RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunFailed,
		}))(t)

		d = ff.dossier(d.ID)
		equal(t, "dossier stays delivered", d.State, domain.DossierDelivered)
		if d.WaitingOn == domain.WaitHuman {
			t.Fatalf("round %d: speculative rejection held the dossier on a human", round)
		}
		if n := queuedMergeRuns(); n != 1 {
			t.Fatalf("round %d: want exactly one freshly queued merge run, got %d", round, n)
		}
		if reworkRuns() != 0 {
			t.Fatalf("round %d: a worker rework was scheduled instead of requeuing the merge", round)
		}

		asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
		for _, ask := range asks {
			if ask.State == domain.AskOpen {
				t.Fatalf("round %d: speculative rejection opened an ask %+v", round, ask)
			}
		}

		// End the freshly queued merge run so the next round starts clean.
		for id, r := range ff.db.tx.runs {
			if r.Role == domain.RunMerge && r.DossierID != nil && *r.DossierID == d.ID && r.EndedAt == nil {
				r.EndedAt = &ff.clock.at
				r.Outcome = ptr(domain.RunSucceeded)
				put(&ff.db.tx.runs, id, r)
			}
		}
	}
}

// TestSpeculativeConflictReworkOnFirstRejection covers the fix-forward of W69 (dossier goal,
// requirement 1): a speculative_merge_rejected report the node has already confirmed, by its
// own right-away recheck against the current tip (the same replay nodeagent/fence.go's
// ApplyCandidate performs), is a genuine conflict rather than a race a fresh fetch would
// clear. It routes straight to the existing merge-conflict rebase rework on this very first
// rejection -- no backoff, no streak, no threshold -- unlike an unconfirmed rejection, which
// TestSpeculativeTransientRejectBacksOff still backs off and requeues.
func TestSpeculativeConflictReworkOnFirstRejection(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/kernel/board.go"}}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	introRev := d.Intent.Rev

	d = ff.dossier(d.ID)
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
	put(&ff.db.tx.dossiers, d.ID, d)

	fenceSpeculativeMergeRejection(t, ff, d, 0, true)

	d = ff.dossier(d.ID)
	equal(t, "routed to a worker on the first rejection", d.State, domain.DossierRunning)
	if d.WaitingOn == domain.WaitHuman {
		t.Fatalf("a confirmed conflict held the dossier on a human instead of rebasing")
	}
	if n := queuedMergeRunCount(ff, d.ID); n != 0 {
		t.Fatalf("want no fresh merge run once the node confirmed a conflict, got %d", n)
	}
	if n := reworkRunCount(ff); n != 1 {
		t.Fatalf("want exactly one rebase rework queued on the first confirmed conflict, got %d", n)
	}
	equal(t, "intent rev does not grow from a merge retry", d.Intent.Rev, introRev)

	asks := unwrap(ff.db.tx.Asks(ctx, &d.ID))(t)
	for _, ask := range asks {
		if ask.State == domain.AskOpen {
			t.Fatalf("routing to rework opened an ask %+v", ask)
		}
	}
}

// TestSpeculativeTransientRejectBacksOff covers the other half of the same fix-forward
// (dossier goal, requirement 2): a speculative_merge_rejected report the node has not
// confirmed (Conflict: false, the ordinary first-attempt guess merge.ReasonSpeculativeRejected
// has always been) keeps the exponential backoff and requeues the merge itself, round after
// round, well under dispatch.SpeculativeMergeRunsPerHourLimit -- never a worker rework --
// exactly as it did before this fix-forward, unlike a confirmed conflict, which
// TestSpeculativeConflictReworkOnFirstRejection reworks on the first rejection instead.
func TestSpeculativeTransientRejectBacksOff(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	draft := ff.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/kernel/board.go"}}}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

	for round := 0; round < 3; round++ {
		d = ff.dossier(d.ID)
		d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitL2
		put(&ff.db.tx.dossiers, d.ID, d)

		fenceSpeculativeMergeRejection(t, ff, d, round, false)

		d = ff.dossier(d.ID)
		equal(t, "no rework for an unconfirmed rejection", d.State, domain.DossierDelivered)
		if n := queuedMergeRunCount(ff, d.ID); n != 1 {
			t.Fatalf("round %d: want exactly one freshly queued merge run, got %d", round, n)
		}
		if reworkRunCount(ff) != 0 {
			t.Fatalf("round %d: a worker rework was scheduled instead of requeuing the merge", round)
		}
		endQueuedMergeRun(ff, d.ID)
	}
}
