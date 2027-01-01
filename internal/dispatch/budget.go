package dispatch

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// BudgetFacts accounts for one ledger snapshot: the team's rolling execution spend and
// each dossier's token and wall-time usage. Replacing a run excludes its charge and
// usage but retains any measured cost in the historical tier median.
type BudgetFacts struct {
	teamSpend float64
	teamBasis domain.Basis
	usage     map[domain.ID]DossierBudget
	medians   map[domain.ComplexityTier]*float64
}

type DossierBudget struct {
	item          string
	tokens        int64
	wall          time.Duration
	missingTokens []string
	median        *float64
}

// NewBudgetFacts derives spend and usage from the caller's transaction or read snapshot.
func NewBudgetFacts(dossiers []domain.Dossier, runs []domain.Run, now time.Time, replacing domain.ID) BudgetFacts {
	b := BudgetFacts{
		usage: make(map[domain.ID]DossierBudget), medians: make(map[domain.ComplexityTier]*float64),
		teamBasis: domain.BasisMeasured,
	}
	dossierByID := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		dossierByID[d.ID] = d
	}
	samples := make(map[domain.ComplexityTier][]float64)
	cutoff := now.Add(-rollingWindow)
	for _, run := range runs {
		var d domain.Dossier
		if run.DossierID != nil {
			d = dossierByID[*run.DossierID]
		}
		meta := run.Overhead()
		measured := run.Cost != nil && run.CostBasis != nil && *run.CostBasis == domain.BasisMeasured
		// Sample paid work only so $0 verifier and merge runs cannot erase the tier's estimate.
		if !meta && !isDeterministicRole(run.Role) && measured && d.ComplexityTier != nil {
			tier := *d.ComplexityTier
			samples[tier] = append(samples[tier], runAccountedCost(run))
		}
		if meta || (replacing != "" && run.ID == replacing) {
			continue
		}
		if run.EndedAt == nil || !run.EndedAt.Before(cutoff) {
			b.teamSpend += runAccountedCost(run)
			if !measured {
				b.teamBasis = domain.BasisEstimated
			}
		}
		if d.ID == "" {
			continue
		}
		u := b.usage[d.ID]
		if run.Tokens != nil {
			u.tokens += *run.Tokens
		} else if run.LeasedAt != nil && run.EndedAt != nil && !isDeterministicRole(run.Role) && run.TokensUnavailable != domain.TokensUnavailableInterrupted {
			u.missingTokens = append(u.missingTokens, string(run.ID))
		}
		if d, ok := run.WorkingTime(now); ok {
			u.wall += d
		}
		b.usage[d.ID] = u
	}
	for tier, values := range samples {
		if len(values) >= TierMedianMinSamples {
			b.medians[tier] = floatPtr(medianFloat(values))
		}
	}
	return b
}

// TeamSpend is the rolling-24h execution spend that views report against the team's
// reference cap (SPEC §10.1). Meta and shadow runs are outside it.
func (b BudgetFacts) TeamSpend() float64 {
	return b.teamSpend
}

func (b BudgetFacts) TeamBasis() domain.Basis {
	return b.teamBasis
}

func (b BudgetFacts) Dossier(d domain.Dossier) DossierBudget {
	facts := b.usage[d.ID]
	facts.item = cmp.Or(d.Handle.Handle, string(d.ID))
	if d.ComplexityTier != nil {
		facts.median = b.medians[*d.ComplexityTier]
	}
	return facts
}

// CapReached names the hold, or "" while both caps have headroom (SPEC §10.1).
func (f DossierBudget) CapReached(caps domain.Budget) string {
	if caps.TokensCap != nil {
		command := fmt.Sprintf("teuet route %s --tokens-cap none", f.item)
		if f.tokens >= *caps.TokensCap {
			return fmt.Sprintf("dossier token cap reached (%d of %d tokens reported). Remove it with %s", f.tokens, *caps.TokensCap, command)
		}
		if len(f.missingTokens) > 0 {
			ids := slices.Sorted(slices.Values(f.missingTokens))
			return fmt.Sprintf("token usage records missing for runs %s. Remove the cap with %s", strings.Join(ids, ", "), command)
		}
	}
	if caps.WallCap != nil && f.wall >= *caps.WallCap {
		return "dossier wall-time cap reached"
	}
	return ""
}

// Utilization returns the larger of the dossier's token and wall-time cap ratios and the
// dimension driving it; dimension is "" when neither cap is set. A zero cap counts as full.
func (f DossierBudget) Utilization(caps domain.Budget) (ratio float64, dimension string) {
	check := func(used, cap float64, name string) {
		usage := 1.0
		if cap > 0 {
			usage = used / cap
		}
		if dimension == "" || usage > ratio {
			ratio, dimension = usage, name
		}
	}
	if caps.TokensCap != nil {
		check(float64(f.tokens), float64(*caps.TokensCap), "tokens")
	}
	if caps.WallCap != nil {
		check(float64(f.wall), float64(*caps.WallCap), "wall")
	}
	return ratio, dimension
}
