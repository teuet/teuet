package dispatch

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestEffortProfilesOrderByTierCostStrength verifies evaluation requirement 1: effort profiles
// (ModelCapability.efforts as objects {name, tier?, cost?}) are ordered by tier floor, then cost
// ascending, then strength, across pools/models -- not just within one model's own ladder. The
// dossier's own example: gpt-6.3-astra's medium effort, declared at tier high for cost 3, beats
// gpt-6.2-astra's high effort at the same tier floor but a higher cost.
func TestEffortProfilesOrderByTierCostStrength(t *testing.T) {
	cheap, pricey := 3.0, 5.0
	astra63 := domain.ModelCapability{
		Name: "gpt-6.3-astra", Tier: domain.TierMid,
		Efforts: []domain.EffortProfile{{Name: "medium", Tier: domain.TierHigh, Cost: &cheap}},
	}
	astra62 := domain.ModelCapability{
		Name: "gpt-6.2-astra", Tier: domain.TierHigh,
		Efforts: []domain.EffortProfile{{Name: "high", Cost: &pricey}},
	}

	var cands []effortProfileCandidate
	cands = append(cands, effortProfileCandidates(astra63)...)
	cands = append(cands, effortProfileCandidates(astra62)...)
	ordered := orderEffortProfiles(cands)

	if len(ordered) != 2 {
		t.Fatalf("got %d candidates, want 2", len(ordered))
	}
	wantRank := tierRank(domain.TierHigh)
	if ordered[0].rank != wantRank || ordered[1].rank != wantRank {
		t.Fatalf("both profiles should resolve to the high tier floor, got ranks %d, %d", ordered[0].rank, ordered[1].rank)
	}
	if ordered[0].profile.Name != "medium" || *ordered[0].cost != cheap {
		t.Fatalf("expected gpt-6.3-astra's cheaper medium effort first, got %+v", ordered[0])
	}
	if ordered[1].profile.Name != "high" || *ordered[1].cost != pricey {
		t.Fatalf("expected gpt-6.2-astra's costlier high effort second, got %+v", ordered[1])
	}

	// Strength breaks ties when tier and cost are equal: the weaker-named effort sorts first.
	sameCost := 4.0
	a := domain.ModelCapability{Name: "model-a", Efforts: []domain.EffortProfile{{Name: "medium", Tier: domain.TierHigh, Cost: &sameCost}}}
	b := domain.ModelCapability{Name: "model-b", Efforts: []domain.EffortProfile{{Name: "xhigh", Tier: domain.TierHigh, Cost: &sameCost}}}
	tied := orderEffortProfiles(append(effortProfileCandidates(a), effortProfileCandidates(b)...))
	if tied[0].profile.Name != "medium" || tied[1].profile.Name != "xhigh" {
		t.Fatalf("expected the weaker-named effort first on a tier/cost tie, got %q then %q", tied[0].profile.Name, tied[1].profile.Name)
	}
}
