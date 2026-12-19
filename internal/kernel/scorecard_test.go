package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func scorecardRun(id, dossierID domain.ID, runtime, model, effort string, outcome domain.RunOutcome, started time.Time) domain.Run {
	m := model
	ended := started.Add(time.Minute)
	measured := domain.BasisMeasured
	cost := 1.5
	return domain.Run{
		ID: id, DossierID: &dossierID, Role: domain.RunWorker, Runtime: runtime, Model: &m, Effort: effort,
		StartedAt: started, EndedAt: &ended, Outcome: &outcome, CostBasis: &measured, Cost: &cost,
	}
}

// TestScorecardKeyedByRuntimeModelEffortBucket verifies evaluation requirement 3: the scorecard
// keeps separate headline numbers for two runs that share a runtime, model, and bucket but
// differ only by effort -- the router's own arms are keyed the same way (SPEC §4.3).
func TestScorecardKeyedByRuntimeModelEffortBucket(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	confirmed := now.Add(2 * time.Hour)
	d := domain.Dossier{ID: "d1", TaskType: "requirement", ConfirmedAt: &confirmed}
	dossiers := map[domain.ID]domain.Dossier{d.ID: d}

	runs := []domain.Run{
		scorecardRun("r1", d.ID, "claude", "sonnet", "low", domain.RunSucceeded, now),
		scorecardRun("r2", d.ID, "claude", "sonnet", "high", domain.RunFailed, now),
	}

	entries := BuildScorecard(runs, dossiers, nil, now)
	if len(entries) != 2 {
		t.Fatalf("got %d scorecard entries, want 2 (one per effort), entries=%+v", len(entries), entries)
	}
	byEffort := make(map[string]ScorecardEntry, 2)
	for _, e := range entries {
		if e.Key.Runtime != "claude" || e.Key.Model != "sonnet" {
			t.Fatalf("unexpected key %+v", e.Key)
		}
		byEffort[e.Key.Effort] = e
	}
	low, ok := byEffort["low"]
	if !ok || len(low.ByWorkType) != 1 || low.ByWorkType[0].SuccessRate.Value == nil || *low.ByWorkType[0].SuccessRate.Value != 1.0 {
		t.Fatalf("low effort entry = %+v, want success rate 1.0", low)
	}
	high, ok := byEffort["high"]
	if !ok || len(high.ByWorkType) != 1 || high.ByWorkType[0].SuccessRate.Value == nil || *high.ByWorkType[0].SuccessRate.Value != 0.0 {
		t.Fatalf("high effort entry = %+v, want success rate 0.0", high)
	}
}

// TestScorecardShowsEvidenceBesideProposal verifies evaluation requirement 5: a model's
// scorecard entry names any pending declaration-change proposal for that same model, so the
// live evidence renders beside it; a terminal proposal (already decided) is not named.
func TestScorecardShowsEvidenceBesideProposal(t *testing.T) {
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	confirmed := now.Add(time.Hour)
	d := domain.Dossier{ID: "d1", ConfirmedAt: &confirmed}
	dossiers := map[domain.ID]domain.Dossier{d.ID: d}
	runs := []domain.Run{scorecardRun("r1", d.ID, "claude", "sonnet", "", domain.RunSucceeded, now)}

	cost := 3.0
	pending := domain.Proposal{
		ID: "p1", State: domain.ProposalAwaitingApproval,
		Diff: domain.PolicyDiff{DeclarationChanges: []domain.DeclarationChange{{Model: "sonnet", Tier: domain.TierHigh, Cost: &cost}}},
	}
	decided := domain.Proposal{
		ID: "p2", State: domain.ProposalPromoted,
		Diff: domain.PolicyDiff{DeclarationChanges: []domain.DeclarationChange{{Model: "sonnet", Tier: domain.TierHigh}}},
	}
	unrelated := domain.Proposal{ID: "p3", State: domain.ProposalDraft}

	entries := BuildScorecard(runs, dossiers, []domain.Proposal{pending, decided, unrelated}, now)
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	if got := entries[0].PendingProposals; len(got) != 1 || got[0] != "p1" {
		t.Fatalf("pending proposals = %v, want [p1]", got)
	}
}
