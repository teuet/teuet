package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func costPtr(c float64) *float64 { return &c }

// A pool whose owner declared a cost (SPEC §4.3) for some but not all of its models gets a
// standalone reminder in the attention view; a pool with no cost declared at all, or with every
// model costed, gets none (dossier goal O7.KR1).
func TestAttentionRemindsIncompleteModelCosts(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	incomplete := domain.PoolSnapshot{
		ID: "pool-incomplete", NodeID: "node-a", Runtime: "fake",
		Models: []string{"model-mid", "model-high"},
		ModelCapabilities: []domain.ModelCapability{
			{Name: "model-mid", Tier: domain.TierMid, Cost: costPtr(0.5)},
			{Name: "model-high", Tier: domain.TierHigh},
		},
		Circuit: domain.CircuitClosed,
	}
	complete := domain.PoolSnapshot{
		ID: "pool-complete", NodeID: "node-a", Runtime: "fake",
		Models: []string{"model-low"},
		ModelCapabilities: []domain.ModelCapability{
			{Name: "model-low", Tier: domain.TierLow, Cost: costPtr(0.1)},
		},
		Circuit: domain.CircuitClosed,
	}
	uncosted := domain.PoolSnapshot{
		ID: "pool-uncosted", NodeID: "node-a", Runtime: "fake",
		Models:  []string{"model-strong"},
		Circuit: domain.CircuitClosed,
	}
	put(&f.db.tx.pools, incomplete.ID, incomplete)
	put(&f.db.tx.pools, complete.ID, complete)
	put(&f.db.tx.pools, uncosted.ID, uncosted)

	view := unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t)

	equal(t, "one reminder, for the incomplete pool only", len(view.Reminders), 1)
	equal(t, "reminder names the pool", view.Reminders[0], "model costs incomplete on pool-incomplete")
}

func TestAttentionListsEachHumanWaitOnceInStableOrder(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	humanCheck := func() domain.Dossier {
		draft := f.draft()
		draft.Intent.Acceptance = []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "Approve", Required: true}}
		return f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t))
	}
	first, second := humanCheck(), humanCheck()
	f.create() // running work waits on nobody

	// An open Ask on a waiting dossier rides on its item; a fleet-level Ask is its own item with the earliest deadline.
	f.clock.at = f.clock.at.Add(time.Minute)
	askOn := unwrap(f.svc.OpenAsk(ctx, owner, AskRequest{Kind: domain.AskProductTradeoff, DossierIDs: []domain.ID{second.ID}, RootCauseKey: "k1", Question: "Ship?", Options: []string{"yes", "no"}}))(t)
	fleet := domain.Ask{ID: "ask-fleet", Kind: domain.AskProductTradeoff, Addressee: owner.ID, Question: "Budget?", Options: []string{"raise", "hold"},
		Deadline: f.clock.at.Add(time.Hour), State: domain.AskOpen, OpenedAt: f.clock.at}
	put(&f.db.tx.asks, fleet.ID, fleet)

	view := unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t)
	needsHuman := 0
	for _, lane := range unwrap(f.svc.BoardView(ctx))(t).Lanes {
		for _, kr := range lane.KeyResults {
			for _, row := range kr.Rows {
				if row.WaitingOn == domain.WaitHuman {
					needsHuman++
				}
			}
		}
	}
	equal(t, "items = NeedsHuman cells + fleet asks", len(view.Items), needsHuman+1)
	equal(t, "no idle while items wait", view.Idle == nil, true)

	seen := map[domain.ID]int{}
	var ids []domain.ID
	for _, it := range view.Items {
		seen[it.DossierID]++
		ids = append(ids, cmpID(it))
	}
	equal(t, "first dossier listed once", seen[first.ID], 1)
	equal(t, "second dossier listed once", seen[second.ID], 1)
	equal(t, "the ask rides on its dossier", slices.ContainsFunc(view.Items, func(it domain.AttentionItem) bool { return it.DossierID == second.ID && it.AskID == askOn.ID }), true)
	equal(t, "deadline items lead", view.Items[0].Deadline != nil && view.Items[len(view.Items)-1].Deadline == nil, true)
	equal(t, "undated item is the unasked confirm", view.Items[len(view.Items)-1].DossierID, first.ID)
	equal(t, "fleet ask listed", slices.ContainsFunc(view.Items, func(it domain.AttentionItem) bool { return it.AskID == fleet.ID && it.DossierID == "" }), true)

	again := unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t)
	var idsAgain []domain.ID
	for _, it := range again.Items {
		idsAgain = append(idsAgain, cmpID(it))
	}
	equal(t, "two reads agree", slices.Equal(ids, idsAgain), true)

	// With nothing waiting, Items is an empty array and Idle is set.
	empty := buildAttentionView(nil, nil, nil, nil, owner.ID, f.clock.at)
	equal(t, "empty items are not nil", empty.Items != nil && len(empty.Items) == 0, true)
	equal(t, "idle is set", empty.Idle != nil, true)
}

func cmpID(it domain.AttentionItem) domain.ID {
	if it.DossierID != "" {
		return it.DossierID
	}
	return it.AskID
}
