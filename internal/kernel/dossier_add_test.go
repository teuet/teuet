package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestDossierAddRefusesCapsThatAdmitNoRun(t *testing.T) {
	f := newFixture(t)
	for want, budget := range map[string]domain.Budget{
		"tokens_cap must be greater than 0, got 0":  {TokensCap: ptr(int64(0))},
		"tokens_cap must be greater than 0, got -5": {TokensCap: ptr(int64(-5))},
		"wall_cap must be greater than 0, got 0s":   {WallCap: ptr(time.Duration(0))},
		"wall_cap must be greater than 0, got -1m":  {WallCap: ptr(-time.Minute)},
	} {
		draft := f.draft()
		draft.Budget = budget
		_, err := f.svc.CreateDossier(t.Context(), owner, draft)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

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

func TestDossierAddRefusesFleetBranchWithoutSuggestingRelease(t *testing.T) {
	f := newFixture(t)
	f.db.tx.repositories = []domain.Repository{{ID: "repo-1", Root: t.TempDir()}}
	draft := f.draft()
	draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1", Branch: "fleet/worker"}}
	_, err := f.svc.CreateDossier(t.Context(), owner, draft)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	if strings.Contains(err.Error(), "release/") || !strings.Contains(err.Error(), "integration") {
		t.Fatalf("unexpected error message: %v", err)
	}
}
