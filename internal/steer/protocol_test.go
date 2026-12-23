package steer

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestCounterOverrideOwnerPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     domain.Principal
		second    domain.Principal
		ownerWins bool
		reason    string
		elapsed   time.Duration
		wantGoal  string
		wantRev   domain.Revision
	}{
		{"effective owner", peer, owner, false, "owner_precedence", time.Minute, "second position", 3},
		{"challenging owner", owner, peer, true, "owner_precedence", time.Minute, "first position", 4},
		{"unrelated owner", peer, session, false, "", time.Hour, "second position", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, domain.DossierOpen)
			first := submit(t, f, tc.first, goal(1, "first position"), testEpoch, Applied)
			second := submit(t, f, tc.second, goal(2, "second position", first.Steer.ID), testEpoch, Applied)
			before := f.read(t)
			third := submit(t, f, tc.first, goal(3, "first position", second.Steer.ID), testEpoch.Add(tc.elapsed), Contested)
			after := f.read(t)
			if after.dossier.Rev != tc.wantRev || after.dossier.Intent.Goal != tc.wantGoal || len(after.conflicts) != 1 ||
				!reflect.DeepEqual(after.steers[:2], before.steers) || !reflect.DeepEqual(third.Conflict, &after.conflicts[0]) {
				t.Fatalf("contest result=%+v snapshot=%+v", third, after)
			}
			conflict := after.conflicts[0]
			if conflict.PreviousSteerID != second.Steer.ID || conflict.ChallengingSteerID != third.Steer.ID ||
				conflict.Owner != owner.ID || conflict.ResolvedAt != nil || conflict.ResolutionSteerID != nil ||
				conflict.ResolutionVerdictID != nil || len(after.events(domain.EventSteerResolved)) != 0 {
				t.Fatalf("persisted contest = %+v", conflict)
			}
			effectiveID, dissentID := second.Steer.ID, third.Steer.ID
			if tc.ownerWins {
				effectiveID, dissentID = third.Steer.ID, second.Steer.ID
				if third.Steer.AppliedRev == nil || third.Steer.Disposition != domain.SteerApplied ||
					after.dossier.Intent.SHA256 == before.dossier.Intent.SHA256 {
					t.Fatalf("owner's challenge did not take effect: %+v", third.Steer)
				}
			} else if third.Steer.AppliedRev != nil || third.Steer.Disposition != domain.SteerDissent ||
				after.dossier.Intent.SHA256 != before.dossier.Intent.SHA256 {
				t.Fatalf("dissent changed the effective intent: %+v", third.Steer)
			}
			if conflict.EffectiveSteerID != effectiveID {
				t.Fatalf("effective steer = %s, want %s", conflict.EffectiveSteerID, effectiveID)
			}
			contests := after.events(domain.EventSteerContested)
			if len(contests) != 1 || contests[0].Detail.ReasonCode != tc.reason {
				t.Fatalf("contest events = %+v, want reason %q", contests, tc.reason)
			}
			dissents := after.events(domain.EventSteerDissentRecorded)
			if len(dissents) != 1 || dissents[0].EntityID != dissentID || dissents[0].Detail.ActiveCorrection ||
				!slices.Equal(dissents[0].Detail.RelatedIDs, []domain.ID{conflict.ID, owner.ID}) {
				t.Fatalf("dissent events = %+v", dissents)
			}
		})
	}
}

func openApproachContest(t *testing.T, f *fixture) Result {
	t.Helper()
	first := submit(t, f, peer, approach(1, "first position"), testEpoch, Applied)
	second := submit(t, f, session, approach(2, "second position", first.Steer.ID), testEpoch, Applied)
	return submit(t, f, peer, approach(3, "first position", second.Steer.ID), testEpoch, Contested)
}

func TestOpenContestHoldsPositionAndOwnerCanResolveBySteer(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	open := openApproachContest(t, f)
	dissent := submit(t, f, owner, approach(3, "uncited change", open.Conflict.EffectiveSteerID), testEpoch, Dissent)
	if dissent.Steer.Disposition != domain.SteerDissent || dissent.Conflict.ID != open.Conflict.ID {
		t.Fatalf("uncited steer bypassed open contest: %+v", dissent)
	}
	submit(t, f, peer, priority(3, 2), testEpoch, Applied)
	req := approach(3, "owner choice")
	req.ResolvesConflictID = &open.Conflict.ID
	submit(t, f, owner, req, testEpoch, Stale)
	req.BaseRev = ptr(domain.Revision(4))
	for _, actor := range []domain.Principal{peer, session, {ID: owner.ID, Kind: domain.PrincipalL3}} {
		if _, err := f.apply(t.Context(), actor, req, testEpoch); err == nil {
			t.Fatalf("actor %+v resolved the owner's contest", actor)
		}
	}
	result := submit(t, f, owner, req, testEpoch.Add(time.Minute), Applied)
	after := f.read(t)
	if result.CurrentRev != 5 || after.dossier.Approach != "owner choice" || *after.dossier.Priority != 2 || len(after.conflicts) != 1 {
		t.Fatalf("resolution result = %+v, snapshot = %+v", result, after)
	}
	stored := after.conflicts[0]
	if stored.ResolvedAt == nil || stored.ResolutionSteerID == nil || *stored.ResolutionSteerID != result.Steer.ID ||
		stored.EffectiveSteerID != result.Steer.ID || !reflect.DeepEqual(result.Conflict, &stored) ||
		len(after.events(domain.EventSteerResolved)) != 1 {
		t.Fatalf("resolution was not persisted: %+v", stored)
	}
	req.BaseRev = &result.CurrentRev
	if _, err := f.apply(t.Context(), owner, req, testEpoch); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate contest resolution error = %v", err)
	}
}

func TestOwnerCanResolveBySteerOnAnotherScope(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	open := openApproachContest(t, f)
	req := priority(open.CurrentRev, 2)
	req.ResolvesConflictID = &open.Conflict.ID
	result := submit(t, f, owner, req, testEpoch.Add(time.Minute), Applied)
	after := f.read(t)
	if len(after.conflicts) != 1 || !reflect.DeepEqual(result.Conflict, &after.conflicts[0]) {
		t.Fatalf("resolution result = %+v, conflicts = %+v", result, after.conflicts)
	}
	resolved := after.conflicts[0]
	if resolved.EffectiveSteerID != open.Conflict.EffectiveSteerID ||
		resolved.ResolutionSteerID == nil || *resolved.ResolutionSteerID != result.Steer.ID ||
		after.dossier.Approach != "second position" || after.dossier.Priority == nil || *after.dossier.Priority != 2 {
		t.Fatalf("resolution changed the contested position: %+v", after)
	}
}

func TestOwnerCanResolveByVerdict(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	open := openApproachContest(t, f)
	ctx := t.Context()
	at := testEpoch.Add(time.Minute)
	verdict := domain.Verdict{ID: "verdict", ArtifactSHA256: artifactHash, DossierID: dossierID, IntentRev: 1,
		Decision: domain.DecisionApprove, Reason: "Owner accepts the effective position", Principal: owner,
		Provenance: domain.VerdictHuman, Unsolicited: true, IdempotencyKey: "key", CreatedAt: at}
	if err := f.db.Update(ctx, func(tx store.Tx) error {
		return tx.InsertVerdict(ctx, verdict, seedEvent(domain.EventVerdictRecorded, domain.EntityVerdict, verdict.ID, at))
	}); err != nil {
		t.Fatal(err)
	}
	resolve := func(id domain.ID, v domain.Verdict) error {
		return f.db.Update(ctx, func(tx store.Tx) error { return f.processor.ResolveByVerdict(ctx, tx, id, v) })
	}
	for _, tc := range []struct {
		name string
		edit func(*domain.Verdict)
	}{
		{"nonowner", func(v *domain.Verdict) { v.Principal = peer }},
		{"L3", func(v *domain.Verdict) { v.Principal.Kind = domain.PrincipalL3 }},
		{"relay", func(v *domain.Verdict) { v.Provenance = domain.VerdictHumanRelayed }},
		{"denied", func(v *domain.Verdict) { v.DeniedAt = &at }},
		{"old intent", func(v *domain.Verdict) { v.IntentRev = 0 }},
		{"old verdict", func(v *domain.Verdict) { v.CreatedAt = testEpoch.Add(-time.Microsecond) }},
		{"other dossier", func(v *domain.Verdict) { v.DossierID = "other" }},
		{"invalid decision", func(v *domain.Verdict) { v.Decision = "unknown" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := verdict
			tc.edit(&v)
			if err := resolve(open.Conflict.ID, v); err == nil {
				t.Fatal("invalid verdict resolved the contest")
			}
		})
	}
	if err := resolve("unknown", verdict); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown contest error = %v", err)
	}
	before := f.read(t)
	for range 2 {
		if err := resolve(open.Conflict.ID, verdict); err != nil {
			t.Fatal(err)
		}
	}
	after := f.read(t)
	stored := after.conflicts[0]
	if !reflect.DeepEqual(before.dossier, after.dossier) || stored.ResolvedAt == nil || !stored.ResolvedAt.Equal(at) ||
		stored.ResolutionVerdictID == nil || *stored.ResolutionVerdictID != verdict.ID || stored.ResolutionSteerID != nil ||
		stored.EffectiveSteerID != open.Conflict.EffectiveSteerID || len(after.events(domain.EventSteerResolved)) != 1 {
		t.Fatalf("verdict resolution state = %+v", after)
	}
}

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
	first := after.steers[3]
	submit(t, f, session, goal(7, "L3 correction", first.ID), testEpoch.Add(CorrectionWindow), Applied)
}

func TestReciprocalReversalWindowWithInterveningEdit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		want    Outcome
	}{
		{"inside", CorrectionWindow - time.Microsecond, Contested},
		{"boundary", CorrectionWindow, Applied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, domain.DossierOpen)
			first := submit(t, f, peer, approach(1, "first"), testEpoch, Applied)
			reversed := testEpoch.Add(time.Minute)
			submit(t, f, session, approach(2, "second", first.Steer.ID), reversed, Applied)
			edit := submit(t, f, session, approach(3, "second refined"), reversed.Add(time.Minute), Applied)
			result := submit(t, f, peer, approach(4, "first", edit.Steer.ID), reversed.Add(tc.elapsed), tc.want)
			if tc.want == Contested && (result.Conflict == nil || result.Conflict.ResolvedAt != nil || result.CurrentRev != 4) {
				t.Fatalf("reciprocal contest result = %+v", result)
			}
		})
	}
}

func TestOverrideMayIncludeDistinctHistoricalCitations(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	first := submit(t, f, peer, approach(1, "first"), testEpoch, Applied)
	second := submit(t, f, session, approach(2, "second", first.Steer.ID), testEpoch, Applied)
	at := testEpoch.Add(CorrectionWindow)
	third := submit(t, f, owner, approach(3, "third", first.Steer.ID, second.Steer.ID), at, Applied)
	fourth := submit(t, f, peer, approach(4, "fourth", third.Steer.ID), at, Applied)
	got := f.read(t)
	if got.dossier.Approach != "fourth" || len(got.conflicts) != 0 ||
		!slices.Equal(got.steers[2].Overrides, []domain.ID{first.Steer.ID, second.Steer.ID}) ||
		got.steers[3].ID != fourth.Steer.ID {
		t.Fatalf("historical citation changed the effective reversal: %+v", got)
	}
}

func TestLifecycleOverrideUsesTheCurrentPark(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	parked := submit(t, f, owner, park(1), testEpoch, Applied)
	reactivate := mutation(domain.SteerReactivate, parked.CurrentRev, domain.SteerPayload{})
	if _, err := f.apply(t.Context(), peer, reactivate, testEpoch); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reversal without a park citation returned %v", err)
	}
	reactivate.Overrides = []domain.ID{parked.Steer.ID}
	result := submit(t, f, peer, reactivate, testEpoch, Applied)
	again := park(result.CurrentRev)
	again.Overrides = []domain.ID{result.Steer.ID}
	reparked := submit(t, f, owner, again, testEpoch, Contested)
	if f.read(t).dossier.State != domain.DossierParked ||
		reparked.Conflict == nil || reparked.Conflict.EffectiveSteerID != reparked.Steer.ID {
		t.Fatalf("owner park counter-override = %+v", reparked)
	}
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

func TestRoutingSteersHaveTheirOwnPositionAndCorrectionBudget(t *testing.T) {
	f := newFixture(t, domain.DossierOpen)
	f.interrupts = true
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	route := func(base domain.Revision, runtime string, overrides ...domain.ID) Request {
		caps := []string{runtime}
		req := mutation(domain.SteerGoalAcceptance, base, domain.SteerPayload{RequiredCapabilities: &caps})
		req.Overrides = overrides
		return req
	}
	submit(t, f, alice, route(1, "alice"), testEpoch, Applied)
	submit(t, f, alice, route(2, "bob"), testEpoch, Applied)
	lastRoute := submit(t, f, alice, route(3, "not:bob"), testEpoch, Applied)
	// The same author still has both corrections after three routing changes.
	submit(t, f, alice, goal(4, "Write the report"), testEpoch, Applied)
	second := goal(5, "Write the report in English")
	tier := domain.TierHigh
	second.Payload.MinModelTier = &tier
	submit(t, f, alice, second, testEpoch, Applied)
	if _, err := f.apply(t.Context(), bob, route(6, "bob"), testEpoch); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("reversing a routing position without citing it returned %v", err)
	}
	submit(t, f, bob, route(6, "bob", lastRoute.Steer.ID), testEpoch, Applied)
	submit(t, f, alice, goal(7, "Write the report in French"), testEpoch, RateLimited)
	f = newFixture(t, domain.DossierOpen)
	f.interrupts = true
	submit(t, f, alice, goal(1, "Write the report"), testEpoch, Applied)
	submit(t, f, alice, goal(2, "Write the report in English"), testEpoch, Applied)
	submit(t, f, alice, route(3, "alice"), testEpoch, Applied)
	submit(t, f, alice, goal(4, "Write the report in French"), testEpoch, RateLimited)
	// A different author's goal can follow a routing-only change.
	f = newFixture(t, domain.DossierOpen)
	submit(t, f, alice, route(1, "alice"), testEpoch, Applied)
	submit(t, f, bob, goal(2, "Write the report"), testEpoch, Applied)
}
