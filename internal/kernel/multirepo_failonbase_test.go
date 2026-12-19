package kernel

import (
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// TestMultiRepoFailOnBaseNotSilentlyPassed covers requirement 4 of the dossier goal:
// renderLeaseBrief only ever resolves a verifier's commit (and so its base) for a dossier with
// exactly one repository target (internal/dispatch/scheduler.go renderLeaseBrief). A multi-repo
// dossier with a required fail_on_base probe therefore never carries a base and would silently
// take verifyFailOnBaseDeliveryOnly's post-merge-only path pre-merge too, passing without ever
// testing the base. Reject it outright at dossier add and at a goal_acceptance steer instead.
func TestMultiRepoFailOnBaseNotSilentlyPassed(t *testing.T) {
	failOnBase := domain.Check{ID: "check", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}
	twoRepos := []domain.RepoTarget{{RepoID: "repo-a"}, {RepoID: "repo-b"}}

	t.Run("rejected at dossier add", func(t *testing.T) {
		f := newFixture(t)
		draft := f.draft()
		draft.RepoTargets = twoRepos
		draft.Intent.Acceptance = []domain.Check{failOnBase}
		_, err := f.svc.CreateDossier(f.t.Context(), owner, draft)
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected a multi-repo fail_on_base check to be rejected, got err=%v", err)
		}
	})

	t.Run("a single repo target is unaffected", func(t *testing.T) {
		f := newFixture(t)
		draft := f.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-a"}}
		draft.Intent.Acceptance = []domain.Check{failOnBase}
		if _, err := f.svc.CreateDossier(f.t.Context(), owner, draft); err != nil {
			t.Fatalf("a single-repo fail_on_base check must still be accepted: %v", err)
		}
	})

	t.Run("a dossier with no repository target is unaffected", func(t *testing.T) {
		// A dossier with no merge target is always scored from the delivery leg alone, by
		// design (verifyFailOnBaseDeliveryOnly); only the multi-repo case is rejected.
		f := newFixture(t)
		draft := f.draft()
		draft.Intent.Acceptance = []domain.Check{failOnBase}
		if _, err := f.svc.CreateDossier(f.t.Context(), owner, draft); err != nil {
			t.Fatalf("a repo-less fail_on_base check must still be accepted: %v", err)
		}
	})

	t.Run("rejected at a goal_acceptance steer too", func(t *testing.T) {
		f := newFixture(t)
		draft := f.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-a"}}
		d := unwrap(f.svc.CreateDossier(f.t.Context(), owner, draft))(t)

		intent := domain.IntentDraft{Goal: d.Intent.Goal, Acceptance: []domain.Check{failOnBase}}
		rev := d.Rev
		_, err := f.svc.ApplySteer(f.t.Context(), owner, steer.Request{
			DossierID: d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &intent, RepoTargets: &twoRepos},
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected a multi-repo fail_on_base check to be rejected on steer, got err=%v", err)
		}
	})
}
