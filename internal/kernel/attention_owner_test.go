package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
)

// TestAttentionSplitsOwnerFromL3 checks the attention split (SPEC §14.1): a question that the supervisor may not
// answer and a delivery that only the person may approve need the owner, also when a finding stands on the same
// item; a finding alone and a delivery that a grant covers are the supervisor's.
func TestAttentionSplitsOwnerFromL3(t *testing.T) {
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	mk := func(id string, state domain.DossierState) domain.Dossier {
		d := domain.Dossier{ID: domain.ID(id), State: state, WaitingOn: domain.WaitHuman}
		d.Intent.Goal = "Deliver " + id
		return d
	}
	findingDossier := mk("d-finding", domain.DossierRunning)
	findingDossier.WaitingOn = domain.WaitNone
	bothDossier := mk("d-both", domain.DossierDelivered)
	grantedDossier := mk("d-granted", domain.DossierDelivered)
	confirmDossier := mk("d-confirm", domain.DossierDelivered)
	humanCtxDossier := mk("d-human", domain.DossierRunning)
	riskDossier := mk("d-risk", domain.DossierRunning)
	fieldDossier := mk("d-field", domain.DossierRunning)
	dossiers := []domain.Dossier{findingDossier, bothDossier, grantedDossier, confirmDossier, humanCtxDossier, riskDossier, fieldDossier}

	findings := []domain.AuditFinding{{ID: "f1", DossierID: findingDossier.ID, Addressee: "u", State: domain.FindingOpen,
		Severity: domain.SeverityP0, RecommendedAction: "Check the delivered receipt."}}
	findings = append(findings, findings[0])
	findings[1].ID, findings[1].DossierID = "f2", bothDossier.ID

	asks := []domain.Ask{
		{ID: "a-human", DossierIDs: []domain.ID{humanCtxDossier.ID}, Addressee: "u", State: domain.AskOpen,
			Question: "Which vendor should we keep?", UniquelyHuman: "Only the owner knows which vendor holds the contract."},
		{ID: "a-risk", Kind: domain.AskIrreversibleRisk, DossierIDs: []domain.ID{riskDossier.ID}, Addressee: "u", State: domain.AskOpen,
			Question: "Proceed with the irreversible migration?"},
		{ID: "a-field", Kind: domain.AskFieldAcceptance, DossierIDs: []domain.ID{fieldDossier.ID}, Addressee: "u", State: domain.AskOpen,
			Question: "Accept the field result?"},
	}

	facts := attentionFacts(at, dossiers, nil, asks, findings)
	facts.delegated = map[domain.ID]bool{grantedDossier.ID: true}
	view := buildAttentionView(facts, "u")

	level := map[domain.ID]string{}
	for _, it := range view.Owner {
		level[it.Key()] = "owner"
	}
	for _, it := range view.L3 {
		level[it.Key()] = "l3"
	}

	equal(t, "a finding goes to l3", level[findingDossier.ID], "l3")
	equal(t, "a delivery that a grant covers goes to l3", level[grantedDossier.ID], "l3")
	equal(t, "a delivery awaiting the person's approval goes to owner", level[confirmDossier.ID], "owner")
	equal(t, "a finding does not hide the approval", level[bothDossier.ID], "owner")
	equal(t, "a question the supervisor may not answer goes to owner", level[fieldDossier.ID], "owner")
	equal(t, "an ask with uniquely-human context goes to owner", level[humanCtxDossier.ID], "owner")
	equal(t, "an irreversible-risk hold goes to owner", level[riskDossier.ID], "owner")
	equal(t, "one line for each item", len(view.Owner)+len(view.L3), len(dossiers))

	// What only the person can settle speaks for its item, whatever else is open there.
	alert := domain.InboxGroup{Addressee: "u", Tier: domain.InboxP0, Alerts: []domain.Alert{{ID: "x-alert", Message: "Overdue", DossierIDs: []domain.ID{riskDossier.ID}}}}
	w := facts
	w.groups = append([]domain.InboxGroup{alert}, w.groups...)
	person := buildAttentionView(w, "u").Owner
	equal(t, "still the same lines", len(person), len(view.Owner))
	equal(t, "the question before the alert", slices.ContainsFunc(person, func(l domain.StatusLine) bool { return l.Ref == "a-risk" && slices.Equal(l.Notes, []string{"Overdue"}) }), true)
}

// attentionFacts is a snapshot of the work with one inbox group for each Ask and finding. The supervisor of "u" is active.
func attentionFacts(at time.Time, dossiers []domain.Dossier, krs []domain.KeyResult, asks []domain.Ask, findings []domain.AuditFinding) workFacts {
	w := workFacts{asOf: at, dossiers: dossiers, byID: indexDossiers(dossiers), krs: krs, asks: asks,
		supervisors: supervisors{at, map[domain.ID]bool{"u": true}, map[domain.ID]audit.L3Presence{"u": {LastSeen: at}}}}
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
