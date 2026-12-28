package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// The record, the scheduler, Now, the item view and the status line give one answer.
func TestEveryPlaceNamesTheSameWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		want  domain.WaitingOn
		token string
		// recorded: a decision holds the item, so the sweep never asks for a run.
		recorded bool
		hold     func(t *testing.T, ff *fleetFixture, d, other domain.Dossier) domain.ID
	}{
		{name: "a person", want: domain.WaitHuman, token: string(askRequest(domain.Dossier{}).Kind), hold: func(t *testing.T, ff *fleetFixture, d, _ domain.Dossier) domain.ID {
			return unwrap(ff.svc.OpenAsk(t.Context(), owner, askRequest(d)))(t).ID
		}},
		{name: "another item, by an order", want: domain.WaitDeps, token: string(domain.DossierOpen), hold: func(t *testing.T, ff *fleetFixture, d, other domain.Dossier) domain.ID {
			unwrap(ff.svc.SetDependencies(t.Context(), owner, d.ID, d.Rev, domain.Order{After: []domain.ID{other.ID}, Setting: domain.Setting{Reason: "shared files"}}))(t)
			return other.ID
		}},
		{name: "the supervisor", want: domain.WaitL3, token: string(domain.CoordEscalateIntent), recorded: true, hold: func(t *testing.T, ff *fleetFixture, d, _ domain.Dossier) domain.ID {
			ff.coordinator(t)(domain.CoordinatorDecision{DossierID: d.ID, Decision: domain.CoordEscalateIntent, BaseRev: d.Rev,
				FailureClass: domain.FailureIntentUnclear, Hypothesis: "unclear"})
			return ""
		}},
		{name: "after the last try", want: domain.WaitL3, token: "rework_cap", recorded: true, hold: func(t *testing.T, ff *fleetFixture, d, _ domain.Dossier) domain.ID {
			deliver, reject, _ := ff.reworkRounds(t, d)
			deliver()
			reject()
			deliver()
			reject()
			deliver()
			ctx := t.Context()
			delivered := ff.dossier(d.ID)
			unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (bool, error) {
				return c.tryEnqueue(delivered, domain.RunVerifier, nil, domain.RunFromScheduled, nil)
			}))(t)
			probe := pullReviewFixtureRole(t, ff, domain.RunVerifier)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
				RunID: probe.Run.ID, LeaseEpoch: probe.Run.LeaseEpoch,
				Outcome: domain.RunFailed, ErrorClass: "failure",
			}))(t)
			equal(t, "failed verifier leaves a delivered item", ff.dossier(d.ID).State, domain.DossierDelivered)
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx, svc := t.Context(), ff.svc.(*service)
			if tc.want == domain.WaitL3 {
				routeTestSupervisor(t, ff.fixture, domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}, owner.ID)
			}
			d := ff.create()
			other := ff.create()
			ref := tc.hold(t, ff, ff.dossier(d.ID), other)
			svc.cfg.Dispatch = dispatch.New(ff.ids)
			check(t, svc.Sweep(ctx))

			w := unwrap(write(ctx, svc, l0, func(c command) (workFacts, error) { return c.currentWaits() }))(t)
			waits := make(map[domain.ID]domain.DossierWait)
			for _, wait := range w.waits {
				waits[wait.DossierID] = wait
			}
			equal(t, "detectors", waits[d.ID].WaitingOn, tc.want)
			equal(t, "for whom", waits[d.ID].For != "", tc.want != domain.WaitDeps)
			equal(t, "record", ff.dossier(d.ID).WaitingOn, tc.want)
			got := map[string]*domain.DossierWait{"item": unwrap(svc.DossierView(ctx, d.ID))(t).Wait}
			now := unwrap(svc.Now(ctx, owner.ID))(t)
			for _, w := range *now.Waiting.Value {
				if w.DossierID == d.ID {
					got["now"] = &w
				}
			}
			for _, line := range now.Status {
				if line.DossierID == d.ID {
					equal(t, "status line", line.WaitingOn, tc.want)
				}
			}
			for _, view := range []string{"item", "now"} {
				w := got[view]
				if w == nil || w.WaitingOn != tc.want || w.Detail == nil || w.Detail.Token != tc.token || w.Detail.Ref != ref || w.Since.IsZero() {
					t.Fatalf("%s wait = %+v", view, w)
				}
			}
			if tc.recorded && ff.dossier(d.ID).State != domain.DossierDelivered {
				w := unwrap(write(ctx, svc, l0, func(c command) (domain.DossierWait, error) {
					d, err := c.tx.Dossier(ctx, d.ID)
					if err != nil {
						return domain.DossierWait{}, err
					}
					return dispatch.WorkerHold(ctx, c.tx, d)
				}))(t)
				if w.WaitingOn != tc.want || w.Detail == nil || w.Detail.Token != tc.token || !w.Since.Equal(got["item"].Since) {
					t.Fatalf("scheduler's wait = %+v, item = %+v", w, got["item"])
				}
			} else {
				role := domain.RunWorker
				if ff.dossier(d.ID).State == domain.DossierDelivered {
					role = domain.RunVerifier
				}
				res := unwrap(write(ctx, svc, l0, func(c command) (dispatch.EnqueueResult, error) {
					return svc.cfg.Dispatch.Enqueue(ctx, c.tx, dispatch.EnqueueRequest{DossierID: d.ID, Role: role, Now: c.at})
				}))(t)
				equal(t, "scheduler", res.WaitReason, tc.want)
				equal(t, "scheduler's reason", res.Cause, tc.token)
			}
			if runs := unwrap(ff.db.tx.Runs(ctx, &d.ID))(t); slices.ContainsFunc(runs, func(r domain.Run) bool { return r.Role == domain.RunWorker && r.EndedAt == nil }) {
				t.Fatalf("a held item has a worker: %+v", runs)
			}
		})
	}
}

// An order that names another item starts a wait of its own, although the record says deps throughout.
func TestReplacedOrderStartsItsOwnWait(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	first, second, d := ff.create(), ff.create(), ff.create()
	order := func(ids ...domain.ID) domain.DossierWait {
		t.Helper()
		ff.clock.at = ff.clock.at.Add(time.Hour)
		unwrap(ff.svc.SetDependencies(ctx, owner, d.ID, ff.dossier(d.ID).Rev, domain.Order{After: ids, Setting: domain.Setting{Reason: "shared files"}}))(t)
		return *unwrap(ff.svc.DossierView(ctx, d.ID))(t).Wait
	}
	began := order(first.ID)
	equal(t, "began with the order", began.Since, ff.clock.at)
	again := order(first.ID, second.ID)
	if again.Detail.Ref == first.ID {
		equal(t, "the same blocker keeps its time", again.Since, began.Since)
	}
	replaced := order(second.ID)
	equal(t, "blocker", replaced.Detail.Ref, second.ID)
	equal(t, "since the blocker was ordered", replaced.Since, ff.clock.at.Add(-time.Hour))
}

// A question that replaces another one starts a wait of its own too, and names its addressee.
func TestWaitBeginsWithItsQuestion(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := domain.Dossier{ID: "item", Owner: "alice", State: domain.DossierOpen, WaitingOn: domain.WaitHuman}
	ask := domain.Ask{ID: "ask", DossierIDs: []domain.ID{d.ID}, Addressee: "bob", State: domain.AskOpen, OpenedAt: at.Add(time.Hour)}
	w := d.Wait(domain.WaitFacts{Asks: []domain.Ask{ask}, Since: at})
	equal(t, "since", w.Since, ask.OpenedAt)
	equal(t, "for", w.For, "bob")
}
