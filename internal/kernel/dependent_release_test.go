package kernel

import (
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestDependentStartsAfterLanding(t *testing.T) {
	ff, upstream, _ := confirmPostMergeItem(t)
	ctx := t.Context()

	equal(t, "upstream confirms at landing", upstream.State, domain.DossierConfirmed)

	depDraft := ff.draft(upstream.ID)
	depDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	dep := unwrap(ff.svc.CreateDossier(ctx, owner, depDraft))(t)

	equal(t, "dependent is not waiting on deps", dep.WaitingOn, domain.WaitNone)
	check(t, ff.svc.Sweep(ctx))
	lease := pullRole(t, ff, domain.RunWorker)
	equal(t, "dependent worker starts", *lease.Run.DossierID, dep.ID)
}

// A dependent starts when every repository of the item it builds on carries the delivery, before
// that item's checks, review or person have confirmed it.
func TestDependentReleasedOnLanding(t *testing.T) {
	human := domain.Check{ID: "human-1", Kind: domain.CheckHuman, Spec: "alice approves", Required: true}
	for name, tc := range map[string]struct {
		repos  []domain.Repository
		checks []domain.Check
	}{
		"one repository":   {[]domain.Repository{{ID: "repo-1"}}, nil},
		"human acceptance": {[]domain.Repository{{ID: "repo-1"}}, []domain.Check{human}},
		"two repositories": {[]domain.Repository{{ID: "repo-1"}, {ID: "repo-2"}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			ff.db.tx.repositories = append(ff.db.tx.repositories, tc.repos...)
			draft := ff.draft()
			for _, repo := range tc.repos {
				draft.RepoTargets = append(draft.RepoTargets, domain.RepoTarget{RepoID: repo.ID})
			}
			draft.Intent.Acceptance = append([]domain.Check{{ID: "probe-1", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}, tc.checks...)
			upstream := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
			draft = ff.draft(upstream.ID)
			draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
			dep := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)

			check(t, ff.svc.Sweep(ctx))
			delivery := ff.deliverWork("alice-work", len(tc.repos))
			for i, repo := range tc.repos {
				equal(t, "dependent before the landing", ff.dossier(dep.ID).WaitingOn, domain.WaitDeps)
				target := "refs/heads/main"
				if len(tc.repos) > 1 {
					target = string(repo.ID) + ":" + target
				}
				ff.land(upstream.ID, target, strings.Repeat(string(rune('a'+i)), 40))
			}
			equal(t, "upstream is not confirmed", ff.dossier(upstream.ID).State, domain.DossierDelivered)
			equal(t, "dependent after the landing", ff.dossier(dep.ID).WaitingOn, domain.WaitNone)

			ff.review(delivery, domain.DecisionApprove)
			ff.probe(delivery, domain.VerificationPass)
			if len(tc.checks) > 0 {
				equal(t, "a person still has to accept", ff.dossier(upstream.ID).State, domain.DossierDelivered)
				unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(ff.dossier(upstream.ID), "alice-approve", domain.DecisionApprove)))(t)
			}
			equal(t, "upstream confirmed", ff.dossier(upstream.ID).State, domain.DossierConfirmed)
		})
	}
}

func TestDependentWaitReasonOmitsLandedUpstream(t *testing.T) {
	ff, landed, _ := postMergeFixture(t)
	ctx := t.Context()

	openDraft := ff.draft()
	openDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	unstarted := unwrap(ff.svc.CreateDossier(ctx, owner, openDraft))(t)

	// B depends on both the landed item (still delivered) and an open item.
	bothDraft := ff.draft(landed.ID, unstarted.ID)
	bothDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	both := unwrap(ff.svc.CreateDossier(ctx, owner, bothDraft))(t)

	// C depends only on the landed item.
	onlyLandedDraft := ff.draft(landed.ID)
	onlyLandedDraft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
	onlyLanded := unwrap(ff.svc.CreateDossier(ctx, owner, onlyLandedDraft))(t)

	// DossierView for B must name the unstarted item, not the landed one.
	view := unwrap(ff.svc.DossierView(ctx, both.ID))(t)
	if view.Wait == nil || view.Wait.WaitingOn != domain.WaitDeps || view.Wait.Detail == nil || view.Wait.Detail.Ref != unstarted.ID {
		t.Fatalf("both wait = %+v, want dependency %s", view.Wait, unstarted.ID)
	}

	// DossierView for C must show no dependency wait.
	onlyView := unwrap(ff.svc.DossierView(ctx, onlyLanded.ID))(t)
	if onlyView.Wait == nil || onlyView.Wait.WaitingOn != domain.WaitNone || onlyView.Wait.SecondaryDetail != nil {
		t.Fatalf("onlyLanded wait = %+v, want the scheduler wait without dependencies", onlyView.Wait)
	}

	// Now view Status and Goals DAG must omit the landed upstream from blockers.
	now := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	for _, line := range now.Status {
		if line.DossierID == both.ID {
			if len(line.WaitsFor) != 1 || line.WaitsFor[0].DossierID != unstarted.ID {
				t.Fatalf("status WaitsFor for both = %+v, want only %s", line.WaitsFor, unstarted.ID)
			}
		}
		if line.DossierID == onlyLanded.ID && len(line.WaitsFor) != 0 {
			t.Fatalf("status WaitsFor for onlyLanded = %+v, want empty", line.WaitsFor)
		}
	}
	goals := unwrap(ff.svc.GoalsView(ctx))(t)
	for _, node := range goals.DAG {
		if node.DossierID == both.ID && !slices.Equal(node.BlockedBy, []domain.ID{unstarted.ID}) {
			t.Fatalf("goals BlockedBy for both = %v, want [%s]", node.BlockedBy, unstarted.ID)
		}
		if node.DossierID == onlyLanded.ID && len(node.BlockedBy) != 0 {
			t.Fatalf("goals BlockedBy for onlyLanded = %v, want empty", node.BlockedBy)
		}
	}
}
