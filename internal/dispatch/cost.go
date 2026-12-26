package dispatch

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// Cost is observed, never gating (SPEC §10.1): each run records an estimated cost (its
// reservation) at dispatch and its measured cost when it settles, and the views roll
// both up. Nothing here stops, downgrades, or parks work on dollars; the dossier's own
// token and wall-time caps are the only budget that holds it back.

const rollingWindow = 24 * time.Hour

func runAccountedCost(r domain.Run) float64 {
	if r.Cost != nil {
		return *r.Cost
	}
	return r.ReservedCost
}

func roundUSD(v float64) float64 {
	if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*1e6) / 1e6
}

func medianFloat(values []float64) float64 {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2.0
}

func floatPtr(v float64) *float64 {
	return &v
}

// reservation estimates a run's cost until it reports one: the dossier's complexity-tier
// median scaled to the run's model tier once the tier has enough samples, otherwise the
// model tier's fixed default. Deterministic roles spend nothing.
func (b DossierBudget) reservation(role domain.RunRole, tier domain.ModelTier) float64 {
	if isDeterministicRole(role) || tier == "" {
		return 0
	}
	rank := tierRank(tier)
	if rank < 0 {
		rank = tierRank(domain.TierMid)
	}
	reserve := [...]float64{0.05, 0.10, 0.25, 0.50}
	scale := [...]float64{0.5, 1, 2, 3}
	if median := b.median; median != nil && *median > 0 {
		return roundUSD(*median * scale[rank])
	}
	return roundUSD(reserve[rank])
}

// capReached names the dossier cap that holds a candidate run back, or "" when it may
// dispatch. Meta and shadow runs are not the dossier's execution, and verifier and merge
// runs use no model: none of them is ever held.
func (b DossierBudget) capReached(caps domain.Budget, role domain.RunRole, shadow bool) string {
	if domain.MetaRole(role) || isDeterministicRole(role) || shadow {
		return ""
	}
	return b.CapReached(caps)
}

func loadEnqueueBudget(ctx context.Context, r store.Reader, dossier domain.Dossier, now time.Time) (DossierBudget, error) {
	if sweep, ok := r.(interface {
		EnqueueBudget(context.Context, domain.Dossier, time.Time) (DossierBudget, error)
	}); ok {
		return sweep.EnqueueBudget(ctx, dossier, now)
	}
	runs, err := r.Runs(ctx, nil)
	if err != nil {
		return DossierBudget{}, err
	}
	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return DossierBudget{}, err
	}
	if dossier.ID != "" {
		dossiers = append(dossiers, dossier)
	}
	return NewBudgetFacts(dossiers, runs, now, "").Dossier(dossier), nil
}
