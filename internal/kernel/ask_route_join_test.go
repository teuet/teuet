package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A question routed to a deputy is opened by L0, which may change every item. It must not join
// another owner's question and so change what that owner waits on.
func TestRoutedAskDoesNotJoinAnotherOwnersQuestion(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	for _, id := range []domain.ID{alice.ID, "carol"} {
		unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: id, Timezone: "UTC"}))(t)
	}
	unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: bob.ID, Timezone: "UTC", DeputyID: ptr(domain.ID("carol"))}))(t)
	item := func(p domain.Principal) domain.ID {
		draft := f.draft()
		draft.Owner = p.ID
		return unwrap(f.svc.CreateDossier(ctx, p, draft))(t).ID
	}
	aliceItem, bobItem := item(alice), item(bob)

	long := f.clock.at.Add(30 * 24 * time.Hour)
	req := AskRequest{
		Kind: domain.AskProductTradeoff, Addressee: "carol", DossierIDs: []domain.ID{aliceItem},
		RootCauseKey: "storage-choice", Question: "Which storage?", Options: []string{"first", "second"},
		Deadline: &long, TimeoutDefault: domain.TimeoutKeepWaiting, Tier: domain.InboxP1,
	}
	aliceAsk := unwrap(f.svc.OpenAsk(ctx, alice, req))(t)

	short := f.clock.at.Add(time.Minute)
	req.Addressee, req.DossierIDs, req.Deadline = bob.ID, []domain.ID{bobItem}, &short
	req.TimeoutDefault, req.Tier = domain.TimeoutRouteToDeputy, domain.InboxP0
	bobAsk := unwrap(f.svc.OpenAsk(ctx, bob, req))(t)
	f.clock.at = short
	check(t, f.svc.Sweep(ctx))

	got := unwrap(f.svc.Ask(ctx, aliceAsk.ID))(t)
	if !got.Deadline.Equal(aliceAsk.Deadline) || got.Tier != aliceAsk.Tier || !slices.Equal(got.DossierIDs, aliceAsk.DossierIDs) {
		t.Fatalf("routing changed alice's question: deadline %v -> %v, tier %s -> %s, items %v",
			aliceAsk.Deadline, got.Deadline, aliceAsk.Tier, got.Tier, got.DossierIDs)
	}
	for _, a := range f.db.tx.asks {
		if a.ID != aliceAsk.ID && a.ID != bobAsk.ID && a.State == domain.AskOpen && a.Addressee == "carol" &&
			a.Tier == domain.InboxP0 && slices.Equal(a.DossierIDs, []domain.ID{bobItem}) {
			return
		}
	}
	t.Fatal("bob's question did not reach carol on its own")
}
