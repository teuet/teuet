package audit_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (f *auditFixture) insertProbeResult(p domain.ProbeResult) {
	f.t.Helper()
	if p.RecordedAt.IsZero() {
		p.RecordedAt = baseTime
	}
	f.update(func(tx store.Tx) error {
		return tx.InsertProbeResult(f.t.Context(), p, f.ev(domain.EventProbeRecorded, domain.EntityProbe, p.ID, &p.DossierID, p.RecordedAt))
	})
}

func probedIntent() domain.Intent {
	return domain.Intent{
		Rev: 1, SHA256: domain.Hash(strings.Repeat("a", 64)),
		IntentDraft: domain.IntentDraft{
			Goal: "Ship it",
			Acceptance: []domain.Check{
				{ID: "c-suite", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true},
				{ID: "c-targeted", Kind: domain.CheckProbe, Spec: "go test -run Foo", Required: true},
			},
		},
	}
}

// The delivery auditor races the verifier only if its brief hides what the verifier has already
// found: this asserts the brief states each required check's verification status (pending, pass,
// fail, inconclusive) and the probe result ids behind it, as of brief time, per numbered
// requirement 1 of the fix.
func TestAuditorBriefCarriesPerCheckVerificationStatus(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(2 * time.Hour)

	delivery := domain.Delivery{ArtifactSHA256: domain.Hash(strings.Repeat("b", 64)), IntentRev: 1, DeliveredAt: baseTime}
	f.insertDossier(domain.Dossier{ID: "d-mix", State: domain.DossierDelivered, Intent: probedIntent(), Delivery: &delivery})
	f.insertRun(domain.Run{ID: "run-verifier", DossierID: ptr(domain.ID("d-mix")), Role: domain.RunVerifier})
	f.insertProbeResult(domain.ProbeResult{
		ID: "pr-suite", DossierID: "d-mix", IntentRev: 1, DeliverySHA256: delivery.ArtifactSHA256,
		CheckID: "c-suite", RunID: "run-verifier", EvidenceSHA256: domain.Hash(strings.Repeat("b", 64)),
		Result: domain.VerificationPass,
	})

	var triggers []audit.AuditTrigger
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = f.eng.SelectTriggers(t.Context(), r, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(triggers) != 1 || triggers[0].DossierID != "d-mix" || triggers[0].Kind != domain.TriggerDelivered {
		t.Fatalf("triggers = %+v, want one delivered trigger for d-mix", triggers)
	}

	var pack struct {
		Instructions string `json:"instructions"`
		Dossier      struct {
			CheckVerification []struct {
				CheckID        domain.ID   `json:"check_id"`
				Required       bool        `json:"required"`
				Status         string      `json:"status"`
				ProbeResultIDs []domain.ID `json:"probe_result_ids,omitempty"`
			} `json:"check_verification"`
		} `json:"dossier"`
	}
	if err := json.Unmarshal([]byte(triggers[0].ContextBrief), &pack); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pack.Instructions, "pending") || !strings.Contains(pack.Instructions, "L0's call") {
		t.Fatalf("instructions do not say acceptance is L0's call from probe results: %s", pack.Instructions)
	}
	byCheck := map[domain.ID]struct {
		Status string
		IDs    []domain.ID
	}{}
	for _, cv := range pack.Dossier.CheckVerification {
		byCheck[cv.CheckID] = struct {
			Status string
			IDs    []domain.ID
		}{cv.Status, cv.ProbeResultIDs}
	}
	if got := byCheck["c-suite"]; got.Status != "pass" || len(got.IDs) != 1 || got.IDs[0] != "pr-suite" {
		t.Fatalf("c-suite verification = %+v, want pass with [pr-suite]", got)
	}
	if got := byCheck["c-targeted"]; got.Status != "pending" || len(got.IDs) != 0 {
		t.Fatalf("c-targeted verification = %+v, want pending with no probe ids", got)
	}
}

// Live 2026-12-16: the delivery auditor ran in parallel with the verifier and raised
// a false P0 "artifact unverified" before any probe result existed. This asserts the delivered
// trigger is held back while every required probe/mutation check is still pending verification,
// and fires once the verifier reports its first result, so an "unverified" finding can never be
// raised on a brief with nothing to judge (requirement 2 of the fix).
func TestAuditorUnverifiedFindingNotRaisedWhileVerificationPending(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(2 * time.Hour)

	delivery := domain.Delivery{ArtifactSHA256: domain.Hash(strings.Repeat("b", 64)), IntentRev: 1, DeliveredAt: baseTime}
	f.insertDossier(domain.Dossier{ID: "d-pending", State: domain.DossierDelivered, Intent: probedIntent(), Delivery: &delivery})
	f.insertRun(domain.Run{ID: "run-verifier", DossierID: ptr(domain.ID("d-pending")), Role: domain.RunVerifier})

	hasDelivered := func(triggers []audit.AuditTrigger) bool {
		for _, trig := range triggers {
			if trig.DossierID == "d-pending" && trig.Kind == domain.TriggerDelivered {
				return true
			}
		}
		return false
	}

	var triggers []audit.AuditTrigger
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = f.eng.SelectTriggers(t.Context(), r, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if hasDelivered(triggers) {
		t.Fatalf("delivered trigger fired before the verifier reported any result: %+v", triggers)
	}

	// The verifier reports its first result (even a failing one): the delivery auditor may now
	// be scheduled, with a brief that states the real status instead of silence.
	f.insertProbeResult(domain.ProbeResult{
		ID: "pr-suite", DossierID: "d-pending", IntentRev: 1, DeliverySHA256: delivery.ArtifactSHA256,
		CheckID: "c-suite", RunID: "run-verifier", EvidenceSHA256: domain.Hash(strings.Repeat("b", 64)),
		Result: domain.VerificationFail,
	})
	if err := f.db.View(t.Context(), func(r store.Reader) error {
		var err error
		triggers, err = f.eng.SelectTriggers(t.Context(), r, now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !hasDelivered(triggers) {
		t.Fatalf("delivered trigger did not fire once the verifier reported its first result: %+v", triggers)
	}
}
