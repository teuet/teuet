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

// TestLandedCommitIsNotUnclaimed: the merge commit of teuet is no work a person has to claim.
func TestLandedCommitIsNotUnclaimed(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	landed := strings.Repeat("a", 40)
	items := []domain.UnclaimedWork{
		{ID: "merge", ObservationID: "merge-seen", ExpiresAt: at.Add(time.Hour)},
		{ID: "alice", ObservationID: "alice-seen", ExpiresAt: at.Add(time.Hour)},
	}
	observations := []domain.Observation{{ID: "merge-seen", GitOID: landed}, {ID: "alice-seen", GitOID: strings.Repeat("b", 40)}}
	got := unclaimedItems(items, observations, nil, nil, func(obs domain.Observation) bool { return obs.GitOID == landed }, at)
	if len(got) != 1 || got[0].ID != "alice" {
		t.Fatalf("unclaimed = %+v, want the commit of alice only", got)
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
