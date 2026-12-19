package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestAttentionSplitsOwnerFromL3 checks the attention split (SPEC §2.5): only an EVHI human-context escalation or
// an irreversible-risk/authorization Ask raised by the autonomy policy hold needs the owner; a finding, a delivery
// awaiting confirmation, and a field-acceptance Ask without human context are L3's job, not the owner's.
func TestAttentionSplitsOwnerFromL3(t *testing.T) {
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	mk := func(id string, state domain.DossierState) domain.Dossier {
		d := domain.Dossier{ID: domain.ID(id), State: state, WaitingOn: domain.WaitHuman}
		d.Intent.Goal = "Deliver " + id
		return d
	}
	findingDossier := mk("d-finding", domain.DossierDelivered)
	confirmDossier := mk("d-confirm", domain.DossierDelivered)
	humanCtxDossier := mk("d-human", domain.DossierRunning)
	riskDossier := mk("d-risk", domain.DossierRunning)
	fieldDossier := mk("d-field", domain.DossierRunning)
	dossiers := []domain.Dossier{findingDossier, confirmDossier, humanCtxDossier, riskDossier, fieldDossier}

	findings := []domain.AuditFinding{{ID: "f1", DossierID: findingDossier.ID, Addressee: "u", State: domain.FindingOpen,
		Severity: domain.SeverityP1, RecommendedAction: "Check the delivered receipt."}}

	asks := []domain.Ask{
		{ID: "a-human", DossierIDs: []domain.ID{humanCtxDossier.ID}, Addressee: "u", State: domain.AskOpen,
			Question: "Which vendor should we keep?", UniquelyHuman: "Only the owner knows which vendor holds the contract."},
		{ID: "a-risk", Kind: domain.AskIrreversibleRisk, DossierIDs: []domain.ID{riskDossier.ID}, Addressee: "u", State: domain.AskOpen,
			Question: "Proceed with the irreversible migration?"},
		{ID: "a-field", Kind: domain.AskFieldAcceptance, DossierIDs: []domain.ID{fieldDossier.ID}, Addressee: "u", State: domain.AskOpen,
			Question: "Accept the field result?"},
	}

	view := buildAttentionView(dossiers, nil, asks, findings, "u", at)

	level := map[domain.ID]string{}
	for _, it := range view.Owner {
		level[cmpID(it)] = "owner"
	}
	for _, it := range view.L3 {
		level[cmpID(it)] = "l3"
	}

	equal(t, "a finding goes to l3", level[findingDossier.ID], "l3")
	equal(t, "a delivery awaiting confirmation goes to l3", level[confirmDossier.ID], "l3")
	equal(t, "a field-acceptance ask without human context goes to l3", level[fieldDossier.ID], "l3")
	equal(t, "an ask with uniquely-human context goes to owner", level[humanCtxDossier.ID], "owner")
	equal(t, "an irreversible-risk hold goes to owner", level[riskDossier.ID], "owner")
	equal(t, "owner and l3 partition items", len(view.Owner)+len(view.L3), len(view.Items))
}
