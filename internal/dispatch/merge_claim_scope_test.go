package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A merge run waits only on overlapping claims held by another ACTIVE MERGE run (SPEC §4.9): a
// worker's claim is a guess made against an isolated worktree and only a merge actually changes
// main, so an overlapping worker claim — however broad, even a predicted whole-directory one —
// must never block a queued merge lease.
func TestMergeNotBlockedByActiveWorkerClaim(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	tx, d, node, pool, run := queueDeliveredRun(t, now, domain.RunMerge)
	d.RepoTargets[0].PathsHint = []string{"internal/kernel"}
	tx.dossiers[d.ID] = d

	// Another dossier's still-running worker holds a broad, overlapping, unreleased claim.
	tx.runs["other-worker"] = domain.Run{
		ID: "other-worker", DossierID: new(domain.ID("other")), Role: domain.RunWorker,
		IntentRev: 0, StartedAt: now.Add(-time.Minute),
	}
	tx.claims["held"] = domain.PathClaim{
		ID: "held", RepoID: "repo-1", DossierID: "other", RunID: "other-worker",
		Paths: []string{"internal/kernel"}, ClaimedAt: now,
	}

	res, err := New(&seqIDs{prefix: "merge-not-blocked"}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Leased || res.Run == nil || res.Run.ID != run.ID {
		t.Fatalf("merge run %s should lease despite an overlapping active worker claim: %+v", run.ID, res)
	}
}

// Claims of ended runs are always released, so a merge never waits on one (SPEC §4.9), whatever
// outcome ended the owning run — cancelled, lease_lost, and failed included — even in the narrow
// window where the claim row itself has not yet been marked released.
func TestEndedRunClaimsReleased(t *testing.T) {
	for _, outcome := range []domain.RunOutcome{domain.RunCancelled, domain.RunLeaseLost, domain.RunFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			tx, d, node, pool, run := queueDeliveredRun(t, now, domain.RunMerge)
			d.RepoTargets[0].PathsHint = []string{"internal/kernel"}
			tx.dossiers[d.ID] = d

			ended := now.Add(-time.Minute)
			outcome := outcome
			tx.runs["ended-merge"] = domain.Run{
				ID: "ended-merge", DossierID: new(domain.ID("other")), Role: domain.RunMerge,
				IntentRev: 0, StartedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome,
			}
			// The claim row is deliberately left unreleased to prove the merge wait does not
			// depend on that bookkeeping: an ended run's claim is treated as inactive regardless.
			tx.claims["held"] = domain.PathClaim{
				ID: "held", RepoID: "repo-1", DossierID: "other", RunID: "ended-merge",
				Paths: []string{"internal/kernel"}, ClaimedAt: ended,
			}

			res, err := New(&seqIDs{prefix: "ended-" + string(outcome)}).Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Leased || res.Run == nil || res.Run.ID != run.ID {
				t.Fatalf("merge run %s should lease: an %s run's claim is never active: %+v", run.ID, outcome, res)
			}
		})
	}
}
