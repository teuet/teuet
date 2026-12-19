package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestDossierAddRejectsUncheckedRequirements(t *testing.T) {
	f := newFixture(t)
	d := f.create()
	draft := domain.DossierDraft{KRID: d.KRID, Owner: owner.ID, Intent: domain.IntentDraft{
		Goal:       "1. First\n2. Second",
		Acceptance: []domain.Check{{ID: "check", Kind: domain.CheckHuman, Spec: "Review", Required: true}},
	}}
	_, err := f.svc.CreateDossier(t.Context(), owner, draft)
	if err == nil || !strings.Contains(err.Error(), "2 numbered requirements") || !strings.Contains(err.Error(), "1 required checks") {
		t.Fatalf("unexpected error: %v", err)
	}
	draft.Intent.Acceptance = append(draft.Intent.Acceptance, domain.Check{ID: "other", Kind: domain.CheckHuman, Spec: "Review", Required: true})
	if _, err := f.svc.CreateDossier(t.Context(), owner, draft); err != nil {
		t.Fatal(err)
	}
}
