package steer

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestCorrectionLimitByAuthorAndWindow(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	// Non-interrupting corrections before work starts do not use up the limit.
	submit(t, f, peer, approach(1, "pre-first"), testEpoch, Applied)
	submit(t, f, peer, goal(2, "pre-second"), testEpoch, Applied)
	f.interrupts = true
	submit(t, f, peer, approach(3, "first"), testEpoch, Applied)
	submit(t, f, peer, goal(4, "second"), testEpoch.Add(time.Minute), Applied)
	submit(t, f, peer, priority(5, 2), testEpoch.Add(2*time.Minute), Applied)
	before := f.read(t)
	third := submit(t, f, peer, approach(6, "third"), testEpoch.Add(CorrectionWindow-time.Microsecond), RateLimited)
	after := f.read(t)
	events := after.events(domain.EventSteerRateLimited)
	wantRetry := testEpoch.Add(CorrectionWindow)
	if third.CurrentRev != 6 || third.Steer != nil || third.RetryAt == nil || !third.RetryAt.Equal(wantRetry) ||
		!strings.Contains(third.RateLimitMessage(), wantRetry.UTC().Format(time.RFC3339)) ||
		!strings.Contains(third.RateLimitMessage(), "teuet say") ||
		!reflect.DeepEqual(before.dossier, after.dossier) ||
		!reflect.DeepEqual(before.steers, after.steers) || len(events) != 1 ||
		events[0].Detail.ReasonCode != "interrupting_correction_limit" || events[0].Detail.ActiveCorrection {
		t.Fatalf("rate limit response=%+v snapshot=%+v", third, after)
	}
	submit(t, f, peer, approach(6, "third"), testEpoch.Add(CorrectionWindow), Applied)
	submit(t, f, session, goal(7, "L3 correction"), testEpoch.Add(CorrectionWindow), Applied)
}

func TestAskClassificationComesFromLedger(t *testing.T) {
	for _, tc := range []struct {
		name      string
		author    domain.Principal
		addressee domain.ID
		linked    bool
		state     domain.AskState
		askID     *domain.ID
		at        time.Time
		solicited bool
	}{
		{"matching", owner, owner.ID, true, domain.AskOpen, ptr(domain.ID("ask")), testEpoch, true},
		{"no citation", owner, owner.ID, true, domain.AskOpen, nil, testEpoch, false},
		{"missing ask", owner, owner.ID, true, domain.AskOpen, ptr(domain.ID("missing")), testEpoch, false},
		{"wrong addressee", owner, peer.ID, true, domain.AskOpen, ptr(domain.ID("ask")), testEpoch, false},
		{"wrong dossier", owner, owner.ID, false, domain.AskOpen, ptr(domain.ID("ask")), testEpoch, false},
		{"closed", owner, owner.ID, true, domain.AskWithdrawn, ptr(domain.ID("ask")), testEpoch, false},
		{"deadline", owner, owner.ID, true, domain.AskOpen, ptr(domain.ID("ask")), testEpoch.Add(time.Hour), false},
		{"L3", session, session.ID, true, domain.AskOpen, ptr(domain.ID("ask")), testEpoch, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, domain.DossierOpen)
			ask := domain.Ask{ID: "ask", Kind: domain.AskProductTradeoff, Addressee: tc.addressee,
				Question: "Which approach?", Deadline: testEpoch.Add(time.Hour), TimeoutDefault: domain.TimeoutKeepWaiting,
				Tier: domain.InboxP1, State: tc.state, OpenedAt: testEpoch}
			if tc.state != domain.AskOpen {
				ask.ClosedAt = &testEpoch
			}
			if tc.linked {
				ask.DossierIDs = []domain.ID{dossierID}
			}
			if err := f.db.Update(t.Context(), func(tx store.Tx) error {
				return tx.InsertAsk(t.Context(), ask, seedEvent(domain.EventAskOpened, domain.EntityAsk, ask.ID, testEpoch))
			}); err != nil {
				t.Fatal(err)
			}
			req := approach(1, "choose an approach")
			req.AskID = tc.askID
			result := submit(t, f, tc.author, req, tc.at, Applied)
			got := f.read(t)
			applied := got.events(domain.EventSteerApplied)
			human := tc.author.Kind == domain.PrincipalHuman
			if result.Steer.Unsolicited == tc.solicited || (result.Steer.AskID != nil) != tc.solicited ||
				!reflect.DeepEqual(*result.Steer, got.steers[0]) || len(applied) != 1 ||
				applied[0].Detail.HumanIntervention != human || applied[0].Detail.ActiveCorrection != (human && !tc.solicited) {
				t.Fatalf("steer = %+v, metric events = %+v", result.Steer, applied)
			}
		})
	}
}

func TestRoutingSteersHaveTheirOwnCorrectionBudget(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	f.interrupts = true
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	route := func(base domain.Revision, runtime string) Request {
		caps := []string{runtime}
		return mutation(domain.SteerGoalAcceptance, base, domain.SteerPayload{RequiredCapabilities: &caps})
	}
	submit(t, f, alice, route(1, "alice"), testEpoch, Applied)
	submit(t, f, alice, route(2, "bob"), testEpoch, Applied)
	submit(t, f, alice, route(3, "not:bob"), testEpoch, Applied)
	// The same author still has both corrections after three routing changes.
	submit(t, f, alice, goal(4, "Write the report"), testEpoch, Applied)
	second := goal(5, "Write the report in English")
	tier := domain.TierHigh
	second.Payload.MinModelTier = &tier
	submit(t, f, alice, second, testEpoch, Applied)
	submit(t, f, bob, route(6, "bob"), testEpoch, Applied)
	submit(t, f, alice, goal(7, "Write the report in French"), testEpoch, RateLimited)
	f = newFixture(t, domain.DossierOpen)
	f.interrupts = true
	submit(t, f, alice, goal(1, "Write the report"), testEpoch, Applied)
	submit(t, f, alice, goal(2, "Write the report in English"), testEpoch, Applied)
	submit(t, f, alice, route(3, "alice"), testEpoch, Applied)
	submit(t, f, alice, goal(4, "Write the report in French"), testEpoch, RateLimited)
}
