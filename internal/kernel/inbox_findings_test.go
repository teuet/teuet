package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestInboxExcludesDecidedFindings: a finding an L3 or human has already decided -- acknowledged,
// acted, or dismissed -- is no longer live work; only a still-open finding belongs in the Now
// inbox (AttentionView), here a P0 one, and the L3 brief (SPEC §5.3–§5.4, requirement 1). A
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

	view := unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t)
	brief := unwrap(f.svc.L3Brief(ctx, owner, owner.ID))(t)
	for name, lines := range map[string][]domain.StatusLine{"attention": view.Owner, "brief": brief.Waiting} {
		if len(lines) != 1 || lines[0].Ref != "f-open" || lines[0].More != 0 {
			t.Errorf("%s = %+v, want only the open finding", name, lines)
		}
	}
}
