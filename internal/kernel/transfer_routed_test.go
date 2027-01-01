package kernel

import (
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestTransferTakesRoutedAndRunQuestions covers that questions the kernel routed to a deputy, and
// questions a run on the item asked, follow the item to its new owner (SPEC §7.1).
func TestTransferTakesRoutedAndRunQuestions(t *testing.T) {
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	carol := domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}
	dave := domain.Principal{ID: "dave", Kind: domain.PrincipalHuman}
	erin := domain.Principal{ID: "erin", Kind: domain.PrincipalHuman}

	setDeputy := func(t *testing.T, f *fixture, member, deputy domain.ID) {
		unwrap(f.svc.UpsertMember(t.Context(), owner, UpsertMemberRequest{MemberID: member, DeputyID: ptr(deputy)}))(t)
	}
	// routed asks a question that times out and returns the one the kernel puts to the deputy.
	routed := func(t *testing.T, f *fixture, d domain.Dossier, addressee, deputy domain.ID) domain.Ask {
		deadline := f.clock.at.Add(time.Minute)
		unwrap(f.svc.OpenAsk(t.Context(), owner, AskRequest{
			Kind: domain.AskProductTradeoff, Addressee: addressee, DossierIDs: []domain.ID{d.ID}, Question: "Which one?",
			Options: []string{"a", "b"}, TimeoutDefault: domain.TimeoutRouteToDeputy, Deadline: &deadline,
		}))(t)
		f.clock.at = deadline
		check(t, f.svc.Sweep(t.Context()))
		for _, a := range f.db.tx.asks {
			if a.State == domain.AskOpen && a.Addressee == deputy {
				return a
			}
		}
		t.Fatalf("question not routed to %s", deputy)
		return domain.Ask{}
	}

	for _, tc := range []struct {
		name   string
		holder domain.Principal
		open   func(*testing.T, *fixture, domain.Dossier) domain.Ask
	}{
		{"old deputy after a deputy change", carol, func(t *testing.T, f *fixture, d domain.Dossier) domain.Ask {
			setDeputy(t, f, owner.ID, carol.ID)
			a := routed(t, f, d, "", carol.ID)
			setDeputy(t, f, owner.ID, dave.ID)
			return a
		}},
		{"addressee's deputy", erin, func(t *testing.T, f *fixture, d domain.Dossier) domain.Ask {
			setDeputy(t, f, dave.ID, erin.ID)
			return routed(t, f, d, dave.ID, erin.ID)
		}},
		{"asked by a run", dave, func(t *testing.T, f *fixture, d domain.Dossier) domain.Ask {
			run := f.start(d, domain.RunWorker)
			return unwrap(f.svc.OpenAsk(t.Context(), actorFor(run), AskRequest{
				Kind: domain.AskProductTradeoff, Addressee: dave.ID, DossierIDs: []domain.ID{d.ID}, Question: "Which one?",
				Options: []string{"a", "b"},
			}))(t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t)
			for _, m := range []domain.ID{bob.ID, carol.ID, dave.ID, erin.ID} {
				unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: m}))(t)
			}
			d := f.create()
			ask := tc.open(t, f, d)

			unwrap(f.svc.TransferDossier(ctx, owner, d.ID, bob.ID, "bob continues"))(t)

			if _, err := f.svc.AnswerAsk(ctx, tc.holder, AskAnswer{AskID: ask.ID, Option: "a"}); !errors.Is(err, ErrForbidden) {
				t.Errorf("answer by %s after transfer err = %v, want ErrForbidden", tc.holder.ID, err)
			}
			unwrap(f.svc.AnswerAsk(ctx, bob, AskAnswer{AskID: ask.ID, Option: "a"}))(t)
		})
	}
}
