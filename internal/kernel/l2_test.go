package kernel

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

var supervisor = domain.Principal{ID: owner.ID, Kind: domain.PrincipalL3}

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

// A goal revision voids what L2 was woken for: its answer to a rejection of the old goal neither
// uses up a rework of the new one nor tells its worker what to do.
func TestNewGoalVoidsWakesAboutOldWork(t *testing.T) {
	for name, tc := range map[string]struct {
		cause  domain.WakeCause
		queued bool // the coordinator run is queued before the goal changes
		moved  bool // the item then leaves its key result, which closes
		wakes  bool
	}{
		"pending rejection":     {domain.WakeReviewBlock, false, false, false},
		"queued rejection":      {domain.WakeReviewBlock, true, false, false},
		"stranded rejection":    {domain.WakeReviewBlock, true, true, false},
		"pending failed check":  {domain.WakeAcceptanceFailure, false, false, false},
		"pending stopped run":   {domain.WakeWorkerStopped, false, false, false},
		"pending regression":    {domain.WakePostMergeFailure, false, false, false},
		"pending order request": {domain.WakeCoordination, false, false, true},
		"queued order request":  {domain.WakeCoordination, true, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newL2Fixture(t)
			closeWindow := func() {
				clock := f.svc.(*service).clock.(*manualClock)
				clock.at = clock.at.Add(coord.CoalesceWindow)
				unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(t)
				check(t, f.svc.Sweep(f.ctx))
			}
			f.event(tc.cause)
			if tc.queued {
				closeWindow()
			}
			base := f.item().Rev
			f.steer(supervisor, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "alice's new goal"}})
			if !tc.wakes {
				base = f.item().Rev // the answer to a voided wake is refused also on the present revision
			}
			if tc.moved {
				former := f.objective()
				o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Second", 5))(t)
				kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Second result"))(t)
				unwrap(f.svc.MoveDossier(f.ctx, owner, f.d.ID, f.item().Rev, kr.ID))(t)
				check(t, f.svc.SetObjectiveClosed(f.ctx, owner, former, true))
				closeWindow() // cancels the run; a wake it put back would be due after the next window
			}
			closeWindow()
			run := f.lease()
			answers := tc.queued && !tc.moved
			equal(t, "L2 is leased", run.Role == domain.RunCoordinator, tc.wakes || answers)
			if answers {
				res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
					Decision: domain.CoordinatorDecision{DossierID: f.d.ID, BaseRev: base, Decision: domain.CoordPatch, Brief: "bob's old way"}}))(t)
				equal(t, "applied", res.Applied, false)
				unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
				closeWindow()
				run = f.lease()
			}
			if tc.wakes {
				equal(t, "L2 still answers", run.Role, domain.RunCoordinator)
				return
			}
			equal(t, "role", run.Role, domain.RunWorker)
			equal(t, "goal of the worker", run.IntentRev, f.item().Intent.Rev)
			equal(t, "reworks used", domain.ReworkAttempts(f.item()), 0)
			equal(t, "approach", f.item().Approach, "")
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
				Dispatch: ff.dispatch, Audit: testutil.QuietAudit{Engine: audit.New(ff.ids)},
			}, testSteer{ids: ff.ids}, nil)
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
				PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
			}))(t)
			if tc.granted {
				put(&ff.db.tx.grants, "grant", domain.AuthorizationGrant{
					ID: "grant", HumanID: owner.ID, GranteeID: owner.ID, Scope: "acceptance",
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

func (f *l2Fixture) addRepo() domain.ID {
	f.t.Helper()
	repo := domain.Repository{
		ID: "repo-1", Rev: 1, Root: "/alice/repo-1", RegisteredAt: f.clockNow(),
	}
	f.write(f.t, func(c command) error {
		ev := c.event(domain.EventRepoRegistered, domain.EntityRepository, repo.ID, nil)
		return c.tx.InsertRepository(c.ctx, repo, ev)
	})
	unwrap(f.svc.SyncNodeDeclaration(f.ctx, f.nodeActor, SyncNodeDeclarationRequest{NodeID: f.node.ID, Runtimes: []string{"test"}, Repos: []domain.ID{repo.ID}}))(f.t)
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
		NodeID: f.node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"test-model"}, AllowedRepos: []domain.ID{repo.ID},
	}))(f.t)
	return repo.ID
}

func (f *l2Fixture) clockNow() time.Time {
	return f.svc.(*service).clock.(*manualClock).at
}

func (f *l2Fixture) outboxCursor() int64 {
	f.t.Helper()
	rows := unwrap(f.svc.Outbox(f.ctx, 0, 10000))(f.t)
	if len(rows) == 0 {
		return 0
	}
	return rows[len(rows)-1].Cursor
}

// waitInboxCheck is what a wait returns once the news up to now is gathered.
func (f *l2Fixture) waitInboxCheck(who domain.ID, cursor int64) domain.WaitInboxResult {
	f.t.Helper()
	clock := f.svc.(*service).clock.(*manualClock)
	defer func(at time.Time) { clock.at = at }(clock.at)
	clock.at = clock.at.Add(gatherWindow)
	return waitCheckNow(f.t, f.svc, who, cursor)
}

func (f *l2Fixture) advanceAndLeaseCoord() domain.Run {
	f.t.Helper()
	clock := f.svc.(*service).clock.(*manualClock)
	clock.at = clock.at.Add(coord.CoalesceWindow)
	unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(f.t)
	run := f.lease()
	equal(f.t, "role", run.Role, domain.RunCoordinator)
	return run
}

func TestUpstreamChangedWakesL2AndSupervisor(t *testing.T) {
	f := newL2Fixture(t)
	alice := owner
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	unwrap(f.svc.RetitleDossier(f.ctx, alice, f.d.ID, "Auth API"))(t)

	dep := func(who domain.Principal, title string, on ...domain.ID) domain.Dossier {
		return unwrap(f.svc.CreateDossier(f.ctx, who, domain.DossierDraft{
			KRID: f.d.KRID, Owner: who.ID, Intent: domain.IntentDraft{Title: title, Goal: title}, DependsOn: on,
		}))(t)
	}
	repoID := f.addRepo()
	startDep := func(who domain.Principal, title string, on ...domain.ID) (domain.Dossier, domain.Run) {
		d := unwrap(f.svc.CreateDossier(f.ctx, who, domain.DossierDraft{
			KRID: f.d.KRID, Owner: who.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			Intent: domain.IntentDraft{Title: title, Goal: title}, DependsOn: on,
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, who, d.ID, d.Rev, domain.Order{After: on, AtMerge: true}))(t)
		return d, f.lease()
	}
	uWorker := f.lease()
	equal(t, "uWorker dossier", *uWorker.DossierID, f.d.ID)
	d1, d1Worker := startDep(alice, "Login Flow", f.d.ID)
	equal(t, "d1Worker dossier", *d1Worker.DossierID, d1.ID)
	d2, _ := startDep(alice, "Session Cache", f.d.ID)
	d3 := dep(bob, "Billing", f.d.ID)
	f.write(t, func(c command) error {
		cur, err := c.tx.Dossier(c.ctx, d3.ID)
		if err != nil {
			return err
		}
		_, err = c.setState(cur, domain.DossierRunning, "started")
		return err
	})
	unstarted := dep(alice, "Waiting Dep", f.d.ID)
	closed := dep(alice, "Old Auth", f.d.ID)
	indirect := dep(alice, "Profile", d1.ID)
	closedRev := closed.Rev
	unwrap(f.svc.ApplySteer(f.ctx, alice, steer.Request{DossierID: closed.ID, BaseRev: &closedRev, Kind: domain.SteerStateMutating, Scope: domain.SteerCancel}))(t)

	// Trigger several changes on Auth API (f.d): new_goal, new_decision (qualify), plus new_date, held (activity only).
	rev := f.item().Rev
	unwrap(f.svc.ApplySteer(f.ctx, alice, steer.Request{
		DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Auth API", Goal: "New auth goal"}},
	}))(t)
	decNote := "Use signed cookies"
	unwrap(f.svc.ApplySteer(f.ctx, alice, steer.Request{
		DossierID: f.d.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
		Payload: domain.SteerPayload{Note: &decNote, Decision: true},
	}))(t)
	unwrap(f.svc.RetitleDossier(f.ctx, alice, f.d.ID, "", domain.GoalFields{DueOn: ptr("2030-05-01"), Reason: "new date"}))(t)
	f.steer(alice, domain.SteerPark, domain.SteerPayload{Park: &domain.ParkReason{Text: "paused upstream"}})

	// Dependent work is not stopped and its worker is still running.
	equal(t, "d1 waiting", unwrap(f.svc.Dossier(f.ctx, d1.ID))(t).WaitingOn, domain.WaitNone)
	equal(t, "d1 worker alive", f.run(d1Worker.ID).EndedAt == nil, true)

	// Unstarted, closed, and indirect dependents receive no triggers; each started dependent gets one coalesced trigger.
	f.write(t, func(c command) error {
		triggers, err := c.tx.WakeTriggers(c.ctx, "", false)
		if err != nil {
			return err
		}
		for _, tr := range triggers {
			if tr.DossierID == unstarted.ID || tr.DossierID == closed.ID || tr.DossierID == indirect.ID {
				t.Fatalf("unexpected trigger on %s: %+v", tr.DossierID, tr)
			}
		}
		equal(t, "one coalesced trigger per started dependent", len(triggers), 3)
		return nil
	})

	aliceCursor := f.outboxCursor()
	bobCursor := aliceCursor
	clock := f.svc.(*service).clock.(*manualClock)
	clock.at = clock.at.Add(coord.CoalesceWindow)
	unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(t)
	check(t, f.svc.Sweep(f.ctx))
	pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	equal(t, "leased", pull.Leased, true)
	coordRun := *pull.Run
	equal(t, "role", coordRun.Role, domain.RunCoordinator)
	for _, want := range []string{"new_goal", "new_decision"} {
		if !strings.Contains(pull.Brief, want) {
			t.Fatalf("coordinator brief %q missing %q", pull.Brief, want)
		}
	}
	if !strings.Contains(pull.Reference.Text, "Due: 2030-05-01") {
		t.Fatalf("coordinator reference %q missing Due: 2030-05-01", pull.Reference.Text)
	}

	// Submit decisions individually: escalate d1 and d2 for alice, no_action on d3 for bob.
	for _, dec := range []domain.CoordinatorDecision{
		{DossierID: d1.ID, BaseRev: unwrap(f.svc.Dossier(f.ctx, d1.ID))(t).Rev, Decision: domain.CoordEscalateIntent, Brief: "affects login"},
		{DossierID: d2.ID, BaseRev: unwrap(f.svc.Dossier(f.ctx, d2.ID))(t).Rev, Decision: domain.CoordEscalateIntent, Brief: "affects cache"},
		{DossierID: d3.ID, BaseRev: unwrap(f.svc.Dossier(f.ctx, d3.ID))(t).Rev, Decision: domain.CoordNoAction, Brief: "billing is independent"},
	} {
		res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{
			RunID: coordRun.ID, LeaseEpoch: coordRun.LeaseEpoch, Decision: dec,
		}))(t)
		equal(t, "refused", res.Refused, "")
	}
	// Before RecordReceipt, alice has not been woken yet (batching prevents partial wake).
	equal(t, "alice not woken mid-batch", f.waitInboxCheck(alice.ID, aliceCursor).Count, 0)

	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: coordRun.ID, LeaseEpoch: coordRun.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)

	// First cursor wake for alice contains both affected titles and qualifying changes (not held/new_date).
	wake := f.waitInboxCheck(alice.ID, aliceCursor)
	equal(t, "alice wake count", wake.Count, 1)
	equal(t, "alice alerts", len(wake.Alerts), 1)
	msg := wake.Alerts[0].Message
	for _, want := range []string{"Auth API", "new_goal", "new_decision", "Login Flow", "Session Cache"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("alice alert %q missing %q", msg, want)
		}
	}
	for _, unwanted := range []string{"held", "new_date"} {
		if strings.Contains(msg, unwanted) {
			t.Fatalf("alice alert %q should not include %q", msg, unwanted)
		}
	}
	// No second wake for alice (no wall-clock timeout).
	equal(t, "no second wake for alice", f.waitInboxCheck(alice.ID, wake.Cursor).Count, 0)
	// Bob is not woken because d3 was no_action.
	equal(t, "bob not woken", f.waitInboxCheck(bob.ID, bobCursor).Count, 0)
	// d1 worker is still running and d1 was not stopped.
	equal(t, "d1 worker still alive", f.run(d1Worker.ID).EndedAt == nil, true)
	equal(t, "d1 still running", unwrap(f.svc.Dossier(f.ctx, d1.ID))(t).State, domain.DossierRunning)
}

func TestOwnUpstreamChangeStaysWithItsSupervisor(t *testing.T) {
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	for _, l2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("l2 %t", l2), func(t *testing.T) {
			f := newL2Fixture(t)
			var dependents []domain.Dossier
			for _, who := range []domain.Principal{owner, bob} {
				d := unwrap(f.svc.CreateDossier(f.ctx, who, domain.DossierDraft{
					KRID: f.d.KRID, Owner: who.ID, DependsOn: []domain.ID{f.d.ID},
					Intent: domain.IntentDraft{Title: "Item of " + string(who.ID), Goal: "Dependent goal"},
				}))(t)
				f.write(t, func(c command) error {
					cur, err := c.tx.Dossier(c.ctx, d.ID)
					if err != nil {
						return err
					}
					_, err = c.setState(cur, domain.DossierRunning, "started")
					return err
				})
				dependents = append(dependents, unwrap(f.svc.Dossier(f.ctx, d.ID))(t))
			}
			if !l2 {
				check(t, f.svc.SwitchL2(f.ctx, owner, f.objective(), false, domain.Setting{Reason: "manual"}))
			}
			cursor := f.outboxCursor()
			f.steer(supervisor, domain.SteerCancel, domain.SteerPayload{})
			if l2 {
				run := f.advanceAndLeaseCoord()
				for _, d := range dependents { // L2 checks both
					res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{
						RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Decision: domain.CoordinatorDecision{
							DossierID: d.ID, BaseRev: unwrap(f.svc.Dossier(f.ctx, d.ID))(t).Rev, Decision: domain.CoordEscalateIntent, Brief: "affected"},
					}))(t)
					equal(t, "refused", res.Refused, "")
				}
				unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
			}
			own := f.waitInboxCheck(owner.ID, cursor)
			equal(t, "own change", len(own.Alerts), 0)
			equal(t, "own change wakes for the dependent", slices.ContainsFunc(own.Status, func(line domain.StatusLine) bool {
				return line.DossierID == dependents[0].ID
			}), false)
			equal(t, "change of another", len(f.waitInboxCheck(bob.ID, cursor).Alerts), 1)
		})
	}
}

func TestUpstreamChangedRefusesInterruptingActions(t *testing.T) {
	for _, action := range []domain.CoordinatorAction{domain.CoordStop, domain.CoordPatch, domain.CoordRedesign} {
		t.Run(string(action), func(t *testing.T) {
			f := newL2Fixture(t)
			unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "Upstream Item"))(t)
			repoID := f.addRepo()
			dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
				KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
				Intent: domain.IntentDraft{Title: "Dependent Item", Goal: "Dependent goal"}, DependsOn: []domain.ID{f.d.ID},
			}))(t)
			unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
			_ = f.lease() // uWorker on f.d
			depWorker := f.lease()
			equal(t, "depWorker dossier", *depWorker.DossierID, dep.ID)

			cursor := f.outboxCursor()
			rev := f.item().Rev
			unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
				DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Upstream Item", Goal: "Changed goal"}},
			}))(t)

			coordRun := f.advanceAndLeaseCoord()
			res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{
				RunID: coordRun.ID, LeaseEpoch: coordRun.LeaseEpoch,
				Decision: domain.CoordinatorDecision{DossierID: dep.ID, BaseRev: unwrap(f.svc.Dossier(f.ctx, dep.ID))(t).Rev, Decision: action, Brief: "interrupt it"},
			}))(t)
			if res.Refused == "" {
				t.Fatalf("expected %s to be refused for upstream-only wake", action)
			}
			unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: coordRun.ID, LeaseEpoch: coordRun.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)

			equal(t, "worker not revoked", f.run(depWorker.ID).EndedAt == nil, true)
			gotDep := unwrap(f.svc.Dossier(f.ctx, dep.ID))(t)
			equal(t, "dependent not parked", gotDep.State, domain.DossierRunning)
			equal(t, "dependent not waiting", gotDep.WaitingOn, domain.WaitNone)

			wake := f.waitInboxCheck(owner.ID, cursor)
			equal(t, "supervisor alerted", len(wake.Alerts), 1)
			equal(t, "alert kind", wake.Alerts[0].Kind, domain.AlertUpstreamChanged)
		})
	}
}

func TestUpstreamChangedL2OffAndSwitchOff(t *testing.T) {
	t.Run("l2 off before change", func(t *testing.T) {
		f := newL2Fixture(t)
		unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "Upstream KR Item"))(t)
		repoID := f.addRepo()
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			Intent:    domain.IntentDraft{Title: "Dependent KR Item", Goal: "Dependent goal"},
			DependsOn: []domain.ID{f.d.ID},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		_ = f.lease() // uWorker
		_ = f.lease() // depWorker
		check(t, f.svc.SwitchL2(f.ctx, owner, dep.ID, false, domain.Setting{Reason: "off"}))
		cursor := f.outboxCursor()

		// Upstream goal change with L2 off alerts owner on started dep without stopping dep.
		rev := f.item().Rev
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Upstream KR Item", Goal: "Revised upstream goal"}},
		}))(t)
		wake := f.waitInboxCheck(owner.ID, cursor)
		equal(t, "alert emitted", len(wake.Alerts), 1)
		if !strings.Contains(wake.Alerts[0].Message, "new_goal") || !strings.Contains(wake.Alerts[0].Message, "Dependent KR Item") {
			t.Fatalf("unexpected alert message: %q", wake.Alerts[0].Message)
		}
		equal(t, "dependent not stopped", unwrap(f.svc.Dossier(f.ctx, dep.ID))(t).WaitingOn, domain.WaitNone)
	})

	t.Run("two upstream edits before inbox read with l2 off", func(t *testing.T) {
		f := newL2Fixture(t)
		bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
		up := unwrap(f.svc.CreateDossier(f.ctx, bob, domain.DossierDraft{
			KRID: f.d.KRID, Owner: bob.ID,
			Intent: domain.IntentDraft{Title: "Upstream Item", Goal: "Upstream goal"},
		}))(t)
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID,
			Intent:    domain.IntentDraft{Title: "Dependent Item", Goal: "Dependent goal"},
			DependsOn: []domain.ID{up.ID},
		}))(t)
		f.write(t, func(c command) error {
			cur, _ := c.tx.Dossier(c.ctx, dep.ID)
			_, err := c.setState(cur, domain.DossierRunning, "started")
			return err
		})
		check(t, f.svc.SwitchL2(f.ctx, owner, dep.ID, false, domain.Setting{Reason: "off"}))
		cursor := f.outboxCursor()

		rev := unwrap(f.svc.Dossier(f.ctx, up.ID))(t).Rev
		unwrap(f.svc.ApplySteer(f.ctx, bob, steer.Request{
			DossierID: up.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Upstream Item", Goal: "First goal"}},
		}))(t)
		dec := "Decision one"
		unwrap(f.svc.ApplySteer(f.ctx, bob, steer.Request{
			DossierID: up.ID, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo,
			Payload: domain.SteerPayload{Note: &dec, Decision: true},
		}))(t)

		wake := f.waitInboxCheck(owner.ID, cursor)
		equal(t, "single wake", wake.Count, 1)
		equal(t, "single open alert", len(wake.Alerts), 1)
		msg := wake.Alerts[0].Message
		for _, want := range []string{"new_goal", "new_decision", "Dependent Item"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("alert %q missing %q", msg, want)
			}
		}
		equal(t, "no second wake", f.waitInboxCheck(owner.ID, wake.Cursor).Count, 0)
		rev = unwrap(f.svc.Dossier(f.ctx, up.ID))(t).Rev
		unwrap(f.svc.ApplySteer(f.ctx, bob, steer.Request{
			DossierID: up.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Upstream Item", Goal: "Second goal"}},
		}))(t)
		later := f.waitInboxCheck(owner.ID, wake.Cursor)
		equal(t, "later independent edit wakes", later.Count, 1)
		equal(t, "same upstream alert", later.Alerts[0].ID, wake.Alerts[0].ID)
		equal(t, "later wake consumed", f.waitInboxCheck(owner.ID, later.Cursor).Count, 0)
	})

	for _, pollBetween := range []bool{false, true} {
		t.Run(fmt.Sprintf("cross-KR affected items/poll between receipts=%t", pollBetween), func(t *testing.T) {
			f := newL2Fixture(t)
			bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
			up := unwrap(f.svc.CreateDossier(f.ctx, bob, domain.DossierDraft{
				KRID: f.d.KRID, Owner: bob.ID,
				Intent: domain.IntentDraft{Title: "Upstream Item", Goal: "Upstream goal"},
			}))(t)
			kr2 := unwrap(f.svc.CreateKeyResult(f.ctx, owner, f.objective(), "Second KR", domain.GoalFields{}))(t)
			dep1 := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
				KRID: f.d.KRID, Owner: owner.ID,
				Intent:    domain.IntentDraft{Title: "KR1 Dependent", Goal: "Goal 1"},
				DependsOn: []domain.ID{up.ID},
			}))(t)
			dep2 := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
				KRID: kr2.ID, Owner: owner.ID,
				Intent:    domain.IntentDraft{Title: "KR2 Dependent", Goal: "Goal 2"},
				DependsOn: []domain.ID{up.ID},
			}))(t)
			f.write(t, func(c command) error {
				for _, id := range []domain.ID{dep1.ID, dep2.ID} {
					cur, _ := c.tx.Dossier(c.ctx, id)
					if _, err := c.setState(cur, domain.DossierRunning, "started"); err != nil {
						return err
					}
				}
				return nil
			})

			cursor := f.outboxCursor()
			rev := unwrap(f.svc.Dossier(f.ctx, up.ID))(t).Rev
			unwrap(f.svc.ApplySteer(f.ctx, bob, steer.Request{
				DossierID: up.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
				Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Upstream Item", Goal: "Updated goal"}},
			}))(t)

			clock := f.svc.(*service).clock.(*manualClock)
			clock.at = clock.at.Add(coord.CoalesceWindow)
			unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{NodeID: f.node.ID}))(t)
			check(t, f.svc.Sweep(f.ctx))

			var coords []domain.Run
			for {
				pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
				if !pull.Leased {
					break
				}
				if pull.Run.Role == domain.RunCoordinator {
					coords = append(coords, *pull.Run)
				}
			}
			equal(t, "two coordinator runs", len(coords), 2)
			for i, cRun := range coords {
				target := dep1
				if cRun.ShardKey == "KR:"+string(kr2.ID) {
					target = dep2
				}
				res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{
					RunID: cRun.ID, LeaseEpoch: cRun.LeaseEpoch,
					Decision: domain.CoordinatorDecision{DossierID: target.ID, BaseRev: unwrap(f.svc.Dossier(f.ctx, target.ID))(t).Rev, Decision: domain.CoordEscalateIntent, Brief: "affected"},
				}))(t)
				equal(t, "refused", res.Refused, "")
				unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: cRun.ID, LeaseEpoch: cRun.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
				if pollBetween && i == 0 {
					first := f.waitInboxCheck(owner.ID, cursor)
					equal(t, "first receipt wakes", first.Count, 1)
					equal(t, "first affected item", strings.Contains(first.Alerts[0].Message, target.DisplayTitle()), true)
					cursor = first.Cursor
				}
			}

			wake := f.waitInboxCheck(owner.ID, cursor)
			equal(t, "single wake for unread receipts", wake.Count, 1)
			for _, target := range []domain.Dossier{dep1, dep2} {
				equal(t, "affected title in wake", strings.Contains(wake.Alerts[0].Message, target.DisplayTitle()), true)
			}
			equal(t, "no second wake", f.waitInboxCheck(owner.ID, wake.Cursor).Count, 0)
			var openUpstream []domain.Alert
			f.write(t, func(c command) error {
				open := domain.AlertOpen
				alerts, err := c.tx.Alerts(c.ctx, &open)
				for _, a := range alerts {
					if a.Kind == domain.AlertUpstreamChanged {
						openUpstream = append(openUpstream, a)
					}
				}
				return err
			})
			equal(t, "one coalesced open alert", len(openUpstream), 1)
			for _, want := range []string{"new_goal", "KR1 Dependent", "KR2 Dependent"} {
				if !strings.Contains(openUpstream[0].Message, want) {
					t.Fatalf("coalesced alert %q missing %q", openUpstream[0].Message, want)
				}
			}
		})

	}

	t.Run("switch l2 off after sweep enqueued coordinator", func(t *testing.T) {
		f := newL2Fixture(t)
		unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "Upstream Item"))(t)
		repoID := f.addRepo()
		dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
			Intent:    domain.IntentDraft{Title: "Queued Dependent", Goal: "Dependent goal"},
			DependsOn: []domain.ID{f.d.ID},
		}))(t)
		unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
		_ = f.lease() // uWorker
		_ = f.lease() // depWorker

		f.steer(owner, domain.SteerCancel, domain.SteerPayload{})
		clock := f.svc.(*service).clock.(*manualClock)
		clock.at = clock.at.Add(coord.CoalesceWindow)
		check(t, f.svc.Sweep(f.ctx)) // Enqueues coordinator run and marks trigger consumed.

		cursor := f.outboxCursor()
		check(t, f.svc.SwitchL2(f.ctx, owner, dep.ID, false, domain.Setting{Reason: "off after sweep"}))
		wake := f.waitInboxCheck(owner.ID, cursor)
		equal(t, "alert emitted after queued coord", len(wake.Alerts), 1)
		if !strings.Contains(wake.Alerts[0].Message, "cancelled") || !strings.Contains(wake.Alerts[0].Message, "Queued Dependent") {
			t.Fatalf("unexpected alert message: %q", wake.Alerts[0].Message)
		}
	})
}

func TestUpstreamChangedStaleBaseRevBudgetExhausted(t *testing.T) {
	f := newL2Fixture(t)
	unwrap(f.svc.RetitleDossier(f.ctx, owner, f.d.ID, "Upstream Item"))(t)
	repoID := f.addRepo()
	dep := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
		KRID: f.d.KRID, Owner: owner.ID, RepoTargets: []domain.RepoTarget{{RepoID: repoID}},
		Intent: domain.IntentDraft{Title: "Dependent Item", Goal: "Dependent goal"}, DependsOn: []domain.ID{f.d.ID},
	}))(t)
	unwrap(f.svc.SetDependencies(f.ctx, owner, dep.ID, dep.Rev, domain.Order{After: []domain.ID{f.d.ID}, AtMerge: true}))(t)
	_ = f.lease() // uWorker on f.d
	depWorker := f.lease()
	equal(t, "depWorker dossier", *depWorker.DossierID, dep.ID)

	cursor := f.outboxCursor()
	rev := f.item().Rev
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: f.d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Title: "Upstream Item", Goal: "Changed goal"}},
	}))(t)

	clock := f.svc.(*service).clock.(*manualClock)
	var exhausted bool
	for i := 0; i < coord.MaxWakesPerCause+1; i++ {
		clock.at = clock.at.Add(coord.CoalesceWindow)
		unwrap(f.svc.Heartbeat(f.ctx, f.nodeActor, HeartbeatRequest{
			NodeID: f.node.ID,
			Leases: []domain.LeaseHeartbeat{{RunID: depWorker.ID, LeaseEpoch: depWorker.LeaseEpoch}},
		}))(t)
		coordRun := f.lease()
		equal(t, "role", coordRun.Role, domain.RunCoordinator)
		staleRev := unwrap(f.svc.Dossier(f.ctx, dep.ID))(t).Rev
		// Mutate dep while L2 is deciding so BaseRev is stale.
		unwrap(f.svc.RetitleDossier(f.ctx, owner, dep.ID, fmt.Sprintf("Dependent Item %d", i+1)))(t)
		res := unwrap(f.svc.ApplyCoordinatorDecision(f.ctx, f.nodeActor, ApplyCoordinatorDecisionRequest{
			RunID: coordRun.ID, LeaseEpoch: coordRun.LeaseEpoch,
			Decision: domain.CoordinatorDecision{DossierID: dep.ID, BaseRev: staleRev, Decision: domain.CoordEscalateIntent, Brief: "stale"},
		}))(t)
		equal(t, "stale base rev", res.StaleBaseRev, true)
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{RunID: coordRun.ID, LeaseEpoch: coordRun.LeaseEpoch, Outcome: domain.RunSucceeded}))(t)
		if res.EscalatedToL3 {
			exhausted = true
			break
		}
	}
	equal(t, "wake budget exhausted", exhausted, true)

	gotDep := unwrap(f.svc.Dossier(f.ctx, dep.ID))(t)
	equal(t, "dependent still running", gotDep.State, domain.DossierRunning)
	equal(t, "dependent not waiting on L3", gotDep.WaitingOn, domain.WaitNone)
	equal(t, "worker still alive", f.run(depWorker.ID).EndedAt == nil, true)

	f.write(t, func(c command) error {
		asks, err := c.tx.Asks(c.ctx, &dep.ID)
		equal(t, "no hold ask", len(asks), 0)
		return err
	})

	wake := f.waitInboxCheck(owner.ID, cursor)
	equal(t, "supervisor alerted", len(wake.Alerts), 1)
	equal(t, "alert kind", wake.Alerts[0].Kind, domain.AlertUpstreamChanged)
}
