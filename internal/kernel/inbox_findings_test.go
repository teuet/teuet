package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestInboxExcludesDecidedFindings: a finding an L3 or human has already decided -- acknowledged,
// acted, or dismissed -- is no longer live work; only a still-open finding belongs in the Now
// inbox (AttentionView), here a P0 one, and the L3 brief's open_findings (SPEC §5.3–§5.4, requirement 1). A
// decided finding stays readable on its dossier, not surfaced as something to act on again.
func TestInboxExcludesDecidedFindings(t *testing.T) {
	f := newFixture(t)
	ctx := f.t.Context()
	d := f.create()

	mk := func(id string, state domain.FindingState) domain.AuditFinding {
		return domain.AuditFinding{
			ID: domain.ID(id), DossierID: d.ID, Addressee: owner.ID, State: state,
			Severity: domain.SeverityP0, RecommendedAction: "Check the delivered receipt.",
			CreatedAt: f.clock.at,
		}
	}
	findings := []domain.AuditFinding{
		mk("f-open", domain.FindingOpen),
		mk("f-ack", domain.FindingAcknowledged),
		mk("f-acted", domain.FindingActed),
		mk("f-dismissed", domain.FindingDismissed),
	}
	f.db.tx.findings = findings

	at := f.clock.at.Add(time.Hour)
	view := buildAttentionView([]domain.Dossier{d}, nil, nil, findings, owner.ID, at)
	foundIDs := map[domain.ID]bool{}
	for _, it := range view.Items {
		foundIDs[it.FindingID] = true
	}
	if !foundIDs["f-open"] {
		t.Fatal("open finding missing from the Now inbox")
	}
	for _, decided := range []domain.ID{"f-ack", "f-acted", "f-dismissed"} {
		if foundIDs[decided] {
			t.Fatalf("decided finding %s appeared in the Now inbox", decided)
		}
	}

	brief := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t)
	var briefIDs []domain.ID
	for _, bf := range brief.OpenFindings {
		briefIDs = append(briefIDs, bf.ID)
	}
	if !slicesContainsID(briefIDs, "f-open") {
		t.Fatalf("open finding missing from brief.OpenFindings: %v", briefIDs)
	}
	for _, decided := range []domain.ID{"f-ack", "f-acted", "f-dismissed"} {
		if slicesContainsID(briefIDs, decided) {
			t.Fatalf("decided finding %s appeared in brief.OpenFindings: %v", decided, briefIDs)
		}
	}
}
