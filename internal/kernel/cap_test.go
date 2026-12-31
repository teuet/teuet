package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// setCaps changes the caps of an item the way `teuet route` does.
func (ff *fleetFixture) setCaps(actor domain.Principal, id domain.ID, payload domain.SteerPayload) error {
	ff.t.Helper()
	ff.svc.(*service).steering = steer.New(ff.ids)
	d := ff.dossier(id)
	_, err := ff.svc.ApplySteer(ff.t.Context(), actor, steer.Request{
		DossierID: id, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Payload: payload,
	})
	return err
}

// TestReviewedReworkPublishesPastItsCap: a rework uses up the cap, its owner raises it for the
// review, the review uses it up again, and the checks and the publication still complete.
func TestReviewedReworkPublishesPastItsCap(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	ff.svc.(*service).cfg.Coord = coord.New(ff.ids)
	pull := func() PullLeaseResult {
		return unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	}
	completeReviewProbe(t, ff, *pullRole(t, ff, domain.RunVerifier).Run, commit.SHA256)
	review := pullRole(t, ff, domain.RunReviewer)
	reject := dispositionReceipt(t, *review.Run, commit.SHA256, domain.DecisionReject)
	reject.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "first review")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, reject))(t)

	check(t, ff.setCaps(owner, d.ID, domain.SteerPayload{WallCap: ptr(time.Minute)}))
	worker := *pullRole(t, ff, domain.RunWorker).Run
	ff.clock.at = ff.clock.at.Add(time.Minute)
	next := artifact(domain.ArtifactCommit, "reworked delivery")
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, receipt(worker, next)))(t)
	equal(t, "review over the cap", ff.dossier(d.ID).WaitingOn, domain.WaitBudget)
	wait, _ := nowWait(t, ff.fixture, d.ID)
	if wait.WaitingOn != domain.WaitBudget || wait.Detail == nil || wait.Detail.Token != "dossier wall-time cap reached" {
		t.Fatalf("shown wait = %+v, detail %+v", wait, wait.Detail)
	}
	completeReviewProbe(t, ff, *pullRole(t, ff, domain.RunVerifier).Run, next.SHA256)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "review over the cap after its checks", ff.dossier(d.ID).WaitingOn, domain.WaitBudget)
	if got := pull(); got.Leased && got.Run.Role != domain.RunCoordinator { // it is no work of the item
		t.Fatalf("a %s run started past the cap", got.Run.Role)
	}

	before := ff.dossier(d.ID)
	check(t, ff.setCaps(owner, d.ID, domain.SteerPayload{WallCap: ptr(2 * time.Minute)}))
	after := ff.dossier(d.ID)
	equal(t, "goal revision", after.Intent.Rev, before.Intent.Rev)
	equal(t, "delivery", after.Delivery.ArtifactSHA256, before.Delivery.ArtifactSHA256)
	check(t, ff.svc.Sweep(ctx))
	review = pullRole(t, ff, domain.RunReviewer)
	ff.clock.at = ff.clock.at.Add(time.Minute)
	equal(t, "cap used up again", unwrap(command{s: ff.svc.(*service), ctx: ctx, tx: &ff.db.tx, at: ff.clock.at}.budgetBlocked(after))(t), "dossier wall-time cap reached")
	approve := dispositionReceipt(t, *review.Run, next.SHA256, domain.DecisionApprove)
	approve.Artifacts = []domain.Artifact{artifact(domain.ArtifactLog, "pkg/example.go:1 second review")}
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, approve))(t)

	merging := pullRole(t, ff, domain.RunMerge)
	req := reviewPublicationRequest(ff.dossier(d.ID), merging, next.SHA256)
	permit := unwrap(ff.svc.CheckSideEffect(ctx, ff.nodeAct, req))(t)
	equal(t, "publication refused because of", permit.Reason, "")
	unwrap(ff.svc.RecordSideEffect(ctx, ff.nodeAct, RecordSideEffectRequest{
		OpID: req.OpID, RunID: req.RunID, LeaseEpoch: req.LeaseEpoch, LeaseNonce: req.LeaseNonce,
		State: domain.SideEffectCommitted, ResultRef: strings.Repeat("c", 40),
	}))(t)
	unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: req.RunID, LeaseEpoch: req.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
	if got := pull(); got.Leased { // the check after the merge
		completeReviewProbe(t, ff, *got.Run, next.SHA256)
	}
	equal(t, "item", ff.dossier(d.ID).State, domain.DossierConfirmed)
}

// TestCapHoldsReviewOfOpenChange: content changed outside owes a review, and while the cap holds
// it the item waits on budget, not on the change that is still open.
func TestCapHoldsReviewOfOpenChange(t *testing.T) {
	x := newExternalEdit(t)
	ctx := t.Context()
	x.clock.at = x.clock.at.Add(time.Minute)
	check(t, x.setCaps(owner, x.d.ID, domain.SteerPayload{TokensCap: ptr(int64(1))}))
	equal(t, "reviewed change", x.dossier(x.d.ID).WaitingOn, domain.WaitExternal)
	open := artifact(domain.ArtifactCommit, "bob's commit")
	x.report.ObservedArtifact = &open
	unwrap(x.svc.ResolveSideEffect(ctx, x.nodeAct, x.report))(t)
	check(t, x.svc.Sweep(ctx))
	equal(t, "wait", x.dossier(x.d.ID).WaitingOn, domain.WaitBudget)
	wait, _ := nowWait(t, x.fixture, x.d.ID)
	equal(t, "shown wait", wait.WaitingOn, domain.WaitBudget)

	check(t, x.setCaps(owner, x.d.ID, domain.SteerPayload{TokensCap: ptr(int64(0))}))
	if got := x.dossier(x.d.ID).Budget.TokensCap; got != nil {
		t.Fatalf("token cap = %d, want none", *got)
	}
	check(t, x.svc.Sweep(ctx))
	completeReviewProbe(t, x.fleetFixture, *pullRole(t, x.fleetFixture, domain.RunVerifier).Run, open.SHA256)
	x.review(open, domain.DecisionApprove)
	equal(t, "wait after the review", x.dossier(x.d.ID).WaitingOn, domain.WaitExternal)
}

func TestHostedOwnerChangesBothCaps(t *testing.T) {
	f := newHostL3Fixture(t)
	f.svc.(*service).steering = steer.New(f.ids)
	d := f.create()
	node := f.registerNode("node-a")
	unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	lease := f.db.tx.hostedL3Leases[owner.ID]
	ctx := t.Context()
	session := WithL3Session(ctx, lease.Epoch, lease.ProofHash)
	req := steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{TokensCap: ptr(int64(100)), WallCap: ptr(time.Hour)},
	}
	result := unwrap(f.svc.ApplySteer(ctx, owner, req))(t)
	equal(t, "applied", result.Outcome, steer.Applied)
	got := f.dossier(d.ID)
	equal(t, "tokens", *got.Budget.TokensCap, int64(100))
	equal(t, "wall", *got.Budget.WallCap, time.Hour)
	req.BaseRev = &got.Rev
	for _, tc := range []struct {
		ctx   context.Context
		actor domain.Principal
		want  error
	}{
		// Their supervisor passes the gate and only finds nothing left to change.
		{session, domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}, ErrInvalid},
		{ctx, domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}, ErrForbidden},
		{WithL3Session(ctx, lease.Epoch+1, lease.ProofHash), owner, ErrStaleEpoch},
	} {
		if _, err := f.svc.ApplySteer(tc.ctx, tc.actor, req); !errors.Is(err, tc.want) {
			t.Errorf("caps by %v: %v, want %v", tc.actor, err, tc.want)
		}
	}
	req.Payload.RequiredCapabilities = &[]string{"alpha"}
	if _, err := f.svc.ApplySteer(ctx, owner, req); !errors.Is(err, ErrInvalid) ||
		!strings.Contains(err.Error(), "teuet route") || !strings.Contains(err.Error(), "supervisor") {
		t.Fatalf("mixed steer: %v", err)
	}
	req.Payload.TokensCap, req.Payload.WallCap = nil, nil
	if _, err := f.svc.ApplySteer(ctx, owner, req); !errors.Is(err, errHostedL3OnDuty) {
		t.Fatalf("planning: %v", err)
	}
	equal(t, "revision", f.dossier(d.ID).Rev, got.Rev)
	equal(t, "lease", f.db.tx.hostedL3Leases[owner.ID], lease)
}

func TestOnlyTheOwningMemberChangesItsCaps(t *testing.T) {
	ff := newFleetFixture(t)
	d := ff.create()
	sup := domain.Principal{ID: "owner", Kind: domain.PrincipalL3}
	unwrap(ff.svc.IssueToken(t.Context(), owner, IssueTokenRequest{Owner: owner.ID, Principal: sup, TokenHash: domain.SHA256Hex([]byte("owner-l3"))}))(t)
	raise := domain.SteerPayload{TokensCap: ptr(int64(10)), WallCap: ptr(time.Hour)}
	for _, actor := range []domain.Principal{
		l0, ff.nodeAct, {ID: "run-1", Kind: domain.PrincipalRun}, {ID: "bob", Kind: domain.PrincipalHuman}, {ID: "bob", Kind: domain.PrincipalL3},
	} {
		if err := ff.setCaps(actor, d.ID, raise); !errors.Is(err, ErrForbidden) {
			t.Errorf("caps by %v: %v, want forbidden", actor, err)
		}
	}
	if err := ff.setCaps(owner, d.ID, domain.SteerPayload{WallCap: ptr(-time.Hour)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("negative cap: %v", err)
	}
	equal(t, "untouched", ff.dossier(d.ID).Rev, d.Rev)
	check(t, ff.setCaps(owner, d.ID, raise))
	got := ff.dossier(d.ID)
	equal(t, "token cap", *got.Budget.TokensCap, int64(10))
	equal(t, "wall cap", *got.Budget.WallCap, time.Hour)
	last := ff.db.tx.events[len(ff.db.tx.events)-1]
	for i := len(ff.db.tx.events) - 1; last.Kind != domain.EventDossierSteered; i-- {
		last = ff.db.tx.events[i]
	}
	if len(last.Detail.Changes) != 1 || last.Detail.Changes[0].Field != "budget" || last.Actor != owner {
		t.Fatalf("recorded change = %+v", last)
	}
	check(t, ff.setCaps(sup, d.ID, domain.SteerPayload{TokensCap: ptr(int64(20))}))
	equal(t, "cap set by the owner's supervisor", *ff.dossier(d.ID).Budget.TokensCap, int64(20))
}
