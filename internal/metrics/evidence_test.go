package metrics_test

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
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
