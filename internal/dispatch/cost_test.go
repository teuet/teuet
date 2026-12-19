package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestCostIsObservedNeverGating covers SPEC §10.1: spend far past every former dollar cap
// (team rolling cap, dossier cost cap, a zero default run cap) still dispatches at the
// requested tier with an estimated cost and no run hard cap, while the dossier's own
// wall-time cap still holds it back.
func TestCostIsObservedNeverGating(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seed := func(budget domain.Budget) (*fakeTx, domain.Dossier, domain.Node, domain.PoolSnapshot) {
		tx, d, node, pool := seedBasicFixture(now)
		d.Budget = budget
		tx.dossiers[d.ID] = d
		tx.policies["team"] = domain.BudgetPolicy{Scope: "team", DailyCapUSD: 1, DefaultRunCap: new(0.0), DefaultDossierCap: new(1.0)}
		addMeasuredRun(tx, now, "spent", &d.ID, domain.RunWorker, 500) // ran one minute
		return tx, d, node, pool
	}

	t.Run("cost past every dollar cap keeps dispatching", func(t *testing.T) {
		tx, d, node, pool := seed(domain.Budget{CostCap: new(1.0)})
		s := New(&seqIDs{prefix: "obs"})
		enq, err := s.Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue = %+v, %v; want queued despite $500 spent against $1 caps", enq, err)
		}
		if run := enq.Run; *run.ModelTier != string(domain.TierMid) || run.ReservedCost != 0.10 || run.CostCapUSD != nil {
			t.Fatalf("queued run tier=%s reserved=%g cap=%v; want mid, the tier estimate, and no run cap", *run.ModelTier, run.ReservedCost, run.CostCapUSD)
		}
		pull, err := s.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || !pull.Leased || pull.Run.CostCapUSD != nil {
			t.Fatalf("Pull = %+v, %v; want a lease with no run cap", pull, err)
		}
	})

	t.Run("an exhausted wall-time cap still holds the dossier", func(t *testing.T) {
		tx, d, _, pool := seed(domain.Budget{WallCap: new(time.Minute)})
		enq, err := New(&seqIDs{prefix: "wall"}).Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
		if err != nil || enq.Queued || enq.WaitReason != domain.WaitBudget || enq.Cause != "dossier wall-time cap reached" {
			t.Fatalf("Enqueue = %+v, %v; want a budget wait on the wall-time cap", enq, err)
		}
	})
}
