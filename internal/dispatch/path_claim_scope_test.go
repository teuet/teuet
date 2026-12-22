package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Path claims only ever order merge runs (SPEC §4.9): workers run in isolated worktrees and
// merges already serialize and rebase through the merge queue, so blocking a worker lease on a
// predicted path overlap buys nothing and only idles the rest of the fleet. Two queued worker
// runs whose hints overlap in the same repository both lease in one pull cycle.
func TestPullLeasesWorkerWhoseHintOverlapsActiveWorkerClaim(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	tx, d1, node, pool := seedBasicFixture(now)

	d1.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/dispatch"}}}
	d2 := d1
	d2.ID = "dos-2"
	// Overlaps d1's hint (child path of the same directory).
	d2.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/dispatch/claims.go"}}}
	tx.dossiers[d1.ID] = d1
	tx.dossiers[d2.ID] = d2

	s := New(&seqIDs{prefix: "worker-overlap"})
	for _, id := range []domain.ID{d1.ID, d2.ID} {
		res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: id, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res.Queued {
			t.Fatalf("Enqueue(%s): err=%v res=%+v", id, err, res)
		}
	}

	// First pull leases dos-1 and records an active worker path claim over internal/dispatch.
	p1, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !p1.Leased || p1.Run.DossierID == nil || *p1.Run.DossierID != d1.ID {
		t.Fatalf("Pull 1: err=%v res=%+v", err, p1)
	}

	// Second pull, on the same tick, must still lease dos-2 despite the overlapping active
	// worker claim: path claims no longer block worker leases.
	p2, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !p2.Leased || p2.Run.DossierID == nil || *p2.Run.DossierID != d2.ID {
		t.Fatalf("Pull 2: expected dos-2 leased despite overlapping worker claim, got err=%v res=%+v", err, p2)
	}
}

// A rework worker claim starts from the dossier's current paths_hint again; it does not inherit
// the narrow paths an earlier merge run claimed for that dossier (SPEC §4.9). Without this, a
// rework claim widens to the union of every path any past merge on the dossier ever touched,
// serializing far more of the fleet than the dossier's own hint ever claimed.
func TestReworkClaimDoesNotInheritMergePaths(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool := seedBasicFixture(now)
	d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/dispatch"}}}
	tx.dossiers[d.ID] = d

	// An earlier merge run on this dossier delivered and claimed a narrow, disjoint path.
	succeeded := domain.RunSucceeded
	ended := now.Add(-time.Hour)
	mergeRun := domain.Run{
		ID: "merge-run-1", DossierID: &d.ID, Role: domain.RunMerge, Outcome: &succeeded,
		IntentRev: d.Intent.Rev, StartedAt: ended.Add(-time.Minute), EndedAt: &ended,
	}
	tx.runs[mergeRun.ID] = mergeRun
	released := ended
	tx.claims["merge-claim-1"] = domain.PathClaim{
		ID: "merge-claim-1", RepoID: "repo-1", DossierID: d.ID, RunID: mergeRun.ID,
		Paths: []string{"internal/kernel/okr.go"}, ClaimedAt: ended, ReleasedAt: &released,
	}

	// Rework: the dossier goes back to a queued worker run on the same hint.
	s := New(&seqIDs{prefix: "rework"})
	queued, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !queued.Queued {
		t.Fatalf("Enqueue: err=%v res=%+v", err, queued)
	}
	res, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !res.Leased {
		t.Fatalf("Pull: err=%v res=%+v", err, res)
	}
	if len(res.PathClaims) != 1 {
		t.Fatalf("expected one path claim, got %+v", res.PathClaims)
	}
	got := res.PathClaims[0].Paths
	if len(got) != 1 || got[0] != "internal/dispatch" {
		t.Fatalf("rework claim = %v, want exactly the hint [internal/dispatch], not the earlier merge's path", got)
	}
}
