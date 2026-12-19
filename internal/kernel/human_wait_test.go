package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// A required human check is acceptance evidence the owner still owes: after delivery the record says
// waiting on human, nothing confirms without the decision, and the decision settles the wait.
func TestUndecidedRequiredHumanCheckWaitsOnHumanAndHoldsConfirmation(t *testing.T) {
	f := newFixture(t)
	draft := f.draft()
	draft.Intent.Acceptance = []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "Approve the change", Required: true}}
	d := f.deliver(unwrap(f.svc.CreateDossier(t.Context(), owner, draft))(t))
	equal(t, "delivered", d.State, domain.DossierDelivered)
	equal(t, "owner still owes the decision", d.WaitingOn, domain.WaitHuman)

	unwrap(f.svc.RecordVerdict(t.Context(), owner, verdict(d, "approve", domain.DecisionApprove)))(t)
	d = f.dossier(d.ID)
	equal(t, "confirmed once decided", d.State, domain.DossierConfirmed)
	equal(t, "nothing owed", d.WaitingOn, domain.WaitNone)
}
