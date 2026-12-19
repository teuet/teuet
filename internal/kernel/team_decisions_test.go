package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// A human's approvals within ten minutes are one line, finding decisions and OKR closes are decisions too,
// and an identical repeated steer collapses into one line.
func TestTeamDecisionsIncludeVerdictsAndDedupe(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	var approved []domain.Dossier
	for range 3 {
		d := f.deliver(f.create())
		unwrap(f.svc.RecordVerdict(ctx, owner, verdict(d, "approve-"+string(d.ID), domain.DecisionApprove)))(t)
		approved = append(approved, f.dossier(d.ID))
		f.clock.at = f.clock.at.Add(time.Minute)
	}
	target := f.create()
	goal := "Unify the views"
	for _, id := range []domain.ID{"s1", "s2"} { // the same revision recorded twice
		f.db.tx.steers = append(f.db.tx.steers, domain.Steer{
			ID: id, DossierID: target.ID, Author: owner, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: goal}}, CreatedAt: utc(f.clock.at),
		})
	}
	check(t, f.db.Update(ctx, func(tx store.Tx) error { // the owner acted on one finding and dismissed another
		for i, kind := range []domain.EventKind{domain.EventFindingActed, domain.EventFindingDismissed} {
			err := tx.AppendEvent(ctx, domain.AuditRow{EventID: domain.ID("ev-finding-" + string(rune('a'+i))), Kind: kind,
				EntityKind: domain.EntityFinding, EntityID: domain.ID("f" + string(rune('a'+i))), DossierID: &target.ID, Actor: owner, At: utc(f.clock.at)})
			if err != nil {
				return err
			}
		}
		return nil
	}))

	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	byKind := map[string][]domain.TeamDecision{}
	for _, d := range team.Decisions.Items {
		equal(t, "actor", d.Actor, owner.ID)
		byKind[d.Kind] = append(byKind[d.Kind], d)
	}
	equal(t, "one approve-and-land line", len(byKind["approve_landed"]), 1)
	var handles []string
	for _, item := range byKind["approve_landed"][0].Items {
		handles = append(handles, item.Handle)
	}
	var want []string
	for _, d := range approved {
		want = append(want, d.Handle.Handle)
	}
	slices.Sort(handles)
	slices.Sort(want)
	equal(t, "approved handles", slices.Equal(handles, want), true)
	equal(t, "approval evidence", len(byKind["approve_landed"][0].EventIDs), 3)
	equal(t, "finding acted", len(byKind["finding_acted"]), 1)
	equal(t, "finding dismissed", len(byKind["finding_dismissed"]), 1)
	equal(t, "duplicate goal revisions collapse", len(byKind["goal_acceptance"]), 1)
	equal(t, "goal text kept", byKind["goal_acceptance"][0].Items[0].Text, goal)
}

// Deliveries that landed join the human decisions in one newest-first feed, and every line says how many items it covers.
func TestTeamDecisionsIncludeLandedWithTotals(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	for range 3 {
		d := f.deliver(f.create())
		unwrap(f.svc.RecordVerdict(ctx, owner, verdict(d, "approve-"+string(d.ID), domain.DecisionApprove)))(t)
		f.clock.at = f.clock.at.Add(time.Minute)
	}
	team := unwrap(f.svc.TeamView(ctx, TeamFilter{}))(t)
	var landed *domain.TeamDecision
	for i, d := range team.Decisions.Items {
		equal(t, "total matches items", d.Total, len(d.Items))
		if d.Kind == "approve_landed" {
			landed = &team.Decisions.Items[i]
		}
		if i > 0 && d.At.After(team.Decisions.Items[i-1].At) {
			t.Errorf("decision %d is newer than the one before it", i)
		}
	}
	if landed == nil {
		t.Fatalf("no approved-and-landed decision in %+v", team.Decisions.Items)
	}
	equal(t, "landed items", landed.Total, 3)
}
