package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// TestSupervisorClosesAKeyResultOfItsPerson pins what the supervisor may do without the words of its
// person (SPEC §2.6.1): close a key result whose items are all over, past its date or with a reason,
// but never an objective.
func TestSupervisorClosesAKeyResultOfItsPerson(t *testing.T) {
	f := newFixture(t)
	ctx, at := t.Context(), f.clock.at
	bobL3 := domain.Principal{ID: "bob", Kind: domain.PrincipalL3}
	for _, l3 := range []domain.Principal{aliceSupervisor, bobL3} {
		unwrap(f.svc.UpsertMember(ctx, domain.Principal{ID: l3.ID, Kind: domain.PrincipalHuman}, UpsertMemberRequest{MemberID: l3.ID}))(t)
		routeTestSupervisor(t, f, l3, l3.ID)
	}
	past, ahead := at.AddDate(0, 0, -2).Format(time.DateOnly), at.AddDate(0, 0, 2).Format(time.DateOnly)
	goal := func(due string, states ...domain.DossierState) domain.KeyResult {
		kr := unwrap(f.svc.CreateKeyResult(ctx, aliceOwner, f.kr.ObjectiveID, "Goal"))(t)
		kr.DueOn = due
		put(&f.db.tx.krs, kr.ID, kr)
		for _, state := range states {
			id := f.ids.NewID()
			put(&f.db.tx.dossiers, id, domain.Dossier{ID: id, KRID: kr.ID, Owner: aliceOwner.ID, State: state, Handle: domain.NewHandle(kr.Handle.Handle, "W", 1)})
		}
		return kr
	}
	objective := unwrap(f.svc.CreateObjective(ctx, aliceOwner, "Nothing open", 1))(t)
	if err := f.svc.SetObjectiveClosed(ctx, aliceSupervisor, objective.ID, true); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "needs the words of its person") {
		t.Errorf("closing an objective without the words of its person = %v, want a refusal that asks for them", err)
	}
	equal(t, "objective closed", f.db.tx.objectives[objective.ID].Closed, false)
	done := []domain.DossierState{domain.DossierConfirmed, domain.DossierCancelled}
	for _, tc := range []struct {
		name   string
		kr     domain.KeyResult
		actor  domain.Principal
		reason string
		want   string // recorded reason, or part of the refusal
		refuse bool
	}{
		{"past its date", goal(past, done...), aliceSupervisor, "", "due date " + past + " passed", false},
		{"early with a reason", goal(ahead, done...), aliceSupervisor, "Both imports run.", "Both imports run.", false},
		{"early without one", goal(ahead, done...), aliceSupervisor, " ", "--reason", true},
		{"no date and no reason", goal("", done...), aliceSupervisor, "", "--reason", true},
		{"open work", goal(past, domain.DossierConfirmed, domain.DossierRunning), aliceSupervisor, "Met.", "running", true},
		{"parked work", goal(past, domain.DossierConfirmed, domain.DossierParked), aliceSupervisor, "Met.", "parked", true},
		{"never any work", goal(past), aliceSupervisor, "Met.", "no work", true},
		{"another member's supervisor", goal(past, done...), bobL3, "Met.", "only the supervisor of the person", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.clock.at = f.clock.at.Add(time.Minute)
			before := len(f.db.tx.events)
			err := f.svc.SetKeyResultClosed(ctx, tc.actor, tc.kr.ID, true, tc.reason)
			if tc.refuse {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("refusal = %v, want %q", err, tc.want)
				}
				equal(t, "still open", f.db.tx.krs[tc.kr.ID].Closed, false)
				equal(t, "events", len(f.db.tx.events), before)
				return
			}
			check(t, err)
			equal(t, "closed", f.db.tx.krs[tc.kr.ID].Closed, true)
			ev := f.db.tx.events[len(f.db.tx.events)-1]
			equal(t, "event", ev.Kind, domain.EventOKRClosed)
			equal(t, "actor", ev.Actor, tc.actor)
			equal(t, "reason", ev.Detail.ReasonCode, tc.want)
			team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
			shown := team.Decisions.Items[0]
			equal(t, "shown actor", shown.Actor, domain.ID(tc.actor.String()))
			equal(t, "shown reason", shown.Items[0].Text, tc.want)

			if err := f.svc.SetKeyResultClosed(ctx, tc.actor, tc.kr.ID, false, "Again."); !errors.Is(err, ErrForbidden) {
				t.Errorf("the supervisor reopened it: %v", err)
			}
			check(t, f.svc.SetKeyResultClosed(ctx, aliceOwner, tc.kr.ID, false, ""))
			equal(t, "open again", f.db.tx.krs[tc.kr.ID].Closed, false)
		})
	}
}
