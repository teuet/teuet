package metrics_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func TestHumanVerdictOverrideEvidence(t *testing.T) {
	agent := domain.Verdict{Provenance: domain.VerdictAgent, IntentRev: 1, ArtifactSHA256: deliverySHA,
		Decision: domain.DecisionApprove, CreatedAt: now.Add(-time.Microsecond)}
	human := domain.Verdict{Provenance: domain.VerdictHumanRelayed, IntentRev: 1, ArtifactSHA256: deliverySHA,
		Decision: domain.DecisionReject, CreatedAt: now, DeniedAt: new(now.Add(time.Microsecond))}
	if !metrics.HumanVerdictOverrides(agent, human, now) {
		t.Fatal("later human verdict should match before denial")
	}
	if metrics.HumanVerdictOverrides(agent, human, *human.DeniedAt) {
		t.Fatal("denied verdict counted at the cutoff")
	}
	agent.IntentRev++
	if metrics.HumanVerdictOverrides(agent, human, now) {
		t.Fatal("verdicts on distinct intents matched")
	}
	agent.IntentRev, agent.CreatedAt = human.IntentRev, human.CreatedAt
	if metrics.HumanVerdictOverrides(agent, human, now) {
		t.Fatal("matching timestamps alone imply no ordering")
	}
}

func TestCorrectionCategoryFallback(t *testing.T) {
	ev := action("corrected", domain.EventSteerApplied, now, true, true)
	ev.Detail.Changes = []domain.FieldChange{{Field: "priority"}}
	steer := domain.Steer{DossierID: "dossier"}
	correction, ok := metrics.ClassifyCorrection(ev, steer, domain.Verdict{}, now)
	if !ok || correction.Category != domain.AuditMisprioritization || correction.DossierID != steer.DossierID {
		t.Fatalf("legacy correction = %+v, eligible = %v", correction, ok)
	}
}

func TestHumanSteerOverridesByAppliedRev(t *testing.T) {
	rev1, rev2, rev3 := domain.Revision(1), domain.Revision(2), domain.Revision(3)
	l3 := domain.Steer{
		ID: "s-l3", DossierID: "d-1", Author: domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3},
		Kind: domain.SteerStateMutating, Scope: domain.SteerApproach, BaseRev: &rev1,
		Disposition: domain.SteerApplied, AppliedRev: &rev2, CreatedAt: now,
	}
	human := domain.Steer{
		ID: "s-human", DossierID: "d-1", Author: domain.Principal{ID: "alice", Kind: domain.PrincipalHuman},
		Kind: domain.SteerStateMutating, Scope: domain.SteerApproach, BaseRev: &rev2,
		Disposition: domain.SteerApplied, AppliedRev: &rev3, CreatedAt: now,
	}
	if !metrics.HumanSteerOverrides(l3, human) {
		t.Fatal("same timestamp with rising AppliedRev should count as human override")
	}
	// Reverse order: human first (rev 2), L3 second (rev 3) must not count.
	l3Later := l3
	l3Later.BaseRev, l3Later.AppliedRev = &rev2, &rev3
	humanEarlier := human
	humanEarlier.BaseRev, humanEarlier.AppliedRev = &rev1, &rev2
	if metrics.HumanSteerOverrides(l3Later, humanEarlier) {
		t.Fatal("reverse AppliedRev order must not count as human override")
	}
	// Missing AppliedRev never counts.
	noRev := human
	noRev.AppliedRev = nil
	if metrics.HumanSteerOverrides(l3, noRev) {
		t.Fatal("steer without AppliedRev must not count as override")
	}

	// Verify AIOverturnRate uses AppliedRev ordering when timestamps match.
	db, err := store.OpenSQLite(t.Context(), filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	if err := db.Update(ctx, func(tx store.Tx) error {
		obj := domain.Objective{ID: "obj-1", Title: "O1", Priority: 1, CreatedBy: human.Author, CreatedAt: now}
		if err := tx.InsertObjective(ctx, obj, domain.AuditRow{EventID: "ev-o1", Kind: domain.EventOKREntered, EntityKind: domain.EntityObjective, EntityID: obj.ID, Actor: human.Author, At: now}); err != nil {
			return err
		}
		kr := domain.KeyResult{ID: "kr-1", ObjectiveID: obj.ID, Title: "KR1", CreatedBy: human.Author, CreatedAt: now}
		return tx.InsertKeyResult(ctx, kr, domain.AuditRow{EventID: "ev-kr1", Kind: domain.EventOKREntered, EntityKind: domain.EntityKeyResult, EntityID: kr.ID, Actor: human.Author, At: now})
	}); err != nil {
		t.Fatal(err)
	}
	seedSteer := func(dID domain.ID, first, second domain.Steer) {
		t.Helper()
		first.DossierID, second.DossierID = dID, dID
		if err := db.Update(ctx, func(tx store.Tx) error {
			d := domain.Dossier{
				ID: dID, Handle: domain.Handle{Handle: string(dID)}, KRID: "kr-1", Owner: "alice", Rev: 1, State: domain.DossierOpen,
				WaitingOn: domain.WaitNone, Intent: domain.Intent{Rev: 1, SHA256: deliverySHA, IntentDraft: domain.IntentDraft{Goal: "goal"}},
				CreatedBy: human.Author, CreatedAt: now, LastEventAt: now,
			}
			if err := tx.InsertDossier(ctx, d, domain.AuditRow{EventID: "ev-d-" + dID, Kind: domain.EventDossierCreated, EntityKind: domain.EntityDossier, EntityID: dID, DossierID: &dID, DossierRev: &d.Rev, Actor: human.Author, At: now}); err != nil {
				return err
			}
			for _, s := range []domain.Steer{first, second} {
				if err := tx.InsertSteer(ctx, s, domain.AuditRow{EventID: "ev-" + s.ID, Kind: domain.EventSteerApplied, EntityKind: domain.EntitySteer, EntityID: s.ID, DossierID: &dID, Actor: s.Author, At: s.CreatedAt}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	seedSteer("d-rising", l3, human)
	l3Rev := l3Later
	l3Rev.ID = "s-l3-rev"
	humanRev := humanEarlier
	humanRev.ID = "s-human-rev"
	seedSteer("d-reverse", humanRev, l3Rev)

	eff, err := metrics.New(db, &fixedClock{at: now}, 0).Efficiency(ctx, domain.TimeRange{From: now.Add(-time.Hour), To: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	var got *domain.MetricReading
	for i := range eff.Diagnostic {
		if eff.Diagnostic[i].Name == string(metrics.AIOverturnRate) {
			got = &eff.Diagnostic[i]
			break
		}
	}
	if got == nil || got.Ratio == nil || *got.Ratio != (domain.MetricRatio{Numerator: 1, Denominator: 2}) {
		t.Fatalf("ai_decision_overturn_rate = %+v, want ratio 1/2 (only rising AppliedRev counts)", got)
	}
}
