package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func costPtr(c float64) *float64 { return &c }

func TestTimedOutQuestionStaysInDecisionsUntilResolved(t *testing.T) {
	for _, answer := range []bool{true, false} {
		name := "withdraw"
		if answer {
			name = "answer"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			ctx := t.Context()
			d := f.create()
			ask := unwrap(f.svc.OpenAsk(ctx, owner, askRequest(d)))(t)
			f.clock.at = ask.Deadline
			check(t, f.svc.Sweep(ctx))

			decision := func() bool {
				view := unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t)
				return slices.ContainsFunc(view.Owner, func(line domain.StatusLine) bool {
					return line.Ask != nil && line.Ask.ID == ask.ID && line.Ask.State == domain.AskTimedOut &&
						slices.Equal(line.Ask.Options, ask.Options)
				})
			}
			equal(t, "owner sees timed-out question with its options", decision(), true)
			equal(t, "timeout never grants permission", unwrap(f.svc.Ask(ctx, ask.ID))(t).AnswerOption, nil)
			if answer {
				closed := unwrap(f.svc.AnswerAsk(ctx, owner, AskAnswer{AskID: ask.ID, Option: "yes"}))(t)
				equal(t, "explicit owner answer", closed.State, domain.AskAnswered)
			} else {
				closed := unwrap(f.svc.WithdrawAsk(ctx, owner, ask.ID))(t)
				equal(t, "withdrawal", closed.State, domain.AskWithdrawn)
			}
			equal(t, "resolved question leaves decisions", decision(), false)
			equal(t, "resolved question releases item", f.dossier(d.ID).WaitingOn == domain.WaitHuman, false)
		})
	}
}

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

	equal(t, "one reminder for each pool missing costs", len(view.Reminders), 2)
	equal(t, "reminder names the pool", view.Reminders[0], "model costs incomplete on pool-incomplete")
	equal(t, "all models uncosted", view.Reminders[1], "model costs incomplete on pool-uncosted")
}

func TestAttentionListsEachHumanWaitOnceInStableOrder(t *testing.T) {
	f := newFixture(t)
	f.online()
	ctx := t.Context()
	humanCheck := func() domain.Dossier {
		draft := f.draft()
		draft.Intent.Acceptance = []domain.Check{{ID: "human", Kind: domain.CheckHuman, Spec: "Approve", Required: true}}
		return f.settle(f.deliver(unwrap(f.svc.CreateDossier(ctx, owner, draft))(t)))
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
	items := append(slices.Clone(view.Owner), view.L3...)
	needsHuman := 0
	for _, lane := range unwrap(f.svc.BoardView(ctx, owner.ID))(t).Lanes {
		for _, kr := range lane.KeyResults {
			for _, row := range kr.Rows {
				if row.WaitingOn == domain.WaitHuman {
					needsHuman++
				}
			}
		}
	}
	equal(t, "items = NeedsHuman cells + fleet asks", len(items), needsHuman+1)
	equal(t, "no idle while items wait", view.Idle == nil, true)

	seen := map[domain.ID]int{}
	var ids []domain.ID
	for _, it := range items {
		seen[it.DossierID]++
		ids = append(ids, it.Key())
	}
	equal(t, "first dossier listed once", seen[first.ID], 1)
	equal(t, "second dossier listed once", seen[second.ID], 1)
	equal(t, "the ask rides on its dossier", slices.ContainsFunc(items, func(it domain.StatusLine) bool { return it.DossierID == second.ID && it.Ref == askOn.ID }), true)
	equal(t, "the longest standing leads", items[0].DossierID, first.ID)
	equal(t, "fleet ask listed", slices.ContainsFunc(items, func(it domain.StatusLine) bool { return it.Ref == fleet.ID && it.DossierID == "" }), true)

	again := unwrap(f.svc.AttentionView(ctx, owner, owner.ID))(t)
	var idsAgain []domain.ID
	for _, it := range append(again.Owner, again.L3...) {
		idsAgain = append(idsAgain, it.Key())
	}
	equal(t, "two reads agree", slices.Equal(ids, idsAgain), true)

	// With nothing waiting, both lists are empty arrays and Idle is set.
	empty := buildAttentionView(workFacts{}, owner.ID)
	equal(t, "empty lists are not nil", empty.Owner != nil && empty.L3 != nil, true)
	equal(t, "idle is set", empty.Idle != nil, true)
}
