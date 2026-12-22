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
			StartedAt: ended.Add(-time.Second), EndedAt: &ended,
		})
	}
	facts := NewBudgetFacts([]domain.Dossier{d}, runs[:9], now, "")
	if got := facts.reservation(d, domain.RunWorker, domain.TierHigh); got != 0.25 {
		t.Fatalf("nine measured costs: reservation %g, want the high-tier default", got)
	}
	runs = append(runs,
		domain.Run{ID: "replace", DossierID: &d.ID, Role: domain.RunWorker, ReservedCost: 1, StartedAt: now},
		domain.Run{DossierID: &d.ID, Role: domain.RunWorker, Cost: new(0.0), ReservedCost: 99, StartedAt: now},
		domain.Run{DossierID: &d.ID, Role: domain.RunWorker, ShadowProposalID: new(domain.ID("shadow")), ReservedCost: 1, StartedAt: now},
	)
	facts = NewBudgetFacts([]domain.Dossier{d}, runs, now, "replace")
	if got := facts.reservation(d, domain.RunWorker, domain.TierHigh); got != 4 {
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

func TestPullKeepsQueuedExplorationOrRecordsFreshSelection(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "queued arm remains eligible", true: "queued arm withdrawn"}[changed], func(t *testing.T) {
			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			tx, d, node, pool := seedBasicFixture(now)
			d.ComplexityTier = new(domain.ComplexityS)
			tx.dossiers[d.ID] = d
			scorer := &fixedScorer{version: "router-v1"}
			s := NewWithGenome(&seqIDs{}, scorer)
			enq, err := s.Enqueue(t.Context(), tx, EnqueueRequest{DossierID: d.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil || !enq.Queued || modelName(enq.Run.Model) != "codex-low" || enq.Run.ReservedCost != 0.05 {
				t.Fatalf("Enqueue = %+v, %v", enq, err)
			}
			scorer.version = "router-v2"
			wantModel, wantVersion, wantCalls, wantReservation := "codex-low", "router-v1", 1, 0.05
			if changed {
				pool.Models, pool.ModelCapabilities = pool.Models[1:2], pool.ModelCapabilities[1:2]
				wantModel, wantVersion, wantCalls, wantReservation = "codex-mid", "router-v2", 2, 0.10
			}
			pull, err := s.Pull(t.Context(), tx, PullRequest{NodeID: node.ID, Pools: []domain.PoolSnapshot{pool}, Now: now})
			if err != nil || !pull.Leased {
				t.Fatalf("Pull = %+v, %v", pull, err)
			}
			if modelName(pull.Run.Model) != wantModel || pull.Run.RouterStateVer != wantVersion ||
				pull.Run.ReservedCost != wantReservation || scorer.calls != wantCalls {
				t.Fatalf("leased arm = %+v, with %d scoring calls", pull.Run, scorer.calls)
			}
		})
	}
}

func TestShadowBriefPreservesExecutableChecks(t *testing.T) {
	d := domain.Dossier{ID: "d", Intent: domain.Intent{IntentDraft: domain.IntentDraft{Acceptance: []domain.Check{
		{ID: "multi", Kind: domain.CheckProbe, Spec: "first: value\nsecond", Required: true},
		{ID: "optional", Kind: domain.CheckProbe, Spec: "optional probe"},
	}}}}
	s := scheduler{genome: &fixedScorer{}}
	run := domain.Run{Role: domain.RunWorker, ShadowProposalID: new(domain.ID("proposal")), PolicyPackVer: "proposal:proposal"}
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
