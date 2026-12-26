package dispatch

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

func TestBudgetFactsUseMeasuredMedianAndReplaceReservation(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	d := domain.Dossier{ID: "d", KRID: "kr", ComplexityTier: new(domain.ComplexityM)}
	boundary := now.Add(-24 * time.Hour)
	runs := make([]domain.Run, 0, 13)
	for i := range 10 {
		ended := boundary.Add(-time.Microsecond)
		if i == 0 {
			ended = boundary
		}
		runs = append(runs, domain.Run{
			DossierID: &d.ID, Role: domain.RunWorker, Cost: new(2.0), CostBasis: new(domain.BasisMeasured),
			QueuedAt: ended.Add(-time.Second), EndedAt: &ended,
		})
	}
	facts := NewBudgetFacts([]domain.Dossier{d}, runs[:9], now, "")
	if got := facts.Dossier(d).reservation(domain.RunWorker, domain.TierHigh); got != 0.25 {
		t.Fatalf("nine measured costs: reservation %g, want the high-tier default", got)
	}
	runs = append(runs,
		domain.Run{ID: "replace", DossierID: &d.ID, Role: domain.RunWorker, ReservedCost: 1, QueuedAt: now},
		domain.Run{DossierID: &d.ID, Role: domain.RunWorker, Cost: new(0.0), ReservedCost: 99, QueuedAt: now},
		domain.Run{DossierID: &d.ID, Role: domain.RunWorker, ShadowProposalID: new(domain.ID("shadow")), ReservedCost: 1, QueuedAt: now}.Classified(),
	)
	facts = NewBudgetFacts([]domain.Dossier{d}, runs, now, "replace")
	if got := facts.Dossier(d).reservation(domain.RunWorker, domain.TierHigh); got != 4 {
		t.Fatalf("ten measured costs: reservation %g, want the $2 median scaled to the high tier", got)
	}
	if got := facts.TeamSpend(); got != 2 {
		t.Fatalf("team spend = %g, want only the run ending at the boundary", got)
	}
}

type fixedScorer struct {
	version string
	calls   int
}

func (r *fixedScorer) ScoreArms(_ context.Context, _ store.Reader, req genome.ScoreRequest) ([]genome.ScoredArm, error) {
	r.calls++
	var arms []genome.ScoredArm
	for _, arm := range req.Candidates {
		arms = append(arms, genome.ScoredArm{Candidate: arm, Explored: arm.Tier == domain.TierLow, RouterVer: r.version})
	}
	return arms, nil
}

func (r *fixedScorer) BriefContext(context.Context, store.Reader, string, domain.RunRole, []string) (genome.BriefContext, error) {
	return genome.BriefContext{VerifierScripts: []domain.VerifierScript{
		{ID: "script-id", Name: "Script: name", Spec: "first line: value\nsecond line"},
	}}, nil
}

func TestShadowBriefPreservesExecutableChecks(t *testing.T) {
	d := domain.Dossier{ID: "d", Intent: domain.Intent{IntentDraft: domain.IntentDraft{Acceptance: []domain.Check{
		{ID: "multi", Kind: domain.CheckProbe, Spec: "first: value\nsecond", Required: true},
		{ID: "optional", Kind: domain.CheckProbe, Spec: "optional probe"},
	}}}}
	s := scheduler{genome: &fixedScorer{}}
	run := domain.Run{Role: domain.RunWorker, ShadowProposalID: new(domain.ID("proposal")), PolicyPackVer: "proposal:proposal"}.Classified()
	raw, err := s.renderLeaseBrief(t.Context(), nil, &d, run, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Prompt string         `json:"prompt"`
		Checks []domain.Check `json:"checks"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(d.Intent.Acceptance), domain.Check{
		ID: "script-id", Kind: domain.CheckProbe, Spec: "first line: value\nsecond line", Required: true,
	})
	if envelope.Prompt == "" || !slices.Equal(envelope.Checks, want) {
		t.Fatalf("shadow envelope = %+v", envelope)
	}
}
