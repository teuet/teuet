package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestAddresseeWithdrawalAppliesTimeoutDefault(t *testing.T) {
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	carol := domain.Principal{ID: "carol", Kind: domain.PrincipalHuman}
	for _, tc := range []struct {
		name      string
		timeout   domain.AskTimeout
		by        domain.Principal
		wantAsk   domain.AskState
		wantState domain.DossierState
		wantWait  domain.WaitingOn
	}{
		{"addressee parks", domain.TimeoutPark, carol, domain.AskTimedOut, domain.DossierParked, domain.WaitNone},
		{"addressee keeps waiting", domain.TimeoutKeepWaiting, carol, domain.AskTimedOut, domain.DossierOpen, domain.WaitHuman},
		{"addressee without deputy", domain.TimeoutRouteToDeputy, carol, domain.AskTimedOut, domain.DossierOpen, domain.WaitHuman},
		{"owner withdraws", domain.TimeoutPark, alice, domain.AskWithdrawn, domain.DossierOpen, domain.WaitNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t)
			for _, p := range []domain.Principal{alice, carol} {
				unwrap(f.svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: p.ID, Timezone: "UTC"}))(t)
			}
			draft := f.draft()
			draft.Owner = alice.ID
			d := unwrap(f.svc.CreateDossier(ctx, alice, draft))(t)
			req := askRequest(d)
			req.Addressee, req.TimeoutDefault = carol.ID, tc.timeout
			if tc.by == alice {
				req.Addressee = alice.ID
			}
			ask := unwrap(f.svc.OpenAsk(ctx, alice, req))(t)

			for range 2 { // a replay changes nothing
				got := unwrap(f.svc.WithdrawAsk(ctx, tc.by, ask.ID))(t)
				equal(t, "ask state", got.State, tc.wantAsk)
				item := f.dossier(d.ID)
				equal(t, "item state", item.State, tc.wantState)
				equal(t, "item wait", item.WaitingOn, tc.wantWait)
			}
		})
	}
}
