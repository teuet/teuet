package kernel

import (
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestTransferTakesQuestionsFromDeputy covers that the old owner's deputy, and whoever else the old
// owner asked, cannot answer on the item after it went to somebody else (SPEC §7.1).
func TestTransferTakesQuestionsFromDeputy(t *testing.T) {
	ctx := t.Context()
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	carol := domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}
	dave := domain.Principal{ID: "dave", Kind: domain.PrincipalHuman}
	f := newFixture(t)
	for _, m := range []domain.ID{bob.ID, carol.ID, dave.ID} {
		unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: m}))(t)
	}
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: owner.ID, DeputyID: ptr(carol.ID)}))(t)
	d := f.create()
	deadline := f.clock.at.Add(time.Minute)
	expiring := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID}, Question: "Authorize the change?",
		Options: []string{"approve", "reject"}, TimeoutDefault: domain.TimeoutRouteToDeputy, Deadline: &deadline,
	}))(t)
	chosen := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Kind: domain.AskProductTradeoff, Addressee: dave.ID, DossierIDs: []domain.ID{d.ID},
		Question: "Keep streaming?", Options: []string{"yes", "no"},
	}))(t)
	work := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{
		Addressee: dave.ID, Work: &domain.WorkRequest{ForDossierID: d.ID, Goal: "Provide the feed"},
	}))(t)
	f.clock.at = deadline
	check(t, f.svc.Sweep(ctx))
	var routed domain.Ask
	for _, a := range f.db.tx.asks {
		if a.State == domain.AskOpen && a.Addressee == carol.ID {
			routed = a
		}
	}
	equal(t, "routed to the deputy", routed.Question, expiring.Question)

	unwrap(f.svc.TransferDossier(ctx, owner, d.ID, bob.ID, "bob continues"))(t)

	for _, tc := range []struct {
		by     domain.Principal
		ask    domain.ID
		option string
	}{{carol, routed.ID, "approve"}, {dave, chosen.ID, "yes"}} {
		if _, err := f.svc.AnswerAsk(ctx, tc.by, AskAnswer{AskID: tc.ask, Option: tc.option}); !errors.Is(err, ErrForbidden) {
			t.Errorf("answer by %s after transfer err = %v, want ErrForbidden", tc.by.ID, err)
		}
		equal(t, "moved to the new owner", unwrap(f.svc.Ask(ctx, tc.ask))(t).Addressee, bob.ID)
	}
	equal(t, "work request stays", unwrap(f.svc.Ask(ctx, work.ID))(t).Addressee, dave.ID)
	unwrap(f.svc.AnswerAsk(ctx, bob, AskAnswer{AskID: routed.ID, Option: "approve"}))(t)
}
