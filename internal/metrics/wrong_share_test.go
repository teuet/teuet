package metrics

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWrongShareInterval(t *testing.T) {
	now := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	window := domain.TimeRange{From: now.Add(-time.Hour), To: now.Add(time.Hour)}
	for _, tc := range []struct {
		n, k         int
		p, low, high float64
	}{
		{20, 5, .25, .11186, .46870},
		{3, 0, 0, 0, .56150},
		{0, 0, 0, 0, 0},
	} {
		t.Run(fmt.Sprintf("%d of %d", tc.k, tc.n), func(t *testing.T) {
			samples := []domain.BlindSample{{State: domain.BlindSampleOpen}}
			for i := range tc.n {
				s := domain.BlindSample{DossierID: domain.ID(fmt.Sprint(i)), State: domain.BlindSampleReviewedClean, ReviewedAt: &now}
				if i < tc.k {
					s.State = domain.BlindSampleMissedDrift
				}
				samples = append(samples, s)
			}
			got, legacy := wrongShare(samples, nil, evidenceIndex{}, window, now)
			if got.Reviewed != tc.n || got.Wrong != tc.k || len(got.NamedDossiers) != tc.k {
				t.Fatalf("wrong counts or names: %+v", got)
			}
			if tc.n == 0 {
				if got.Share.Value != nil || got.Share.Unavailable == "" || got.Low != nil || got.High != nil {
					t.Fatalf("empty draw should have no share or interval: %+v", got)
				}
				return
			}
			if legacy.Ratio == nil || legacy.Ratio.Numerator != tc.k || legacy.Ratio.Denominator != tc.n ||
				(legacy.Reading.Value == nil) != (tc.n < 10) {
				t.Fatalf("legacy miss rate mismatch: %+v", legacy)
			}
			if got.Share.Value == nil || *got.Share.Value != tc.p || got.Low == nil || got.High == nil ||
				math.Abs(*got.Low-tc.low) > .00001 || math.Abs(*got.High-tc.high) > .00001 {
				t.Fatalf("share or interval mismatch: %+v", got)
			}
		})
	}
}

func TestSampleFindingDoesNotMatchAnAuditCorrection(t *testing.T) {
	now := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	item := domain.ID("alice-item")
	reviewer := domain.Principal{ID: "bob-review", Kind: domain.PrincipalRun}
	finding := domain.AuditFinding{
		ID: "alice-finding", DossierID: item, AuditorRunID: reviewer.ID,
		Category: domain.AuditIntentDeviation, State: domain.FindingOpen,
		CreatedAt: now.Add(-time.Minute), RecommendedAction: "Preserve the input",
	}
	correction := Correction{
		Event:     domain.AuditRow{EventID: "alice-correction", At: now},
		DossierID: item, Category: finding.Category,
	}
	window := domain.TimeRange{From: now.Add(-time.Hour), To: now.Add(time.Hour)}
	confirmed := cohort{count: 1}
	findings, corrections := []domain.AuditFinding{finding}, []Correction{correction}
	ordinary, _ := auditHealthMetrics(findings, nil, corrections, confirmed, evidenceIndex{}, window, now)
	samples := []domain.BlindSample{{
		DossierID: item, Reviewer: &reviewer, State: domain.BlindSampleMissedDrift, ReviewedAt: &finding.CreatedAt,
	}}
	sampled, _ := auditHealthMetrics(findings, samples, corrections, confirmed, evidenceIndex{}, window, now)
	if ordinary.CatchRate.Ratio == nil || ordinary.CatchRate.Ratio.Numerator != 1 ||
		sampled.CatchRate.Ratio == nil || sampled.CatchRate.Ratio.Numerator != 0 || sampled.CatchRate.Ratio.Denominator != 1 {
		t.Fatalf("sample finding entered catch rate: ordinary %+v, sample %+v", ordinary.CatchRate.Ratio, sampled.CatchRate.Ratio)
	}

	findings[0].State = domain.FindingDismissed
	for _, kind := range []domain.PrincipalKind{domain.PrincipalL3, domain.PrincipalHuman} {
		findings[0].DecisionBy = &domain.Principal{ID: "alice", Kind: kind}
		got, _ := wrongShare(samples, findings, evidenceIndex{}, window, now)
		want := 0
		if kind == domain.PrincipalL3 {
			want = 1
		}
		if got.Wrong != 1 || got.Dismissed != want {
			t.Errorf("wrong share after %s dismissal: %+v", kind, got)
		}
	}
}

func TestSampleReviewIsOutsideItemMeasurements(t *testing.T) {
	now := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	window := domain.TimeRange{From: now.Add(-time.Hour), To: now.Add(time.Hour)}
	item := domain.Dossier{ID: "alice-item", State: domain.DossierConfirmed, ConfirmedAt: &now, ComplexityTier: new(domain.ComplexityS)}
	worker := domain.Run{ID: "alice-worker", DossierID: &item.ID, Role: domain.RunWorker,
		QueuedAt: now.Add(-time.Minute), LeasedAt: new(now.Add(-time.Minute)), EndedAt: &now, Tokens: new(int64(10))}.Classified()
	review := domain.Run{ID: "bob-review", DossierID: &item.ID, Role: domain.RunReviewer, Model: new("mid"),
		TriggerKind: string(domain.TriggerRandomSample), QueuedAt: now.Add(-time.Minute), LeasedAt: new(now.Add(-time.Minute)), EndedAt: &now, Tokens: new(int64(20))}.Classified()
	dossiers, runs := []domain.Dossier{item}, []domain.Run{worker, review}
	got := TierPredictability(dossiers, runs, window, now)[0]
	if *got.ExpectedTokens.Value != 10 || *got.ExpectedWorkingSec.Value != 60 {
		t.Errorf("sample review contributed to item totals: %+v", got)
	}
	if !review.Overhead() || worker.Overhead() {
		t.Fatal("sample review should be accounted for as meta overhead")
	}
	rows := modelUse(dossiers, runs, nil, nil, window, now)
	if len(rows) != 1 || rows[0].TokensPerConfirmed.Value != nil || rows[0].FirstPassRate.Value != nil {
		t.Errorf("sample review contributed to per-confirmed-item model use: %+v", rows)
	}
}

func TestPrecisionCountsDecidedFindingsOnly(t *testing.T) {
	now := time.Date(2030, 6, 1, 0, 0, 0, 0, time.UTC)
	var findings []domain.AuditFinding
	for state, n := range map[domain.FindingState]int{
		domain.FindingActed: 6, domain.FindingDismissed: 4,
		domain.FindingOpen: 3, domain.FindingAcknowledged: 2, domain.FindingExpired: 1,
	} {
		for range n {
			findings = append(findings, domain.AuditFinding{State: state, CreatedAt: now})
		}
	}
	window := domain.TimeRange{From: now.Add(-time.Hour), To: now.Add(time.Hour)}
	got, _ := auditHealthMetrics(findings, nil, nil, cohort{}, evidenceIndex{}, window, now)
	if r := got.Precision.Ratio; r == nil || r.Numerator != 6 || r.Denominator != 10 || got.UndecidedFindings != 6 {
		t.Fatalf("precision %+v, undecided %d", got.Precision.Ratio, got.UndecidedFindings)
	}
}
