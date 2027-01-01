package kernel

import (
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestSpaceCapsAndAutonomyNeedTheirOwner covers SPEC §6.10 and §7.1: the team cap and the autonomy
// policy are the space owner's in person, and a KR cap is the goal owner's.
func TestSpaceCapsAndAutonomyNeedTheirOwner(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	unwrap(ff.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bob.ID}))(t)
	bobKR := unwrap(ff.svc.CreateKeyResult(ctx, bob, ff.kr.ObjectiveID, "Bob KR", domain.GoalFields{Owner: &bob.ID}))(t)
	proof := domain.SHA256Hex([]byte("owner-supervisor-session"))
	lease := unwrap(ff.svc.SwitchL3(ctx, owner, L3SwitchRequest{
		Mode: domain.L3Manual, Runtime: "alpha", ExpectedEpoch: new(int64(0)), ProofHash: proof,
	}))(t)
	supervised := WithL3Session(ctx, lease.Epoch, proof)

	team := SetRollingCapRequest{Scope: "team", DailyCapUSD: 10}
	own := SetRollingCapRequest{Scope: "kr:" + string(bobKR.ID), DailyCapUSD: 10}
	refused := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: err = %v, want ErrForbidden", what, err)
		}
	}
	_, err := ff.svc.SetRollingCap(ctx, bob, team)
	refused("bob sets the team cap", err)
	_, err = ff.svc.SetRollingCap(supervised, owner, team)
	refused("space owner's supervisor sets the team cap", err)
	_, err = ff.svc.SetRollingCap(ctx, owner, own)
	refused("space owner sets bob's KR cap", err)
	_, err = ff.svc.SetAutonomy(ctx, bob, domain.AutonomyPolicy{})
	refused("bob sets the autonomy policy", err)
	_, err = ff.svc.SetAutonomy(supervised, owner, domain.AutonomyPolicy{})
	refused("space owner's supervisor sets the autonomy policy", err)

	unwrap(ff.svc.SetRollingCap(ctx, owner, team))(t)
	unwrap(ff.svc.SetAutonomy(ctx, owner, domain.AutonomyPolicy{}))(t)
	unwrap(ff.svc.SetRollingCap(ctx, bob, own))(t)
}
