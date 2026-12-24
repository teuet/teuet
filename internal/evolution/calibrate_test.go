package evolution_test

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/store"
)

func seedCalibration(t *testing.T, n int) (*evoFixture, time.Time) {
	t.Helper()
	f := newEvoFixture(t)
	now := baseTime.Add(48 * time.Hour)
	confirmed := now.Add(-time.Hour)
	for i := 1; i <= n; i++ {
		id := domain.ID(fmt.Sprintf("calibration-%02d", i))
		f.insertDossier(domain.Dossier{
			ID: id, State: domain.DossierConfirmed, ComplexityTier: ptr(domain.ComplexityS),
			ReworkCount: min(3, i/3), ConfirmedAt: &confirmed,
		})
		f.update(func(tx store.Tx) error {
			ctx := t.Context()
			run := domain.Run{
				ID: id + "-worker", DossierID: &id, Role: domain.RunWorker, IntentRev: 1,
				QueuedAt: baseTime, EndedAt: ptr(baseTime.Add(time.Hour)),
				Cost: ptr(float64(i)), CostBasis: ptr(domain.BasisMeasured), Outcome: ptr(domain.RunSucceeded),
			}
			if err := tx.InsertRun(ctx, run, f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, &id, *run.EndedAt)); err != nil {
				return err
			}
			for _, extra := range []domain.Run{
				{ID: id + "-estimate", Role: domain.RunWorker, Cost: ptr(500.0), CostBasis: ptr(domain.BasisEstimated)},
				{ID: id + "-missing", Role: domain.RunWorker},
				{ID: id + "-probe", Role: domain.RunVerifier, Cost: ptr(0.0), CostBasis: ptr(domain.BasisMeasured)},
				{ID: id + "-future", Role: domain.RunWorker, Cost: ptr(500.0), CostBasis: ptr(domain.BasisMeasured), EndedAt: ptr(now.Add(time.Hour))},
			} {
				extra.DossierID, extra.IntentRev, extra.QueuedAt, extra.Outcome = &id, 1, run.QueuedAt, run.Outcome
				if extra.EndedAt == nil {
					extra.EndedAt = run.EndedAt
				}
				if err := tx.InsertRun(ctx, extra, f.ev(domain.EventRunCompleted, domain.EntityRun, extra.ID, &id, *extra.EndedAt)); err != nil {
					return err
				}
			}
			return tx.TouchDossier(ctx, id, f.ev(domain.EventDossierTouched, domain.EntityDossier, id, &id, baseTime.Add(time.Duration(i)*time.Hour)))
		})
	}
	f.seedSignalCluster("calibration-01", "calibration-02", now)
	return f, now
}

func TestCalibrationDistributions(t *testing.T) {
	f, now := seedCalibration(t, dispatch.TierMedianMinSamples)
	f.update(func(tx store.Tx) error {
		ctx := t.Context()
		report, err := evolution.Calibrate(ctx, tx, 14*24*time.Hour, now)
		if err != nil {
			return err
		}
		again, err := evolution.Calibrate(ctx, tx, 14*24*time.Hour, now)
		if err != nil || !reflect.DeepEqual(again.Parameters, report.Parameters) {
			t.Fatalf("fixed snapshot and clock produced different rows: %v", err)
		}
		for _, tc := range []struct {
			name        string
			p50, p90    float64
			recommend   *float64
			eligibility string
		}{
			{"auto_park_days", 5.5 / 24, 9.0 / 24, nil, "proposal-eligible"},
			{"rework_escalation_threshold", 1.5, 3, nil, "proposal-eligible"},
			{"review_rounds_max", 0, 0, nil, "proposal-eligible"},
			{"run_cost_cap[S]", 5.5, 9, new(16.5), "forbidden zone"},
			{"dossier_cost_cap[S]", 5.5, 9, new(27.5), "forbidden zone"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := calibrationRow(t, report, tc.name)
				recommendOK := (p.Recommendation == nil && tc.recommend == nil) ||
					(p.Recommendation != nil && tc.recommend != nil && *p.Recommendation == *tc.recommend)
				rationaleOK := p.Rationale != "" && (tc.recommend != nil || strings.HasPrefix(p.Rationale, "default not binding"))
				if p.N != dispatch.TierMedianMinSamples || p.Eligibility != tc.eligibility ||
					p.P50 == nil || math.Abs(*p.P50-tc.p50) > 1e-12 || p.P90 == nil || math.Abs(*p.P90-tc.p90) > 1e-12 ||
					!recommendOK || !rationaleOK {
					t.Fatalf("unexpected calibration row: n=%d eligibility=%s p50=%v p90=%v recommendation=%v rationale=%q",
						p.N, p.Eligibility, pointerValue(p.P50), pointerValue(p.P90), pointerValue(p.Recommendation), p.Rationale)
				}
			})
		}
		return nil
	})
}

func pointerValue(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

func TestCalibrationProposalFilters(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"insufficient data is never proposed", dispatch.TierMedianMinSamples - 1},
		{"forbidden values are never proposed", dispatch.TierMedianMinSamples},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, now := seedCalibration(t, tc.n)
			f.update(func(tx store.Tx) error {
				ctx := t.Context()
				report, err := evolution.Calibrate(ctx, tx, 14*24*time.Hour, now)
				if err != nil {
					return err
				}
				draft, reason, err := report.Proposal(ctx, tx)
				if err != nil {
					return err
				}
				if draft != nil || reason == "" {
					t.Fatalf("no binding evidence should produce a draft: %+v (%s)", draft, reason)
				}
				for _, p := range report.Parameters {
					switch {
					case p.N < dispatch.TierMedianMinSamples && (p.Recommendation != nil || p.Rationale != "insufficient data"):
						t.Fatalf("insufficient row has a recommendation: %+v", p)
					case p.Eligibility == "proposal-eligible" && p.N >= dispatch.TierMedianMinSamples && p.Recommendation != nil:
						t.Fatalf("unjustified policy recommendation: %+v", p)
					case p.Eligibility == "forbidden zone" && strings.Contains(p.Name, "cost_cap") &&
						p.N >= dispatch.TierMedianMinSamples && p.Recommendation == nil:
						t.Fatalf("cost-cap formula missing: %+v", p)
					}
				}
				return nil
			})
		})
	}
}

func TestCalibrationBurstDayDoesNotRecommendAutoPark(t *testing.T) {
	f, now := seedCalibration(t, dispatch.TierMedianMinSamples)
	p := calibrationRow(t, calibrateAt(t, f, now), "auto_park_days")
	if p.N < dispatch.TierMedianMinSamples || p.P90 == nil || *p.P90 >= 1 || p.Recommendation != nil ||
		!strings.HasPrefix(p.Rationale, "default not binding") {
		t.Fatalf("burst day moved auto_park: n=%d p90=%v recommendation=%v rationale=%q",
			p.N, pointerValue(p.P90), pointerValue(p.Recommendation), p.Rationale)
	}
}

func TestCalibrationZeroReworkDoesNotTighten(t *testing.T) {
	f := newEvoFixture(t)
	day0 := baseTime
	day1 := baseTime.Add(24 * time.Hour)
	n := dispatch.TierMedianMinSamples
	for i := 1; i <= n; i++ {
		at := day0
		if i > n/2 {
			at = day1
		}
		confirmed := at.Add(time.Hour)
		f.insertDossier(domain.Dossier{
			ID: domain.ID(fmt.Sprintf("zero-rework-%02d", i)), State: domain.DossierConfirmed,
			ReworkCount: 0, CreatedAt: at, LastEventAt: confirmed, ConfirmedAt: &confirmed,
		})
	}
	p := calibrationRow(t, calibrateAt(t, f, day1.Add(12*time.Hour)), "rework_escalation_threshold")
	if p.N != n || p.P50 == nil || *p.P50 != 0 || p.P90 == nil || *p.P90 != 0 || p.Recommendation != nil ||
		!strings.HasPrefix(p.Rationale, "default not binding") {
		t.Fatalf("p90 = 0 rework moved the cap: n=%d p50=%v p90=%v recommendation=%v rationale=%q",
			p.N, pointerValue(p.P50), pointerValue(p.P90), pointerValue(p.Recommendation), p.Rationale)
	}
}

func TestCalibrationBoundCapRecommendsRaise(t *testing.T) {
	for _, days := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d day", days), func(t *testing.T) {
			f, now := seedParkBinding(t, days)
			report := calibrateAt(t, f, now)
			p := calibrationRow(t, report, "auto_park_days")
			if days < 2 {
				if p.Recommendation != nil || !strings.Contains(p.Rationale, "distinct days") {
					t.Fatalf("one-day binding moved auto_park: recommendation=%v rationale=%q",
						pointerValue(p.Recommendation), p.Rationale)
				}
				return
			}
			if p.Recommendation == nil || *p.Recommendation != 8 || !strings.Contains(p.Rationale, "Raise") {
				t.Fatalf("bound cap did not raise auto_park: recommendation=%v rationale=%q",
					pointerValue(p.Recommendation), p.Rationale)
			}
			f.seedSignalCluster("park-01", "park-02", now)
			f.update(func(tx store.Tx) error {
				ctx := t.Context()
				draft, reason, err := report.Proposal(ctx, tx)
				if err != nil {
					return err
				}
				want := domain.PolicyDiff{
					TargetFields: []string{"auto_park_days"},
					Thresholds:   &domain.PolicyThresholds{AutoParkDays: 8},
				}
				if draft == nil || !reflect.DeepEqual(draft.Diff, want) {
					t.Fatalf("unexpected draft: %+v (%s)", draft, reason)
				}
				for _, name := range draft.Diff.TargetFields {
					if strings.Contains(name, "cost") || strings.Contains(name, "deadline") {
						t.Fatalf("forbidden field in calibration draft: %s", name)
					}
				}
				active, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
				if err != nil {
					return err
				}
				proposal, err := f.eng.CreateProposal(ctx, tx, human, *draft, now)
				if err != nil {
					return err
				}
				if proposal.State != domain.ProposalDraft || proposal.BaseGenomeVer != active.Version {
					t.Fatalf("expected one normal draft on the active policy: %+v", proposal)
				}
				id := proposal.NamedFailures[0]
				ec := domain.EvalCase{
					ID: "calibrate-replay", DossierID: id, Source: domain.EvalSourceCorrection,
					Category: domain.EvalCategoryExecutionDefect, ExpectedFinding: true, CuratedBy: human,
					Description: "Parked dossier confirmed after the park was lifted", RecordedAt: baseTime, CreatedAt: baseTime,
				}
				if err := tx.InsertEvalCase(ctx, ec, f.ev(domain.EventEvalCaseRecorded, domain.EntityEvalCase, ec.ID, &id, baseTime)); err != nil {
					return err
				}
				proposal, err = f.eng.RunOfflineReplay(ctx, tx, proposal.ID, now)
				if err != nil || proposal.State != domain.ProposalDraft || proposal.ReplayReport == nil || !proposal.ReplayReport.Passed {
					t.Fatalf("calibration draft did not pass replay: %+v, %v", proposal, err)
				}
				return nil
			})
		})
	}
}

func TestCalibrationEscalatedReworkRecommendsRaise(t *testing.T) {
	f := newEvoFixture(t)
	day0 := baseTime
	day1 := baseTime.Add(24 * time.Hour)
	n := dispatch.TierMedianMinSamples
	for i := 1; i <= n; i++ {
		at := day0
		if i > n/2 {
			at = day1
		}
		id := domain.ID(fmt.Sprintf("rework-%02d", i))
		confirmed := at.Add(3 * time.Hour)
		count := 0
		if i == 1 || i == n-1 || i == n {
			count = domain.WakeRules[domain.WakeAcceptanceFailure].Times
		}
		f.insertDossier(domain.Dossier{
			ID: id, State: domain.DossierConfirmed, ReworkCount: count,
			CreatedAt: at, LastEventAt: confirmed, ConfirmedAt: &confirmed,
		})
		if count == 0 {
			continue
		}
		f.update(func(tx store.Tx) error {
			ctx := t.Context()
			hit := f.ev(domain.EventAttemptRecorded, domain.EntityDossier, id, &id, at.Add(time.Hour))
			hit.Detail.Changes = []domain.FieldChange{{
				Field: "rework_count", Before: []byte("1"), After: []byte(fmt.Sprintf("%d", domain.WakeRules[domain.WakeAcceptanceFailure].Times)),
			}}
			escalated := f.ev(domain.EventL3Escalated, domain.EntityDossier, id, &id, at.Add(90*time.Minute))
			steer := f.ev(domain.EventDossierSteered, domain.EntityDossier, id, &id, at.Add(2*time.Hour))
			steer.Actor = human
			steer.Detail.ReasonCode = string(domain.SteerApproach)
			if err := tx.AppendEvent(ctx, hit); err != nil {
				return err
			}
			if err := tx.AppendEvent(ctx, escalated); err != nil {
				return err
			}
			return tx.AppendEvent(ctx, steer)
		})
	}
	p := calibrationRow(t, calibrateAt(t, f, day1.Add(12*time.Hour)), "rework_escalation_threshold")
	if p.Recommendation == nil || *p.Recommendation != float64(domain.WakeRules[domain.WakeAcceptanceFailure].Times+1) || !strings.Contains(p.Rationale, "Raise") {
		t.Fatalf("escalated rework did not raise the cap: recommendation=%v rationale=%q",
			pointerValue(p.Recommendation), p.Rationale)
	}
}

func TestCalibrationFutileReworkRecommendsCut(t *testing.T) {
	f := newEvoFixture(t)
	day0 := baseTime
	day1 := baseTime.Add(24 * time.Hour)
	n := dispatch.TierMedianMinSamples
	for i := 1; i <= n; i++ {
		at := day0
		if i > n/2 {
			at = day1
		}
		confirmed := at.Add(time.Hour)
		f.insertDossier(domain.Dossier{
			ID: domain.ID(fmt.Sprintf("ok-%02d", i)), State: domain.DossierConfirmed,
			ReworkCount: 0, CreatedAt: at, LastEventAt: confirmed, ConfirmedAt: &confirmed,
		})
	}
	for i := 1; i <= 3; i++ {
		at := day0
		if i == 3 {
			at = day1
		}
		id := domain.ID(fmt.Sprintf("futile-%02d", i))
		f.insertDossier(domain.Dossier{
			ID: id, State: domain.DossierCancelled, ReworkCount: 2, CreatedAt: at, LastEventAt: at.Add(time.Hour),
		})
		f.update(func(tx store.Tx) error {
			ctx := t.Context()
			cancelAt := at.Add(time.Hour)
			cancel := f.ev(domain.EventDossierStateChanged, domain.EntityDossier, id, &id, cancelAt)
			cancel.Detail.Changes = []domain.FieldChange{{
				Field: "state", Before: []byte(`"running"`), After: []byte(`"cancelled"`),
			}}
			if err := tx.AppendEvent(ctx, cancel); err != nil {
				return err
			}
			run := domain.Run{
				ID: id + "-worker", DossierID: &id, Role: domain.RunWorker, IntentRev: 1,
				QueuedAt: at, EndedAt: ptr(at.Add(30 * time.Minute)),
				Cost: ptr(1.5), CostBasis: ptr(domain.BasisMeasured), Outcome: ptr(domain.RunFailed),
				Provenance: ptr(domain.RunFromRework),
			}
			return tx.InsertRun(ctx, run, f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, &id, *run.EndedAt))
		})
	}
	p := calibrationRow(t, calibrateAt(t, f, day1.Add(12*time.Hour)), "rework_escalation_threshold")
	if p.P90 == nil || *p.P90 != 0 || p.Recommendation == nil || *p.Recommendation != 1 || !strings.Contains(p.Rationale, "Cut") {
		t.Fatalf("futile rework did not cut the cap: p90=%v recommendation=%v rationale=%q",
			pointerValue(p.P90), pointerValue(p.Recommendation), p.Rationale)
	}
}

func seedParkBinding(t *testing.T, days int) (*evoFixture, time.Time) {
	t.Helper()
	f := newEvoFixture(t)
	start := baseTime
	now := start.AddDate(0, 0, days-1).Add(18 * time.Hour)
	for i := 1; i <= dispatch.TierMedianMinSamples; i++ {
		day := start.AddDate(0, 0, (i-1)%days)
		id := domain.ID(fmt.Sprintf("park-%02d", i))
		touch := day.Add(2 * time.Hour)
		confirmed := touch.Add(time.Hour)
		f.insertDossier(domain.Dossier{
			ID: id, State: domain.DossierConfirmed, CreatedAt: day, LastEventAt: day, ConfirmedAt: &confirmed,
		})
		f.update(func(tx store.Tx) error {
			ctx := t.Context()
			if err := tx.TouchDossier(ctx, id, f.ev(domain.EventDossierTouched, domain.EntityDossier, id, &id, touch)); err != nil {
				return err
			}
			if i > 3 {
				return nil
			}
			park := f.ev(domain.EventDossierAutoParked, domain.EntityDossier, id, &id, touch.Add(time.Minute))
			park.Detail.Changes = []domain.FieldChange{{Field: "state", Before: []byte(`"open"`), After: []byte(`"parked"`)}}
			relax := f.ev(domain.EventDossierStateChanged, domain.EntityDossier, id, &id, touch.Add(2*time.Minute))
			relax.Actor = human
			relax.Detail.ReasonCode = string(domain.SteerReactivate)
			relax.Detail.Changes = []domain.FieldChange{{Field: "state", Before: []byte(`"parked"`), After: []byte(`"open"`)}}
			if err := tx.AppendEvent(ctx, park); err != nil {
				return err
			}
			return tx.AppendEvent(ctx, relax)
		})
	}
	return f, now
}

func calibrateAt(t *testing.T, f *evoFixture, now time.Time) evolution.Calibration {
	t.Helper()
	var report evolution.Calibration
	f.update(func(tx store.Tx) error {
		var err error
		report, err = evolution.Calibrate(t.Context(), tx, 14*24*time.Hour, now)
		return err
	})
	return report
}

func calibrationRow(t *testing.T, report evolution.Calibration, name string) evolution.CalibrationParameter {
	t.Helper()
	i := slices.IndexFunc(report.Parameters, func(p evolution.CalibrationParameter) bool { return p.Name == name })
	if i < 0 {
		t.Fatalf("missing parameter %s", name)
	}
	return report.Parameters[i]
}
