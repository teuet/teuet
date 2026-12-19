package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
)

func TestBaseTierMidForEveryRole(t *testing.T) {
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunAuditor, domain.RunCoordinator, domain.RunProposer} {
		if got := domain.BaseTier(nil, role, false); got != domain.TierMid {
			t.Errorf("%s: got %s, want mid", role, got)
		}
	}
}

func TestBaseTierComplexitySKeepsMetaRolesMid(t *testing.T) {
	size := domain.ComplexityS
	d := domain.Dossier{ComplexityTier: &size}
	for _, role := range []domain.RunRole{domain.RunAuditor, domain.RunProposer, domain.RunCoordinator} {
		if got := domain.BaseTier(&d, role, false); got != domain.TierMid {
			t.Errorf("%s: got %s, want mid", role, got)
		}
	}
	if got := domain.BaseTier(&d, domain.RunWorker, true); got != domain.TierLow {
		t.Errorf("rebase worker: got %s, want low", got)
	}
}

func TestBaseTierLowForSComplexityAndRebase(t *testing.T) {
	size := domain.ComplexityS
	for _, tc := range []struct {
		d      domain.Dossier
		rebase bool
	}{{d: domain.Dossier{ComplexityTier: &size}}, {rebase: true}} {
		if got := domain.BaseTier(&tc.d, domain.RunWorker, tc.rebase); got != domain.TierLow {
			t.Errorf("got %s, want low", got)
		}
	}
}

func TestBaseTierMinModelTierRaisesFloor(t *testing.T) {
	size := domain.ComplexityS
	for _, tier := range []domain.ModelTier{domain.TierHigh, domain.TierStrong} {
		d := domain.Dossier{ComplexityTier: &size, MinModelTier: &tier}
		for _, rebase := range []bool{false, true} {
			if got := domain.BaseTier(&d, domain.RunWorker, rebase); got != tier {
				t.Errorf("rebase %v: got %s, want %s", rebase, got, tier)
			}
		}
	}
}

func TestBaseTierCapabilityEscalation(t *testing.T) {
	size := domain.ComplexityS
	failure := domain.FailureCapability
	d := domain.Dossier{ComplexityTier: &size}
	d.Intent.Rev = 2
	d.Attempts = []domain.Attempt{{IntentRev: 1, FailureClass: &failure}}
	for _, want := range []domain.ModelTier{domain.TierLow, domain.TierMid, domain.TierHigh, domain.TierStrong, domain.TierStrong} {
		if got := genome.RequestedTier(d, domain.RunWorker); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
		d.Attempts = append(d.Attempts, domain.Attempt{IntentRev: 2, FailureClass: &failure})
	}
}

func TestRoutingAndGenomeTierAgree(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	_, d, node, pool := seedBasicFixture(now)
	size := domain.ComplexityS
	for _, complexity := range []*domain.ComplexityTier{nil, &size} {
		d.ComplexityTier = complexity
		for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunAuditor, domain.RunCoordinator, domain.RunProposer} {
			want := genome.RequestedTier(d, role)
			result := filterArms([]domain.Node{node}, []domain.PoolSnapshot{pool}, &d, role, want, "", nil, false, now, false)
			if len(result.survivors) == 0 {
				t.Fatalf("%s: no routing candidates: %+v", role, result)
			}
			for _, candidate := range result.survivors {
				if candidate.targetTier != want {
					t.Errorf("%s: routing target %s, genome %s", role, candidate.targetTier, want)
				}
			}
		}
	}
}

func TestRebaseRespectsMinimumTier(t *testing.T) {
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)
	tx, d, _, pool := seedBasicFixture(now)
	d.MinModelTier = tierPtr(domain.TierHigh)
	tx.dossiers[d.ID] = d
	pool.Models = []string{"codex-low", "codex-mid", "codex-high", "codex-strong"}
	pool.ModelCapabilities = nil
	tx.pools[pool.ID] = pool
	res, err := New(&seqIDs{}).Enqueue(context.Background(), tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: now, LowestEffort: true})
	if err != nil || !res.Queued || res.Run.ModelTier == nil || *res.Run.ModelTier != string(domain.TierHigh) {
		t.Fatalf("result = %+v, error = %v", res, err)
	}
}
