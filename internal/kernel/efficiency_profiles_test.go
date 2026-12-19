package kernel

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestEfficiencyViewExposesProfiles(t *testing.T) {
	f := newFixture(t)
	now := f.clock.at
	start := now.Add(-14 * time.Minute)
	put(&f.db.tx.dossiers, "build", domain.Dossier{ID: "build", TaskType: "build", ConfirmedAt: &now})
	put(&f.db.tx.dossiers, "review", domain.Dossier{ID: "review", TaskType: "review", ConfirmedAt: &now})
	for i := range 21 {
		model := fmt.Sprintf("model-%02d", i)
		run := scorecardRun(domain.ID(model), "build", "claude", model, "medium", domain.RunSucceeded, start)
		put(&f.db.tx.runs, run.ID, run)
	}
	reworked := scorecardRun("reworked", "review", "claude", "model-20", "medium", domain.RunFailed, start)
	provenance := domain.RunFromRework
	reworked.Provenance = &provenance
	put(&f.db.tx.runs, reworked.ID, reworked)
	old := scorecardRun("old", "build", "claude", "older-model", "medium", domain.RunSucceeded, start.Add(-24*time.Hour))
	put(&f.db.tx.runs, old.ID, old)

	proposal := domain.Proposal{
		ID: "pending", State: domain.ProposalAwaitingApproval,
		SourceCitation: "Public benchmark", SourceDate: &now,
		Diff: domain.PolicyDiff{DeclarationChanges: []domain.DeclarationChange{{Model: "model-20", Tier: domain.TierHigh}}},
	}
	promoted := proposal
	promoted.ID, promoted.State = "promoted", domain.ProposalPromoted
	f.db.tx.proposals = []domain.Proposal{proposal, promoted}

	view := unwrap(f.svc.EfficiencyView(t.Context(), domain.TimeRange{From: now.Add(-time.Hour), To: now}))(t)
	if len(view.Profiles) != 20 || view.ProfilesTotal.Total != 21 || !view.ProfilesTotal.HasMore {
		t.Fatalf("profiles = %d of %+v, want 20 of 21", len(view.Profiles), view.ProfilesTotal)
	}
	p := view.Profiles[0]
	if p.Runtime != "claude" || p.Model != "model-20" || p.Effort != "medium" || p.Runs != 2 || len(p.ByWorkType) != 3 {
		t.Fatalf("highest-run profile = %+v", p)
	}
	all, build, review := p.ByWorkType[0], p.ByWorkType[1], p.ByWorkType[2]
	if all.WorkType != "all" || build.WorkType != "build" || review.WorkType != "review" {
		t.Fatalf("work types = %q, %q, %q", all.WorkType, build.WorkType, review.WorkType)
	}
	for _, check := range []struct {
		reading domain.Reading[float64]
		want    float64
	}{
		{all.SuccessRate, 0.5}, {all.ReworkRate, 0.5}, {all.MedianDispatchToConfirmed, 840}, {all.Cost, 1.5},
		{build.SuccessRate, 1}, {build.ReworkRate, 0}, {build.MedianDispatchToConfirmed, 840}, {build.Cost, 1.5},
		{review.SuccessRate, 0}, {review.ReworkRate, 1}, {review.MedianDispatchToConfirmed, 840}, {review.Cost, 1.5},
	} {
		if check.reading.Value == nil || *check.reading.Value != check.want {
			t.Errorf("reading = %+v, want %v", check.reading, check.want)
		}
	}
	pending := p.PendingProposals
	if len(pending) != 1 || pending[0].ID != proposal.ID || pending[0].SourceCitation != proposal.SourceCitation ||
		pending[0].SourceDate == nil || !pending[0].SourceDate.Equal(now) {
		t.Errorf("pending proposal = %+v, want citation and date for %s", pending, proposal.ID)
	}
	if size := gzipSize(t, view); size > goalsPayloadBudgetGzipBytes {
		t.Errorf("efficiency gzip payload = %d, want at most %d bytes", size, goalsPayloadBudgetGzipBytes)
	}
}

func (tx *testTx) Proposals(context.Context, *domain.ProposalState) ([]domain.Proposal, error) {
	return tx.proposals, nil
}

func TestNowViewProjectsLatestPoolProfile(t *testing.T) {
	f := newFleetFixture(t)
	now := f.clock.at
	pool := domain.PoolSnapshot{ID: "pool-1", NodeID: f.node.ID, Runtime: "fake", UpdatedAt: now}
	put(&f.db.tx.pools, pool.ID, pool)
	put(&f.db.tx.dossiers, "build", domain.Dossier{ID: "build", TaskType: "build", ConfirmedAt: &now})
	older := scorecardRun("older", "build", "fake", "older-model", "low", domain.RunFailed, now.Add(-20*time.Minute))
	measured := scorecardRun("measured", "build", "fake", "model", "medium", domain.RunSucceeded, now.Add(-14*time.Minute))
	for _, run := range []domain.Run{older, measured} {
		run.PoolID, run.NodeID = pool.ID, f.node.ID
		put(&f.db.tx.runs, run.ID, run)
	}
	queued := scorecardRun("queued", "build", "fake", "new-model", "high", domain.RunSucceeded, now)
	queued.PoolID, queued.EndedAt, queued.Outcome = pool.ID, nil, nil
	put(&f.db.tx.runs, queued.ID, queued)

	view := unwrap(f.svc.Now(t.Context()))(t)
	got := view.PoolProfiles[pool.ID]
	if got.Model != "model" || got.Effort != "medium" || got.SuccessRate.Value == nil || *got.SuccessRate.Value != 1 ||
		got.MedianDispatchToConfirmed.Value == nil || *got.MedianDispatchToConfirmed.Value != 840 {
		t.Fatalf("pool headline = %+v, want model@medium, 100%% success, 840s median", got)
	}

	queued.NodeID, queued.LeaseEpoch = f.node.ID, 1
	put(&f.db.tx.runs, queued.ID, queued)
	view = unwrap(f.svc.Now(t.Context()))(t)
	if _, ok := view.PoolProfiles[pool.ID]; ok {
		t.Errorf("latest routed profile has no history, got headline %+v", view.PoolProfiles[pool.ID])
	}
}
