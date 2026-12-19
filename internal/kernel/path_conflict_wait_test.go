package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// A dossier's queued merge run can be skipped because another dossier's ACTIVE MERGE run holds
// an overlapping path claim (SPEC §4.9): only another running merge's claim ever blocks a merge
// lease, never a worker's. The dossier's wait names which dossier and path it is held on, using
// the same dispatch.ActivePathConflict PullLease uses to skip the run (SPEC §1.3 K7), and the
// detail clears once that other dossier's merge run finishes and releases its claim.
func TestPathConflictHoldNamesConflictingDossier(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
		AllowedRepos: []domain.ID{"repo-1"},
	}))(t)

	// Running: an active merge run claims internal/cli/ (and anything under it) in repo-1.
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

	// Held: delivered, reviewed, verified and audited, with a queued merge run whose path
	// overlaps the running dossier's merge claim.
	heldDraft := ff.draft()
	heldDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/cli/deploy.go"}}}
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
		t.Fatalf("expected a wait detail naming the path conflict, got %+v", view.Wait)
	}
	detail := view.Wait.Detail
	if !strings.HasPrefix(detail.Token, "path_conflict:") {
		t.Fatalf("detail token = %q, want a path_conflict token", detail.Token)
	}
	if detail.Ref != running.ID {
		t.Fatalf("detail ref = %q, want the running dossier %q", detail.Ref, running.ID)
	}
	if !strings.Contains(detail.Token, string(running.ID)) || !strings.Contains(detail.Token, "internal/cli") {
		t.Fatalf("detail token = %q, want it to name dossier %q and the path", detail.Token, running.ID)
	}

	// Once the running dossier's merge finishes, its path claim releases and the held
	// dossier's detail no longer names a path conflict.
	req := RunReceipt{RunID: runningRun.ID, LeaseEpoch: runningRun.LeaseEpoch, Outcome: domain.RunSucceeded,
		Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured)}
	unwrap(ff.svc.RecordReceipt(ctx, actorFor(runningRun), req))(t)

	cleared := unwrap(ff.svc.DossierView(ctx, held.ID))(t)
	if cleared.Wait != nil && cleared.Wait.Detail != nil && strings.HasPrefix(cleared.Wait.Detail.Token, "path_conflict:") {
		t.Fatalf("expected the path conflict detail to clear once the running dossier's run finished, got %+v", cleared.Wait.Detail)
	}
}
