package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// An item's queued merge run waits while another item's leased merge run is active on the same
// repository, even when their paths are disjoint (SPEC §4.9). The item's wait names which item's
// merge is running, using the same dispatch.ActiveRepoMerge PullLease uses (SPEC §1.3 K7), and
// the detail clears once that running merge finishes.
func TestPathConflictHoldNamesConflictingDossier(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
		AllowedRepos: []domain.ID{"repo-1"},
	}))(t)

	// Running: an active leased merge run on repo-1.
	runningDraft := ff.draft()
	runningDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/cli"}}}
	running := unwrap(ff.svc.CreateDossier(ctx, owner, runningDraft))(t)
	runningRun := domain.Run{
		ID: ff.ids.NewID(), DossierID: &running.ID, Role: domain.RunMerge, Runtime: "merge",
		IntentRev: running.Intent.Rev, StartedAt: ff.clock.at, LeaseEpoch: 1, NodeID: ff.node.ID,
	}
	put(&ff.db.tx.runs, runningRun.ID, runningRun)
	runningClaim := domain.PathClaim{
		ID: ff.ids.NewID(), RepoID: "repo-1", DossierID: running.ID, RunID: runningRun.ID,
		Paths: []string{"internal/cli"}, ClaimedAt: ff.clock.at,
	}
	put(&ff.db.tx.pathClaims, runningClaim.ID, runningClaim)

	// Held: delivered with a queued merge run on repo-1, touching a disjoint path.
	heldDraft := ff.draft()
	heldDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/broker"}}}
	held := unwrap(ff.svc.CreateDossier(ctx, owner, heldDraft))(t)
	held = ff.dossier(held.ID)
	held.State, held.WaitingOn = domain.DossierDelivered, domain.WaitNone
	put(&ff.db.tx.dossiers, held.ID, held)
	mergeRun := domain.Run{
		ID: ff.ids.NewID(), DossierID: &held.ID, Role: domain.RunMerge, Runtime: "merge",
		IntentRev: held.Intent.Rev, StartedAt: ff.clock.at,
	}
	put(&ff.db.tx.runs, mergeRun.ID, mergeRun)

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

	// Once the running item's merge finishes, the held item's wait detail clears.
	req := RunReceipt{RunID: runningRun.ID, LeaseEpoch: runningRun.LeaseEpoch, Outcome: domain.RunSucceeded,
		Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured)}
	unwrap(ff.svc.RecordReceipt(ctx, actorFor(runningRun), req))(t)

	cleared := unwrap(ff.svc.DossierView(ctx, held.ID))(t)
	if cleared.Wait != nil && cleared.Wait.Detail != nil && strings.HasPrefix(cleared.Wait.Detail.Token, "merge_busy:") {
		t.Fatalf("expected the merge_busy detail to clear once the running merge finished, got %+v", cleared.Wait.Detail)
	}
}
