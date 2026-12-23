package kernel

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

var supervisor = domain.Principal{ID: "supervisor", Kind: domain.PrincipalL3}

type l2Fixture struct {
	l3HoldFixture
	t *testing.T
	d domain.Dossier
}

func newL2Fixture(t *testing.T) *l2Fixture {
	f := &l2Fixture{l3HoldFixture: newL3HoldFixture(t), t: t}
	unwrap(f.svc.IssueToken(f.ctx, owner, IssueTokenRequest{
		Owner: owner.ID, Principal: supervisor, TokenHash: domain.SHA256Hex([]byte("supervisor-tok")),
	}))(t)
	f.d = f.createDossier(t)
	return f
}

func (f *l2Fixture) item() domain.Dossier {
	f.t.Helper()
	return unwrap(f.svc.Dossier(f.ctx, f.d.ID))(f.t)
}

func (f *l2Fixture) lease() domain.Run {
	f.t.Helper()
	check(f.t, f.svc.Sweep(f.ctx))
	pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(f.t)
	equal(f.t, "leased", pull.Leased, true)
	return *pull.Run
}

func (f *l2Fixture) run(id domain.ID) (run domain.Run) {
	f.t.Helper()
	f.write(f.t, func(c command) (err error) { run, err = c.tx.Run(c.ctx, id); return err })
	return run
}

func (f *l2Fixture) objective() (id domain.ID) {
	f.t.Helper()
	f.write(f.t, func(c command) error {
		kr, err := c.tx.KeyResult(c.ctx, f.d.KRID)
		id = kr.ObjectiveID
		return err
	})
	return id
}

func (f *l2Fixture) event(cause domain.WakeCause) {
	f.t.Helper()
	f.write(f.t, func(c command) error {
		d, err := c.tx.Dossier(c.ctx, f.d.ID)
		if err != nil {
			return err
		}
		return c.noteWakeTrigger(d, cause, "bob's check failed")
	})
}

// decide wakes L2 for an event and submits its decision.
func (f *l2Fixture) decide(dec domain.CoordinatorDecision) (domain.Run, ApplyCoordinatorDecisionResult) {
	f.t.Helper()
	f.event(domain.WakeCoordination)
	clock := f.svc.(*service).clock.(*manualClock)
	clock.at = clock.at.Add(coord.CoalesceWindow)
	unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(f.t)
	run := f.lease()
	equal(f.t, "role", run.Role, domain.RunCoordinator)
	dec.DossierID, dec.BaseRev = f.d.ID, f.item().Rev
	res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Decision: dec}))(f.t)
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(f.t)
	return run, res
}

// refused checks that nothing but the transfer to the supervisor followed from a decision.
func (f *l2Fixture) refused(dec domain.CoordinatorDecision, why string) {
	f.t.Helper()
	_, res := f.decide(dec)
	if !strings.Contains(res.Refused, why) || res.Refused == "" {
		f.t.Fatalf("%s refused with %q, want %q", dec.Decision, res.Refused, why)
	}
	if len(f.item().DependsOn) == 0 { // an order shows first
		equal(f.t, "goes to the supervisor", f.item().WaitingOn, domain.WaitL3)
	}
	if q := openAskFor(f.t, f.svc, f.ctx, f.d.ID).Question; !strings.Contains(q, "L0 refused "+string(dec.Decision)) || !strings.Contains(q, dec.Brief) {
		f.t.Fatalf("question lacks the refusal or the analysis: %q", q)
	}
}

func (f *l2Fixture) addPool(runtime, model string) {
	f.t.Helper()
	unwrap(f.svc.SyncNodeDeclaration(f.ctx, f.nodeActor, SyncNodeDeclarationRequest{NodeID: f.node.ID, Runtimes: []string{"test", "other", "third"}, Repos: []domain.ID{}}))(f.t)
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{NodeID: f.node.ID, PoolID: domain.ID("pool-" + runtime), Runtime: runtime, OK: true, Models: []string{model}}))(f.t)
}

func (f *l2Fixture) steer(actor domain.Principal, scope domain.SteerScope, payload domain.SteerPayload) {
	f.t.Helper()
	rev := f.item().Rev
	unwrap(f.svc.ApplySteer(f.ctx, actor, steer.Request{DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: scope, Payload: payload}))(f.t)
}

func TestL2ActsOnAWorker(t *testing.T) {
	for _, action := range []domain.CoordinatorAction{domain.CoordSay, domain.CoordRestart} {
		t.Run(string(action), func(t *testing.T) {
			f := newL2Fixture(t)
			worker := f.lease()
			run, res := f.decide(domain.CoordinatorDecision{Decision: action, Brief: "Bob's test needs the new flag"})
			equal(t, "refused", res.Refused, "")
			d := f.item()
			equal(t, "waits", d.WaitingOn, domain.WaitNone)
			equal(t, "no attempt is counted", len(d.Attempts), 0)
			old := f.run(worker.ID)
			equal(t, "the worker ended", old.EndedAt != nil, action == domain.CoordRestart)
			if action == domain.CoordRestart {
				equal(t, "a new worker", f.lease().Role, domain.RunWorker)
			}
			view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
			last := view.Actions[len(view.Actions)-1]
			equal(t, "visible", last, domain.ItemAction{At: last.At, By: domain.Principal{ID: run.ID, Kind: domain.PrincipalRun},
				Did: string(action), Cause: string(domain.WakeCoordination), Reason: "Bob's test needs the new flag"})
			if action == domain.CoordSay {
				equal(t, "messages", len(view.LiveMessages), 1)
				equal(t, "text", *view.LiveMessages[0].Payload.Note, "Bob's test needs the new flag")
				equal(t, "written by", view.LiveMessages[0].Author.Kind, domain.PrincipalRun)
			}
		})
	}
}

func TestL2Routes(t *testing.T) {
	f := newL2Fixture(t)
	f.addPool("other", "other-model")
	f.addPool("third", "third-model")
	f.steer(supervisor, domain.SteerGoalAcceptance, domain.SteerPayload{RequiredCapabilities: &[]string{"not:third"}})
	worker := f.lease()
	target := "other"
	if worker.Runtime == target {
		target = "test"
	}
	route := func(runtime string) domain.CoordinatorDecision {
		return domain.CoordinatorDecision{Decision: domain.CoordRoute, Runtime: runtime, Brief: "alice's runtime fails"}
	}
	_, res := f.decide(route(target))
	equal(t, "refused", res.Refused, "")
	equal(t, "route", strings.Join(f.item().RequiredCapabilities, ","), "not:third,"+target)
	equal(t, "the worker ended", f.run(worker.ID).EndedAt != nil, true)
	equal(t, "the next worker runs there", f.lease().Runtime, target)

	// L2 may take back its own choice, but not an exclusion of the supervisor.
	_, res = f.decide(route(worker.Runtime))
	equal(t, "refused", res.Refused, "")
	equal(t, "route", strings.Join(f.item().RequiredCapabilities, ","), "not:third,"+worker.Runtime)
}

func TestL2OrdersAndLimitsInItsKeyResult(t *testing.T) {
	f := newL2Fixture(t)
	sibling := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{KRID: f.d.KRID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "bob's part"}}))(t)
	_, res := f.decide(domain.CoordinatorDecision{Decision: domain.CoordOrder, After: []domain.ID{sibling.ID}, Brief: "same files"})
	equal(t, "refused", res.Refused, "")
	equal(t, "order", domain.JoinIDs(f.item().DependsOn), string(sibling.ID))

	f = newL2Fixture(t)
	_, res = f.decide(domain.CoordinatorDecision{Decision: domain.CoordLimit, Limit: new(1), Brief: "the tests collide"})
	equal(t, "refused", res.Refused, "")
	f.write(t, func(c command) error {
		limits, err := c.tx.RunLimits(c.ctx)
		equal(t, "limits", len(limits), 1)
		equal(t, "scope", limits[0].Scope, f.d.KRID)
		return err
	})
}

func TestL0RefusesL2(t *testing.T) {
	alice := owner
	foreign := func(f *l2Fixture) domain.ID { return f.createDossier(f.t).ID }
	for _, tc := range []struct {
		name string
		set  func(f *l2Fixture) domain.CoordinatorDecision
		why  string
	}{
		{"no reason", func(*l2Fixture) domain.CoordinatorDecision {
			return domain.CoordinatorDecision{Decision: domain.CoordRestart}
		}, "no reason"},
		{"no worker", func(*l2Fixture) domain.CoordinatorDecision {
			return domain.CoordinatorDecision{Decision: domain.CoordSay, Brief: "b"}
		}, "no worker"},
		{"another key result", func(f *l2Fixture) domain.CoordinatorDecision {
			return domain.CoordinatorDecision{Decision: domain.CoordOrder, After: []domain.ID{foreign(f)}, Brief: "b"}
		}, ErrForbidden.Error()},
		{"pinned order", func(f *l2Fixture) domain.CoordinatorDecision {
			sibling := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{KRID: f.d.KRID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "bob's part"}}))(f.t)
			unwrap(f.svc.SetDependencies(f.ctx, supervisor, f.d.ID, f.item().Rev, domain.Order{After: []domain.ID{sibling.ID}, Setting: domain.Setting{Pin: true}}))(f.t)
			return domain.CoordinatorDecision{Decision: domain.CoordOrder, Brief: "b"}
		}, "it stays"},
		{"limit of a person", func(f *l2Fixture) domain.CoordinatorDecision {
			check(f.t, f.svc.SetRunLimit(f.ctx, alice, f.d.KRID, new(3), domain.Setting{}))
			return domain.CoordinatorDecision{Decision: domain.CoordLimit, Limit: new(9), Brief: "b"}
		}, "for the present goal"},
		{"route of a person", func(f *l2Fixture) domain.CoordinatorDecision {
			f.addPool("other", "other-model")
			f.steer(alice, domain.SteerGoalAcceptance, domain.SteerPayload{RequiredCapabilities: &[]string{"test"}})
			return domain.CoordinatorDecision{Decision: domain.CoordRoute, Runtime: "other", Brief: "b"}
		}, "for the present goal"},
		{"runtime the supervisor excluded", func(f *l2Fixture) domain.CoordinatorDecision {
			f.addPool("other", "other-model")
			f.steer(supervisor, domain.SteerGoalAcceptance, domain.SteerPayload{RequiredCapabilities: &[]string{"not:other"}})
			return domain.CoordinatorDecision{Decision: domain.CoordRoute, Runtime: "other", Brief: "b"}
		}, "contradict"},
		{"runtime outside the route of the supervisor", func(f *l2Fixture) domain.CoordinatorDecision {
			f.addPool("other", "other-model")
			f.steer(supervisor, domain.SteerGoalAcceptance, domain.SteerPayload{RequiredCapabilities: &[]string{"test"}})
			return domain.CoordinatorDecision{Decision: domain.CoordRoute, Runtime: "other", Brief: "b"}
		}, "does not allow"},
		{"tier below the one set", func(f *l2Fixture) domain.CoordinatorDecision {
			strong := domain.RoutingTiers()[len(domain.RoutingTiers())-1]
			f.steer(supervisor, domain.SteerGoalAcceptance, domain.SteerPayload{MinModelTier: &strong})
			return domain.CoordinatorDecision{Decision: domain.CoordRoute, Tier: domain.RoutingTiers()[0], Brief: "b"}
		}, "is not allowed"},
		{"unknown runtime", func(*l2Fixture) domain.CoordinatorDecision {
			return domain.CoordinatorDecision{Decision: domain.CoordRoute, Runtime: "paid", Brief: "b"}
		}, "not a runtime with a pool"},
		{"check of an item that did not merge", func(*l2Fixture) domain.CoordinatorDecision {
			return domain.CoordinatorDecision{Decision: domain.CoordCloseCheck, CheckID: "check", Commit: "abc", Brief: "b"}
		}, "merged delivery"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newL2Fixture(t)
			dec := tc.set(f)
			before := f.item()
			f.refused(dec, tc.why)
			after := f.item()
			equal(t, "goal", after.Intent.Rev, before.Intent.Rev)
			equal(t, "order", domain.JoinIDs(after.DependsOn), domain.JoinIDs(before.DependsOn))
			equal(t, "route", strings.Join(after.RequiredCapabilities, ","), strings.Join(before.RequiredCapabilities, ","))
		})
	}
}

// A coordinator run has no way to a goal, an item, or the switch of L2.
func TestL2ChangesNoGoal(t *testing.T) {
	f := newL2Fixture(t)
	run := domain.Principal{ID: "coordinator", Kind: domain.PrincipalRun}
	rev := f.item().Rev
	_, goal := f.svc.ApplySteer(f.ctx, run, steer.Request{DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating,
		Scope: domain.SteerGoalAcceptance, Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "bob's goal"}}})
	_, item := f.svc.CreateDossier(f.ctx, run, domain.DossierDraft{KRID: f.d.KRID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "new direction"}})
	for name, err := range map[string]error{"goal": goal, "item": item, "switch": f.svc.SwitchL2(f.ctx, run, f.d.ID, true, domain.Setting{})} {
		if err == nil {
			t.Errorf("a coordinator run changed a %s", name)
		}
	}
	equal(t, "unchanged", f.item().Rev, rev)
}

func TestL2LeavesAChangedDecisionAlone(t *testing.T) {
	approach := "alice's way"
	rework := domain.CoordinatorDecision{Decision: domain.CoordPatch, Brief: "bob's way"}
	limit := domain.CoordinatorDecision{Decision: domain.CoordLimit, Limit: new(1), Brief: "bob's limit"}
	for _, tc := range []struct {
		dec    domain.CoordinatorDecision
		change func(f *l2Fixture)
	}{
		{rework, func(f *l2Fixture) {
			f.steer(supervisor, domain.SteerApproach, domain.SteerPayload{Approach: &approach})
		}},
		{limit, func(f *l2Fixture) {
			check(f.t, f.svc.SetRunLimit(f.ctx, supervisor, f.d.KRID, new(4), domain.Setting{}))
		}},
	} {
		t.Run(string(tc.dec.Decision), func(t *testing.T) {
			f := newL2Fixture(t)
			_, res := f.decide(tc.dec)
			equal(t, "refused", res.Refused, "")
			tc.change(f)
			f.refused(tc.dec, "for the present goal")

			// A new goal opens the point again.
			clock := f.svc.(*service).clock.(*manualClock)
			clock.at = clock.at.Add(time.Hour)
			unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(t)
			f.steer(supervisor, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "alice's new goal"}})
			_, res = f.decide(tc.dec)
			equal(t, "refused for the new goal", res.Refused, "")
		})
	}
}

func TestSwitchL2(t *testing.T) {
	for _, scopeOf := range []func(*l2Fixture) domain.ID{
		(*l2Fixture).objective,
		func(f *l2Fixture) domain.ID { return f.d.KRID },
		func(f *l2Fixture) domain.ID { return f.d.ID },
	} {
		f := newL2Fixture(t)
		scope := scopeOf(f)
		f.event(domain.WakeCoordination)
		equal(t, "on by default", f.item().WaitingOn, domain.WaitL2)

		check(t, f.svc.SwitchL2(f.ctx, owner, scope, false, domain.Setting{Reason: "alice steers"}))
		equal(t, "a waiting event moves on", f.item().WaitingOn, domain.WaitL3)
		ask := openAskFor(t, f.svc, f.ctx, f.d.ID)
		equal(t, "the supervisor hears why", strings.Contains(ask.Question, l2OffHeadline), true)
		f.event(domain.WakeReviewBlock)
		equal(t, "no wake while off", f.item().WaitingOn, domain.WaitL3)

		if err := f.svc.SwitchL2(f.ctx, supervisor, scope, true, domain.Setting{}); err == nil {
			t.Fatal("a supervisor changed what a person set")
		}
		if scope != f.d.ID {
			if err := f.svc.SwitchL2(f.ctx, owner, f.d.ID, true, domain.Setting{}); err == nil {
				t.Fatal("an item was switched on under an objective or key result that is off")
			}
		}
		check(t, f.svc.SwitchL2(f.ctx, owner, scope, true, domain.Setting{}))
		unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)
		f.event(domain.WakeReviewBlock)
		equal(t, "on again", f.item().WaitingOn, domain.WaitL2)
	}
}

// L2 names the repair, L0 runs the check on the present main, and only its pass closes the question.
func TestL2ClosesACheckThatPassesAgain(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name            string
		granted, passes bool
	}{{"passes", true, true}, {"fails again", true, false}, {"no grant", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			ff, d, commit := postMergeFixture(t)
			ctx := t.Context()
			ff.svc = New(ff.db, ff.clock, ff.ids, Config{
				Broker: broker.New(ff.ids), Dispatch: ff.dispatch, Coord: coord.New(ff.ids), Inbox: inbox.New(ff.ids),
			}, testSteer{ids: ff.ids}, nil)
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
				PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
			}))(t)
			if tc.granted {
				put(&ff.db.tx.grants, "grant", domain.AuthorizationGrant{
					ID: "grant", HumanID: owner.ID, GranteeID: "supervisor", Scope: "acceptance",
					CreatedAt: ff.clock.at,
				})
			}
			report := func(name string, result domain.VerificationResult) {
				t.Helper()
				lease := ff.leasePublishedVerifier(oid)
				rec := publishedProbeReceipt(lease, commit, artifact(domain.ArtifactLog, name), result)
				rec.Probes[0].TestedCommit = strings.Repeat("c", 40)
				unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, rec))(t)
			}
			report("first", domain.VerificationFail)
			report("second", domain.VerificationFail)
			ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
			unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
			check(t, ff.svc.Sweep(ctx))
			run := pullReviewFixtureRole(t, ff, domain.RunCoordinator).Run
			res := unwrap(ff.svc.ApplyCoordinatorDecision(ctx, ff.nodeAct, ApplyCoordinatorDecisionRequest{
				RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Decision: domain.CoordinatorDecision{
					DossierID: d.ID, BaseRev: ff.dossier(d.ID).Rev, Decision: domain.CoordCloseCheck,
					CheckID: "probe-1", Commit: strings.Repeat("b", 40), Brief: "bob repaired it",
				}}))(t)
			unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
			questions := func() []domain.Ask {
				return slices.DeleteFunc(unwrap(ff.db.tx.Asks(ctx, &d.ID))(t), func(a domain.Ask) bool { return a.State != domain.AskOpen })
			}
			closed := func() (rows []domain.AuditRow) {
				for _, row := range unwrap(ff.svc.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventL2Decision}}))(t) {
					if row.Detail.ReasonCode == checkClosed {
						rows = append(rows, row)
					}
				}
				return rows
			}
			equal(t, "refused", res.Refused != "", !tc.granted)
			equal(t, "a commit alone closes nothing", len(closed()), 0)
			if !tc.granted {
				equal(t, "asked", len(questions()), 1)
				equal(t, "with the analysis", strings.Contains(questions()[0].Question, "bob repaired it"), true)
				return
			}
			equal(t, "no question while the check runs", len(questions()), 0)
			if !tc.passes {
				report("third", domain.VerificationFail)
				check(t, ff.svc.Sweep(ctx))
				equal(t, "asked", len(questions()), 1)
				equal(t, "closed", len(closed()), 0)
				return
			}
			report("third", domain.VerificationPass)
			rows := closed()
			equal(t, "closed", len(rows), 1)
			equal(t, "by L2", rows[0].Actor.ID, run.ID)
			equal(t, "under the grant", slices.Contains(rows[0].Detail.RelatedIDs, "grant"), true)
			equal(t, "evidence", auditTestedCommit(rows[0]), strings.Repeat("c", 40))
			equal(t, "questions", len(questions()), 0)
			equal(t, "state", ff.dossier(d.ID).State, domain.DossierConfirmed)
		})
	}
}
