package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// An approval that leaves the item open says why in its response (SPEC §4.5).
func TestApprovalReportsWhyItemStaysOpen(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	ctx := t.Context()

	wantReason := func(t *testing.T, got domain.Verdict, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(got.OpenReason, part) {
				t.Fatalf("open reason %q lacks %q", got.OpenReason, part)
			}
		}
	}

	t.Run("review still running", func(t *testing.T) {
		ff := newFleetFixture(t)
		ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-1"})
		draft := ff.draft()
		draft.RepoTargets = []domain.RepoTarget{{RepoID: "repo-1"}}
		d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
		check(t, ff.svc.Sweep(ctx))
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		commit := artifact(domain.ArtifactCommit, "review-pending")
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(*worker.Run, commit)))(t)
		review := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		equal(t, "reviewer is running", review.Run.Role, domain.RunReviewer)

		v := unwrap(ff.svc.RecordVerdict(ctx, owner, verdict(ff.dossier(d.ID), "approve", domain.DecisionApprove)))(t)
		wantReason(t, v, "the review")
		equal(t, "still delivered", ff.dossier(d.ID).State, domain.DossierDelivered)
	})

	t.Run("required check missing", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{Goal: "Needs a probe", Acceptance: []domain.Check{
				{ID: "unit-tests", Kind: domain.CheckProbe, Spec: "go test ./...", Required: true}}},
		})
		v := unwrap(f.svc.RecordVerdict(ctx, alice, verdict(d, "approve", domain.DecisionApprove)))(t)
		wantReason(t, v, "required check unit-tests")
	})

	t.Run("human check open", func(t *testing.T) {
		f := newFixture(t)
		grant := unwrap(f.svc.CreateGrant(ctx, alice, CreateGrantRequest{GranteeID: aliceL3.ID, Scope: "verdict"}))(t)
		d := deliverWithDraft(f, domain.DossierDraft{
			Owner: alice.ID,
			Intent: domain.IntentDraft{Goal: "Needs a human", Acceptance: []domain.Check{
				{ID: "h1", Kind: domain.CheckHuman, Spec: "sign-off", Required: true}}},
		})
		v := unwrap(f.svc.RecordVerdict(ctx, aliceL3, delegatedApprove(d, "delegated", grant.ID)))(t)
		wantReason(t, v, "the human check")
	})

	t.Run("item waits on L2", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Parked on L2"}})
		waiting := d
		waiting.State, waiting.WaitingOn = domain.DossierRunning, domain.WaitL2
		put(&f.db.tx.dossiers, d.ID, waiting)
		v := unwrap(f.svc.RecordVerdict(ctx, alice, verdict(d, "approve", domain.DecisionApprove)))(t)
		wantReason(t, v, "running", "l2")
	})

	t.Run("closed item has no reason", func(t *testing.T) {
		f := newFixture(t)
		d := deliverWithDraft(f, domain.DossierDraft{Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Closes"}})
		v := unwrap(f.svc.RecordVerdict(ctx, alice, verdict(d, "approve", domain.DecisionApprove)))(t)
		equal(t, "state", f.dossier(d.ID).State, domain.DossierConfirmed)
		equal(t, "reason", v.OpenReason, "")
	})
}
