package kernel

import (
	"slices"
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

	view := buildAttentionView(attentionFacts(at, dossiers, nil, asks, findings), "u")

	level := map[domain.ID]string{}
	for _, it := range view.Owner {
		level[it.Key()] = "owner"
	}
	for _, it := range view.L3 {
		level[it.Key()] = "l3"
	}

	equal(t, "a finding goes to l3", level[findingDossier.ID], "l3")
	equal(t, "a delivery awaiting confirmation goes to l3", level[confirmDossier.ID], "l3")
	equal(t, "a field-acceptance ask without human context goes to l3", level[fieldDossier.ID], "l3")
	equal(t, "an ask with uniquely-human context goes to owner", level[humanCtxDossier.ID], "owner")
	equal(t, "an irreversible-risk hold goes to owner", level[riskDossier.ID], "owner")
	equal(t, "one line for each item", len(view.Owner)+len(view.L3), len(dossiers))

	// What only the person can settle speaks for its item, whatever else is open there.
	alert := domain.InboxGroup{Addressee: "u", Tier: domain.InboxP0, Alerts: []domain.Alert{{ID: "x-alert", DossierIDs: []domain.ID{riskDossier.ID}}}}
	w := attentionFacts(at, dossiers, nil, asks, findings)
	w.groups = append([]domain.InboxGroup{alert}, w.groups...)
	person := buildAttentionView(w, "u").Owner
	equal(t, "still both questions", len(person), 2)
	equal(t, "the question before the alert", slices.ContainsFunc(person, func(l domain.StatusLine) bool { return l.Ref == "a-risk" && l.More == 1 }), true)
}

// attentionFacts is a snapshot of the work with one inbox group for each Ask and finding.
func attentionFacts(at time.Time, dossiers []domain.Dossier, krs []domain.KeyResult, asks []domain.Ask, findings []domain.AuditFinding) workFacts {
	w := workFacts{asOf: at, dossiers: dossiers, byID: indexDossiers(dossiers), krs: krs, asks: asks}
	for _, a := range asks {
		w.groups = append(w.groups, domain.InboxGroup{Addressee: a.Addressee, Tier: domain.InboxP1, Asks: []domain.Ask{a}})
	}
	for _, f := range findings {
		if f.ForSupervisor() {
			w.groups = append(w.groups, domain.InboxGroup{Addressee: f.Addressee, Tier: domain.InboxP1, Findings: []domain.AuditFinding{f}})
		}
	}
	return w
}
