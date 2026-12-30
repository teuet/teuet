package dispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// countingTx counts list reads of runs, dossiers, and claims during a lease.
type countingTx struct {
	*fakeTx
	reads *ledgerReads
}

func (c countingTx) Runs(ctx context.Context, dossier *domain.ID) ([]domain.Run, error) {
	rs, err := c.fakeTx.Runs(ctx, dossier)
	c.reads.add(len(rs))
	return rs, err
}

func (c countingTx) ActiveRuns(ctx context.Context) ([]domain.Run, error) {
	rs, err := c.fakeTx.ActiveRuns(ctx)
	c.reads.add(len(rs))
	return rs, err
}

func (c countingTx) Dossiers(ctx context.Context) ([]domain.Dossier, error) {
	ds, err := c.fakeTx.Dossiers(ctx)
	c.reads.add(len(ds))
	return ds, err
}

func (c countingTx) ActiveDossiers(ctx context.Context) ([]domain.Dossier, error) {
	ds, err := c.fakeTx.ActiveDossiers(ctx)
	c.reads.add(len(ds))
	return ds, err
}

type ledgerReads struct {
	rows, queries int
}

func (r *ledgerReads) add(rows int) {
	r.rows += rows
	r.queries++
}

func (c countingTx) PathClaims(ctx context.Context, repo *domain.ID) ([]domain.PathClaim, error) {
	claims, err := c.fakeTx.PathClaims(ctx, repo)
	c.reads.add(len(claims))
	return claims, err
}

func (c countingTx) ActivePathClaims(ctx context.Context) ([]domain.PathClaim, error) {
	claims, err := c.fakeTx.ActivePathClaims(ctx)
	c.reads.add(len(claims))
	return claims, err
}

func (c countingTx) DossierPathClaims(ctx context.Context, id domain.ID) ([]domain.PathClaim, error) {
	claims, err := c.fakeTx.DossierPathClaims(ctx, id)
	c.reads.add(len(claims))
	return claims, err
}

func (c countingTx) Audit(ctx context.Context, filter store.AuditFilter) ([]domain.AuditRow, error) {
	rows, err := c.fakeTx.Audit(ctx, filter)
	c.reads.add(len(rows))
	return rows, err
}

func (c countingTx) RecallContext(ctx context.Context, terms []string, cap int) (int, map[string]int, string, error) {
	total, counts, known, err := c.fakeTx.RecallContext(ctx, terms, cap)
	c.reads.add(len(terms) + 1)
	return total, counts, known, err
}

func (c countingTx) RecallSources(ctx context.Context, terms []string) ([]store.RecallSource, error) {
	rows, err := c.fakeTx.RecallSources(ctx, terms)
	c.reads.add(len(rows))
	return rows, err
}

func (c countingTx) RecallHistory(ctx context.Context, ids []domain.ID) ([]domain.AuditRow, error) {
	rows, err := c.fakeTx.RecallHistory(ctx, ids)
	c.reads.add(len(rows))
	return rows, err
}

func (c countingTx) RecallLabel(ctx context.Context, id domain.ID) (domain.DossierState, string, error) {
	c.reads.add(1)
	return c.fakeTx.RecallLabel(ctx, id)
}

func (c countingTx) RecallChanges(ctx context.Context, after time.Time, except domain.ID, files []string, limit int) ([]domain.AuditRow, error) {
	rows, err := c.fakeTx.RecallChanges(ctx, after, except, files, limit)
	c.reads.add(len(rows))
	return rows, err
}

func (c countingTx) AllSteers(ctx context.Context) ([]domain.Steer, error) {
	rows, err := c.fakeTx.AllSteers(ctx)
	c.reads.add(len(rows))
	return rows, err
}

func (c countingTx) ReferenceDecisions(ctx context.Context, items, upstream, krs []domain.ID, limit int) ([]domain.Steer, error) {
	rows, err := c.fakeTx.ReferenceDecisions(ctx, items, upstream, krs, limit)
	c.reads.add(len(rows))
	return rows, err
}

func TestPullReadsOnlyLiveRuns(t *testing.T) {
	small := pullLedgerReads(t, 100)
	large := pullLedgerReads(t, 10_000)
	t.Logf("100 finished runs: %+v; 10,000 finished runs: %+v", small, large)
	if large != small || large.rows > 60 {
		t.Fatal("lease reads grew with finished history")
	}
}

func pullLedgerReads(t *testing.T, finished int) ledgerReads {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, dos, node, pool := seedBasicFixture(now)
	dos.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", PathsHint: []string{"internal/dispatch/cache.go"}}}
	tx.dossiers[dos.ID] = dos
	const conclusion = "internal/dispatch/cache.go keeps the path bounded"
	const decision = "Retain prior worker paths"
	recalled := dos
	recalled.ID, recalled.State = "a-recalled", domain.DossierConfirmed
	recalled.Attempts = []domain.Attempt{{Approach: "Learned: " + conclusion}}
	tx.dossiers[recalled.ID] = recalled
	tx.steers = append(tx.steers, referenceSteer("local-decision", dos.ID, decision, 1))
	mergeItem := dos
	mergeItem.ID = "merge-item"
	tx.dossiers[mergeItem.ID] = mergeItem
	// A queued merge makes Pull check for active repository owners before leasing the worker.
	tx.runs["queued-merge"] = domain.Run{
		ID: "queued-merge", DossierID: &mergeItem.ID, Role: domain.RunMerge,
		IntentRev: mergeItem.Intent.Rev, QueuedAt: now,
	}
	ended := now.Add(-time.Hour)
	outcome := domain.RunSucceeded
	for i := range finished {
		id := domain.ID(fmt.Sprintf("hist-%05d", i))
		closed := dos
		closed.ID, closed.State, closed.KRID = id, domain.DossierConfirmed, "other-kr"
		closed.Attempts = []domain.Attempt{{Approach: "Learned: internal/dispatch/other.go is generated"}}
		tx.dossiers[id] = closed
		tx.audit = append(tx.audit, domain.AuditRow{Kind: domain.EventRunCompleted, DossierID: &closed.ID})
		tx.steers = append(tx.steers, referenceSteer(id, id, "Keep generated files", 1))
		tx.runs[id] = domain.Run{
			ID: id, DossierID: &closed.ID, Role: domain.RunWorker, Runtime: "codex", NodeID: node.ID,
			LeaseEpoch: 1, IntentRev: 1, QueuedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
		}
		tx.claims[id] = domain.PathClaim{
			ID: id, DossierID: id, RepoID: "repo-1", RunID: id, ClaimedAt: ended.Add(-time.Minute), ReleasedAt: &ended,
		}
	}
	s := New(&seqIDs{prefix: "lr"})
	pools := []domain.PoolSnapshot{pool}
	res, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: dos.ID, Role: domain.RunWorker, Pools: pools, Now: now})
	if err != nil || !res.Queued {
		t.Fatalf("Enqueue: err=%v result=%+v", err, res)
	}

	var reads ledgerReads
	pull, err := s.Pull(ctx, countingTx{tx, &reads}, PullRequest{NodeID: node.ID, Pools: pools, Now: now})
	if err != nil || !pull.Leased || pull.Run.ID != res.Run.ID || len(pull.PathClaims) != 1 {
		t.Fatalf("Pull: err=%v result=%+v", err, pull)
	}
	if !strings.Contains(pull.Reference.Text, conclusion) || !strings.Contains(pull.Reference.Text, decision) {
		t.Fatalf("missing recalled conclusion or decision: %s", pull.Reference.Text)
	}
	return reads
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
		LeaseEpoch: 1, IntentRev: 1, QueuedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome,
		RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
	}
	// dos-b's own prior (ended) attempt run, exercising the per-dossier history fetch.
	tx.runs["dos-b-run-1"] = domain.Run{
		ID: "dos-b-run-1", DossierID: &dB.ID, Role: domain.RunWorker, Runtime: "codex", NodeID: "node-1",
		LeaseEpoch: 1, IntentRev: 1, QueuedAt: ended.Add(-time.Minute), EndedAt: &ended, Outcome: &outcome,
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
	var reads ledgerReads
	result, err := f.s.Pull(t.Context(), countingTx{f.tx, &reads}, PullRequest{NodeID: "bob", Now: f.now})
	// One active queue, one live item set (including the fixture), one history per item.
	if err != nil || result.Leased || reads.rows > 601 {
		t.Fatalf("quiet pull: leased=%v, rows=%d, err=%v", result.Leased, reads.rows, err)
	}
}
