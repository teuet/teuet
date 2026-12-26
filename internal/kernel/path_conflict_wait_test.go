package kernel

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// An item's queued merge run waits while another item's leased merge run is active on the same
// repository, even when their paths are disjoint (SPEC §4.9). The item's wait names which item's
// merge is running, using the same decision as PullLease (SPEC §1.3 K7), and
// the detail clears once that running merge finishes.
func TestPathConflictHoldNamesConflictingDossier(t *testing.T) {
	ff, held, commit := reviewFixture(t, domain.ComplexityS, 10)
	ctx := t.Context()
	probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
	completeReviewProbe(t, ff, *probe.Run, commit.SHA256)

	// Running: an active leased merge run on repo-1.
	runningDraft := ff.repoDraft()
	runningDraft.RepoTargets[0].PathsHint = []string{"internal/cli"}
	running := unwrap(ff.svc.CreateDossier(ctx, owner, runningDraft))(t)
	runningRun := domain.Run{
		ID: ff.ids.NewID(), DossierID: &running.ID, Role: domain.RunMerge, Runtime: "merge",
		IntentRev: running.Intent.Rev, QueuedAt: ff.clock.at, LeaseEpoch: 1, NodeID: ff.node.ID,
	}
	put(&ff.db.tx.runs, runningRun.ID, runningRun)
	runningClaim := domain.PathClaim{
		ID: ff.ids.NewID(), RepoID: "repo-1", DossierID: running.ID, RunID: runningRun.ID,
		Paths: []string{"internal/cli"}, ClaimedAt: ff.clock.at,
	}
	put(&ff.db.tx.pathClaims, runningClaim.ID, runningClaim)

	view := unwrap(ff.svc.DossierView(ctx, held.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil {
		t.Fatalf("expected a wait detail naming the running merge, got %+v", view.Wait)
	}
	detail := view.Wait.Detail
	if !strings.HasPrefix(detail.Token, "merge_busy:") {
		t.Fatalf("detail token = %q, want a merge_busy token", detail.Token)
	}
	if detail.Ref != running.ID {
		t.Fatalf("detail ref = %q, want the running item %q", detail.Ref, running.ID)
	}
	if !strings.Contains(detail.Token, string(running.ID)) {
		t.Fatalf("detail token = %q, want it to name item %q", detail.Token, running.ID)
	}

	// A reopening leaves a Feedback mark in the pipeline while the new delivery waits.
	check(t, ff.db.tx.AppendEvent(ctx, processorEvent(ff.ids, domain.EventDossierReopened, domain.EntityDossier, held.ID, &held.ID, ff.clock.at)))
	status := statusFixture{fleetFixture: ff}
	line := status.line(held.ID)
	equal(t, "merge wait group", line.Group, domain.StatusWaiting)
	equal(t, "merge wait why", line.Why, "waiting")
	equal(t, "what follows the wait", line.Next, "merge")
	equal(t, "wait reason", line.Reason, "")
	equal(t, "wait reason unavailable", line.ReasonUnavailable, "")
	if len(line.WaitsFor) != 1 || line.WaitsFor[0].DossierID != running.ID || line.WaitsFor[0].Title == "" {
		t.Errorf("merge blockers = %+v, want the running item %s by name", line.WaitsFor, running.ID)
	}
	brief := unwrap(ff.svc.L3Brief(ctx, owner, owner.ID))(t)
	if len(brief.Waiting) != 1 || !reflect.DeepEqual(brief.Waiting[0], line) {
		t.Errorf("brief status = %+v, want %+v", brief.Waiting, line)
	}

	board := unwrap(ff.svc.BoardView(ctx, owner.ID))(t)
	for _, lane := range board.Lanes {
		for _, kr := range lane.KeyResults {
			if i := slices.IndexFunc(kr.Rows, func(c domain.BoardCell) bool { return c.DossierID == held.ID }); i >= 0 {
				h := kr.Rows[i].Headline
				if h.Stage != domain.StageMerge || h.Status != domain.PipelinePending || h.MergeWait == nil ||
					len(line.WaitsFor) != 1 || *h.MergeWait != line.WaitsFor[0].Title {
					t.Errorf("merge headline = %+v, want the pending merge and the blocking item", h)
				}
			}
		}
	}

	// Once the running item's merge finishes, the held item's wait detail clears.
	req := RunReceipt{RunID: runningRun.ID, LeaseEpoch: runningRun.LeaseEpoch, Outcome: domain.RunSucceeded,
		Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured)}
	unwrap(ff.svc.RecordReceipt(ctx, actorFor(runningRun), req))(t)

	cleared := unwrap(ff.svc.DossierView(ctx, held.ID))(t)
	if cleared.Wait != nil && cleared.Wait.Detail != nil && strings.HasPrefix(cleared.Wait.Detail.Token, "merge_busy:") {
		t.Fatalf("expected the merge_busy detail to clear once the running merge finished, got %+v", cleared.Wait.Detail)
	}
	// Once it has a turn, a merge that fails reports the reason of that run.
	const reason = "git could not update the target"
	merge := pullReviewFixtureRole(t, ff, domain.RunMerge)
	equal(t, "leased the waiting item", ptrID(merge.Run.DossierID), held.ID)
	unwrap(ff.svc.RecordReceipt(ctx, actorFor(*merge.Run), RunReceipt{
		RunID: merge.Run.ID, LeaseEpoch: merge.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: "failure", ErrorMessage: reason,
	}))(t)
	line = status.line(held.ID)
	equal(t, "failed stage", line.Stage, domain.StageMerge)
	equal(t, "failed why", line.Why, "failed")
	equal(t, "failure reason", line.Reason, reason)
	equal(t, "failure reason unavailable", line.ReasonUnavailable, "")
}
