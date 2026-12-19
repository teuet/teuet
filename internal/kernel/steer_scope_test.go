package kernel

import (
	"reflect"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// TestGoalSteerCanChangeRepoTargetsAndChecksInPlace verifies that a goal_acceptance steer can
// replace a live dossier's repository targets (paths_hint) and acceptance checks in the same
// item, as a new intent revision, instead of requiring a cancel-and-refile "retry" dossier.
// The dossier's handle and attempt history must survive the correction untouched (SPEC §2.7).
func TestGoalSteerCanChangeRepoTargetsAndChecksInPlace(t *testing.T) {
	f := newFixture(t)
	draft := domain.DossierDraft{
		KRID: f.kr.ID, Owner: owner.ID,
		Intent: domain.IntentDraft{Goal: "Fix the write amplification", Acceptance: []domain.Check{
			{ID: "c1", Kind: domain.CheckHuman, Spec: "original check", Required: true},
		}},
		RepoTargets: []domain.RepoTarget{{RepoID: "repo-a", PathsHint: []string{"a/old.go"}}},
	}
	d := unwrap(f.svc.CreateDossier(f.t.Context(), owner, draft))(t)

	// Seed attempt history the way prior worker attempts would have left it: a correction in
	// place must not lose it.
	seeded := f.db.tx.dossiers[d.ID]
	seeded.Attempts = []domain.Attempt{{AttemptNo: 1, IntentRev: d.Intent.Rev, Approach: "first try"}}
	f.db.tx.dossiers[d.ID] = seeded
	d = f.dossier(d.ID)

	wantHandle := d.Handle.Handle
	wantAttempts := d.Attempts

	newChecks := []domain.Check{{ID: "c2", Kind: domain.CheckHuman, Spec: "revised check", Required: true}}
	newTargets := []domain.RepoTarget{{RepoID: "repo-b", PathsHint: []string{"b/new.go"}}}
	result := f.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{
		Intent:      &domain.IntentDraft{Goal: d.Intent.Goal, Acceptance: newChecks},
		RepoTargets: &newTargets,
	})
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := f.dossier(d.ID)
	equal(t, "intent_rev advances", after.Intent.Rev, d.Intent.Rev+1)
	if !slices.Equal(after.Intent.Acceptance, newChecks) {
		t.Fatalf("acceptance checks = %+v, want %+v", after.Intent.Acceptance, newChecks)
	}
	if !domain.EqualRepoTargets(after.RepoTargets, newTargets) {
		t.Fatalf("repo targets = %+v, want %+v", after.RepoTargets, newTargets)
	}
	equal(t, "handle unchanged", after.Handle.Handle, wantHandle)
	if !reflect.DeepEqual(after.Attempts, wantAttempts) {
		t.Fatalf("attempts = %+v, want %+v (attempt history must be kept)", after.Attempts, wantAttempts)
	}
}
