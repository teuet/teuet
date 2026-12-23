package dispatch

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// countingTx wraps a *fakeTx and counts every row Runs, ActiveRuns, Dossiers, and
// ActiveDossiers hand back, so a test can pin how much of the ledger scheduler.Pull
// actually reads per call, independent of how big the team's terminal history is.
type countingTx struct {
	*fakeTx
	rows *int
}

func (c countingTx) Runs(ctx context.Context, dossier *domain.ID) ([]domain.Run, error) {
	rs, err := c.fakeTx.Runs(ctx, dossier)
	*c.rows += len(rs)
	return rs, err
}

func (c countingTx) ActiveRuns(ctx context.Context) ([]domain.Run, error) {
	rs, err := c.fakeTx.ActiveRuns(ctx)
	*c.rows += len(rs)
	return rs, err
}

func (c countingTx) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	ds, err := c.fakeTx.Dossiers(ctx)
	*c.rows += len(ds)
	return ds, err
}

func (c countingTx) ActiveDossiers(ctx context.Context) ([]domain.Dossier, error) {
	ds, err := c.fakeTx.ActiveDossiers(ctx)
	*c.rows += len(ds)
	return ds, err
}

// TestPullReadsOnlyLiveRuns pins scheduler.Pull to reading O(live) rows, not the
// ledger's full terminal history (SPEC §4.3): with 1,000 already-ended runs sitting
// in the ledger (none belonging to the dossier being pulled) and 2 runs actually
// queued, Pull must read a small, bounded number of rows regardless of how large the
// team's terminal history has grown.
func TestPullReadsOnlyLiveRuns(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, dos, node, pool := seedBasicFixture(now)

	// 1,000 ended runs, dossier-less, standing in for the team's accumulated terminal
	// history (SPEC §4.3's "thousands of terminal rows"). None are queued or leased,
	// and none belong to the dossier under test, so a live-only read must skip them all.
	ended := now.Add(-time.Hour)
	outcome := domain.RunSucceeded
	for i := range 1000 {
		id := domain.ID(fmt.Sprintf("hist-%04d", i))
		tx.runs[id] = domain.Run{
			ID: id, Role: domain.RunWorker, Runtime: "codex", NodeID: "node-1", LeaseEpoch: 1,
			IntentRev: 1, StartedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
		}
	}

	s := New(&seqIDs{prefix: "lr"})
	res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: dos.ID, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil || !res.Queued {
		t.Fatalf("seed Enqueue failed: err=%v res=%+v", err, res)
	}
	// A second queued run for a different dossier, seeded directly rather than through
	// Enqueue, since only one active worker run is allowed per dossier/intent revision.
	dos2 := dos
	dos2.ID = "dos-2"
	tx.dossiers[dos2.ID] = dos2
	second := domain.Run{
		ID: "lr-0002", DossierID: &dos2.ID, Role: domain.RunWorker, Runtime: "codex",
		IntentRev: dos2.Intent.Rev, StartedAt: now, RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
	}
	tx.runs[second.ID] = second

	var rows int
	wrapped := countingTx{fakeTx: tx, rows: &rows}
	pull, err := s.Pull(ctx, wrapped, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil {
		t.Fatalf("Pull error: %v", err)
	}
	if !pull.Leased {
		t.Fatalf("Pull did not lease from a queue of 2, want a lease")
	}
	const liveBound = 20 // generous headroom over the handful of live/targeted rows this call needs
	if rows >= 1000 {
		t.Fatalf("Pull read %d rows, scanned the terminal history (SPEC §4.3 wants O(live))", rows)
	}
	if rows > liveBound {
		t.Fatalf("Pull read %d rows, want <= %d (O(live), not O(ledger history))", rows, liveBound)
	}
}

// TestPullLeasesSameRunAsBefore guards the live-reads refactor: on a fixture mixing
// several dossiers at different objective priorities, a terminal (confirmed)
// dossier's ended run history, and a dossier with its own completed prior attempt,
// scheduler.Pull must still lease the same run its dispatch-order rules (SPEC §4.3,
// §7.3) always picked -- the highest-priority objective's lowest dossier ID.
func TestPullLeasesSameRunAsBefore(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, baseDossier, node, pool := seedBasicFixture(now)
	human := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}

	tx.objectives["obj-1"] = domain.Objective{ID: "obj-1", Title: "Lower", Priority: 2, CreatedBy: human, CreatedAt: now}
	tx.objectives["obj-2"] = domain.Objective{ID: "obj-2", Title: "Higher", Priority: 1, CreatedBy: human, CreatedAt: now}
	tx.krs["kr-2"] = domain.KeyResult{ID: "kr-2", ObjectiveID: "obj-2", Title: "Top KR", CreatedBy: human, CreatedAt: now}

	dA := baseDossier
	dA.ID, dA.RepoTargets = "dos-a", []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/a"}}}
	dB := baseDossier
	dB.ID, dB.KRID, dB.RepoTargets = "dos-b", "kr-2", []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"pkg/b"}}}
	// dos-b carries one already-completed, measured attempt: its own history must not
	// change which run Pull leases next.
	dB.Attempts = []domain.Attempt{{AttemptNo: 1, IntentRev: 1, Verification: domain.Verification{Result: domain.VerificationFail}}}

	delete(tx.dossiers, baseDossier.ID)
	tx.dossiers[dA.ID] = dA
	tx.dossiers[dB.ID] = dB

	// A confirmed (terminal) dossier with its own ended run history: live only, never
	// examined for leasing, but must not perturb dispatch order either.
	dTerm := baseDossier
	dTerm.ID, dTerm.State = "dos-z", domain.DossierConfirmed
	tx.dossiers[dTerm.ID] = dTerm
	ended := now.Add(-time.Hour)
	outcome := domain.RunSucceeded
	tx.runs["term-run"] = domain.Run{
		ID: "term-run", DossierID: &dTerm.ID, Role: domain.RunWorker, Runtime: "codex", NodeID: "node-1",
		LeaseEpoch: 1, IntentRev: 1, StartedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome,
		RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
	}
	// dos-b's own prior (ended) attempt run, exercising the per-dossier history fetch.
	tx.runs["dos-b-run-1"] = domain.Run{
		ID: "dos-b-run-1", DossierID: &dB.ID, Role: domain.RunWorker, Runtime: "codex", NodeID: "node-1",
		LeaseEpoch: 1, IntentRev: 1, StartedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome,
		RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
	}

	s := New(&seqIDs{prefix: "same"})
	for _, id := range []domain.ID{dA.ID, dB.ID} {
		res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: id, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !res.Queued {
			t.Fatalf("seed Enqueue(%s) failed: err=%v res=%+v", id, err, res)
		}
	}

	pull, err := s.Pull(ctx, tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
	if err != nil {
		t.Fatalf("Pull error: %v", err)
	}
	if !pull.Leased || pull.Run == nil || pull.Run.DossierID == nil {
		t.Fatalf("Pull did not lease: %+v", pull)
	}
	if *pull.Run.DossierID != dB.ID {
		t.Fatalf("leased dossier = %s, want %s (higher-priority objective)", *pull.Run.DossierID, dB.ID)
	}
}

func TestQuietPullWith200WaitingItems(t *testing.T) {
	f := newChoiceFleet(t)
	for i := range 200 {
		f.queue(domain.ID(fmt.Sprint(i)))
	}
	f.tx.limits = []domain.RunLimit{{Scope: f.d.KRID, Max: 0}}
	rows := 0
	result, err := f.s.Pull(t.Context(), countingTx{f.tx, &rows}, PullRequest{NodeID: "bob", Now: f.now})
	// One active queue, one live item set (including the fixture), one history per item.
	if err != nil || result.Leased || rows > 601 {
		t.Fatalf("quiet pull: leased=%v, rows=%d, err=%v", result.Leased, rows, err)
	}
}
