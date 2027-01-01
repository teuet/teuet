package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestAskJoinNeedsAuthorityOverItsItems(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	item := func(p domain.Principal) domain.Dossier {
		unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: p.ID, Timezone: "UTC"}))(t)
		draft := f.draft()
		draft.Owner = p.ID
		return unwrap(f.svc.CreateDossier(ctx, p, draft))(t)
	}
	a, b := item(alice), item(bob)
	ask := func(p domain.Principal, d domain.Dossier, wait time.Duration) domain.Ask {
		deadline := f.clock.at.Add(wait)
		return unwrap(f.svc.OpenAsk(ctx, p, AskRequest{
			Kind: domain.AskProductTradeoff, Addressee: alice.ID, DossierIDs: []domain.ID{d.ID},
			RootCauseKey: "storage-choice", Question: "Which storage?", Options: []string{"first", "second"},
			Deadline: &deadline, TimeoutDefault: domain.TimeoutPark,
		}))(t)
	}
	first := ask(alice, a, 48*time.Hour)
	second := ask(bob, b, time.Minute)
	if second.ID == first.ID {
		t.Fatalf("bob joined alice's question: %+v", second)
	}

	f.clock.at = f.clock.at.Add(2 * time.Minute)
	check(t, f.svc.Sweep(ctx))
	if got := f.dossier(a.ID); got.State == domain.DossierParked {
		t.Fatalf("alice's item was parked early: %+v", got)
	}
	if got := f.dossier(b.ID); got.State != domain.DossierParked {
		t.Fatalf("bob's own question did not park his item: %s", got.State)
	}
}
