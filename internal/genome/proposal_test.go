package genome

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestDeclarationProposalRequiresPublicSourceAndDate verifies evaluation requirement 4: a
// proposal that edits a declared model's tier/cost/tags MUST name its public evidence source
// and the date it was read, or it is rejected (SPEC §4.3, §6.3-§6.8).
func TestDeclarationProposalRequiresPublicSourceAndDate(t *testing.T) {
	cost := 3.0
	diff := domain.PolicyDiff{
		DeclarationChanges: []domain.DeclarationChange{
			{PoolID: "pool-a", Model: "gpt-6.3-astra", Tier: domain.TierHigh, Cost: &cost},
		},
	}

	t.Run("rejected without a source citation", func(t *testing.T) {
		now := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
		p := domain.Proposal{Layer: domain.LayerRouting, Diff: diff, SourceDate: &now}
		if err := ValidateDeclarationProposal(p); err == nil {
			t.Fatal("expected an error for a missing public source citation")
		}
	})

	t.Run("rejected without a date", func(t *testing.T) {
		p := domain.Proposal{
			Layer: domain.LayerRouting, Diff: diff,
			SourceCitation: "Artificial Analysis Coding Agent Index",
		}
		if err := ValidateDeclarationProposal(p); err == nil {
			t.Fatal("expected an error for a missing source date")
		}
	})

	t.Run("passes with both a citation and a date", func(t *testing.T) {
		now := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)
		p := domain.Proposal{
			Layer: domain.LayerRouting, Diff: diff,
			SourceCitation: "Vals AI Terminal-Bench", SourceDate: &now,
		}
		if err := ValidateDeclarationProposal(p); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("a proposal with no declaration change carries no requirement", func(t *testing.T) {
		p := domain.Proposal{Layer: domain.LayerRouting}
		if err := ValidateDeclarationProposal(p); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}
