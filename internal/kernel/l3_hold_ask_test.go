package kernel

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// l3HoldFixture sets up one node/pool with a rolling cap, matching the live fast-path setup
// rework_brief_test.go uses, so a retry answered on a WaitL3 hold has somewhere real to land.
type l3HoldFixture struct {
	ctx       context.Context
	svc       Service
	node      domain.Node
	nodeActor domain.Principal
}

func newL3HoldFixture(t *testing.T) l3HoldFixture {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)

	node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("fixture-node-token")), Runtimes: []string{"test"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: []string{"test-model"},
	}))(t)
	unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	return l3HoldFixture{ctx: ctx, svc: svc, node: node, nodeActor: nodeActor}
}

func (f l3HoldFixture) createDossier(t *testing.T) domain.Dossier {
	t.Helper()
	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Meet acceptance"))(t)
	draft := domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship the change"}}
	return unwrap(f.svc.CreateDossier(f.ctx, owner, draft))(t)
}

// openAskFor finds the single open Ask naming dossier id among owner's open asks.
func openAskFor(t *testing.T, svc Service, ctx context.Context, id domain.ID) domain.Ask {
	t.Helper()
	brief := unwrap(svc.L3Brief(ctx, owner, owner.ID))(t)
	for i := range brief.OpenAsks {
		if slicesContainsID(brief.OpenAsks[i].DossierIDs, id) {
			return brief.OpenAsks[i]
		}
	}
	t.Fatalf("expected an open Ask for dossier %s; brief asks = %+v", id, brief.OpenAsks)
	return domain.Ask{}
}

// TestReworkCapAskRetryReleasesL3Hold proves a live-incident fix: answering a rework-cap Ask's
// "retry" option used to record the owner's choice and change nothing (fleet.go
// escalateReworkCap opened the Ask, but no code in AnswerAsk read the chosen option, so the
// dossier stayed on WaitL3 forever). Retry must clear the L3 wait (setWaiting none, reason
// l3_retry) and schedule one more attempt on the existing approach.
func TestReworkCapAskRetryReleasesL3Hold(t *testing.T) {
	f := newL3HoldFixture(t)
	d := f.createDossier(t)

	noCommitMessage := "worker run exited cleanly but produced no new commit"
	_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		return struct{}{}, c.escalateReworkCap(d, noCommitMessage)
	})
	check(t, err)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "waiting on l3 before retry", d.WaitingOn, domain.WaitL3)
	ask := openAskFor(t, f.svc, f.ctx, d.ID)
	if ask.Addressee != owner.ID {
		t.Fatalf("rework-cap ask addressee = %q, want owner", ask.Addressee)
	}
	if !strings.Contains(ask.RootCauseKey, "rework_cap:") {
		t.Fatalf("ask root cause = %q, want rework_cap prefix", ask.RootCauseKey)
	}

	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "l3 hold released after retry", d.WaitingOn, domain.WaitNone)

	// The retry schedules a new attempt directly: it is leasable without another sweep.
	pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	equal(t, "rework lease after retry", pull.Leased, true)
}

// TestReworkCapAskCancelCancelsDossier proves the other half of the same live-incident fix:
// a rework-cap Ask's "cancel" option goes through the normal cancel steer path (revoke runs,
// move to cancelled, withdraw any Ask that only applied while the dossier was live) instead
// of being recorded with no effect.
func TestReworkCapAskCancelCancelsDossier(t *testing.T) {
	f := newL3HoldFixture(t)
	d := f.createDossier(t)

	_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		return struct{}{}, c.escalateReworkCap(d, "worker run exited cleanly but produced no new commit")
	})
	check(t, err)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	ask := openAskFor(t, f.svc, f.ctx, d.ID)

	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "cancel"}))(t)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "dossier cancelled", d.State, domain.DossierCancelled)

	answered := unwrap(f.svc.Ask(f.ctx, ask.ID))(t)
	equal(t, "rework-cap ask answered", answered.State, domain.AskAnswered)
}

// TestWakeBudgetEscalationOpensOwnerAsk proves the second live-incident fix: an L2
// wake-budget-exhausted hold and an escalate_intent hold both used to set waiting_on=l3
// (fleet.go ApplyCoordinatorDecision, finishCoordinator, noteWakeTrigger, and the
// CoordEscalateIntent branch of ApplyCoordinatorEffect) with no Ask at all, and a bare
// park+reactivate would re-escalate immediately because the coordinator's wake count never
// resets for the same intent_rev. Both now open an owner-facing Ask with a single "retry"
// option; answering it clears the hold and dispatches a fresh attempt for the current rev.
func TestWakeBudgetEscalationOpensOwnerAsk(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
		open   func(c command, d domain.Dossier) error
	}{
		{
			name:   "wake budget exhausted",
			prefix: l2WakeBudgetAskPrefix,
			open: func(c command, d domain.Dossier) error {
				d, err := c.setWaiting(d, domain.WaitL3, "l2_wake_budget_exhausted")
				if err != nil {
					return err
				}
				return c.openL3HoldAsk(d, l2WakeBudgetAskPrefix+string(d.ID), l3HoldAskQuestion(d, "L2 wake budget exhausted"))
			},
		},
		{
			name:   "escalate intent",
			prefix: escalateIntentAskPrefix,
			open: func(c command, d domain.Dossier) error {
				d, err := c.setWaiting(d, domain.WaitL3, "l2_escalate_intent")
				if err != nil {
					return err
				}
				return c.openL3HoldAsk(d, escalateIntentAskPrefix+string(d.ID), l3HoldAskQuestion(d, "L2 escalated an ambiguous intent to L3"))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newL3HoldFixture(t)
			d := f.createDossier(t)

			_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
				return struct{}{}, tc.open(c, d)
			})
			check(t, err)

			d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
			equal(t, "waiting on l3 while ask is open", d.WaitingOn, domain.WaitL3)

			ask := openAskFor(t, f.svc, f.ctx, d.ID)
			if ask.Addressee != owner.ID {
				t.Fatalf("ask addressee = %q, want owner", ask.Addressee)
			}
			if !strings.HasPrefix(ask.RootCauseKey, tc.prefix) {
				t.Fatalf("ask root cause = %q, want prefix %q", ask.RootCauseKey, tc.prefix)
			}
			if len(ask.Options) != 1 || ask.Options[0] != "retry" {
				t.Fatalf("ask options = %v, want [retry]", ask.Options)
			}

			unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)

			d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
			equal(t, "l3 hold released after retry", d.WaitingOn, domain.WaitNone)

			// A fresh wake budget means the dossier is leasable again without another sweep.
			pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
			equal(t, "lease after retry", pull.Leased, true)
		})
	}
}

// spendWakeTriggers records n consumed wake triggers for d's current intent revision, each
// under its own run, as coord's own CloseWindow would have (SPEC §4.2): dossierWakes
// (coord/shard.go) counts distinct consuming runs. seq offsets the generated IDs so repeated
// calls for the same dossier do not collide.
func spendWakeTriggers(t *testing.T, f l3HoldFixture, d domain.Dossier, n, seq int) {
	t.Helper()
	_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		for i := 0; i < n; i++ {
			idx := seq + i
			runID := domain.ID(fmt.Sprintf("spent-coord-run-%d", idx))
			run := domain.Run{
				ID: runID, Role: domain.RunCoordinator, Runtime: "fake", RouterStateVer: "r",
				PolicyPackVer: "p", StartedAt: c.at,
			}
			if err := c.tx.InsertRun(c.ctx, run, c.event(domain.EventRunQueued, domain.EntityRun, run.ID, nil)); err != nil {
				return struct{}{}, err
			}
			trigID := domain.ID(fmt.Sprintf("spent-wake-trigger-%d", idx))
			trigger := domain.WakeTrigger{
				ID: trigID, ShardKey: "KR:" + string(d.KRID), DossierID: d.ID, IntentRev: d.Intent.Rev,
				Cause: domain.WakeAcceptanceFailure, Detail: "prior wake", CreatedAt: c.at,
				ConsumedByRunID: &runID, ConsumedAt: &c.at,
			}
			if err := c.tx.InsertWakeTrigger(c.ctx, trigger, c.event(domain.EventL2WakeRequested, domain.EntityWakeTrigger, trigger.ID, &d.ID)); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	check(t, err)
}

// spendWakeBudget records MaxWakesPerDossierRev consumed wake triggers for d's current intent
// revision, as coord's own CloseWindow would have, so the next trigger spends L0's one
// automatic extra wake for the rev (coord.waker.wakeBudgetDecision) instead of waking L2 for
// free (SPEC §4.2, coord.MaxWakesPerDossierRev).
func spendWakeBudget(t *testing.T, f l3HoldFixture, d domain.Dossier) {
	t.Helper()
	spendWakeTriggers(t, f, d, coord.MaxWakesPerDossierRev, 0)
}

// TestWakeBudgetAskRetryClearsHoldAndGrantsFreshBudget proves the L3 steer follow-up to
// TestWakeBudgetEscalationOpensOwnerAsk: answering a wake-budget-exhausted Ask's "retry" must
// not just clear waiting_on (that part already passed); it must also grant a fresh wake budget
// for the current intent_rev, so the very next L2 wake trigger wakes L2 again instead of
// immediately re-escalating to L3 on the same spent budget (coord/shard.go dossierWakes).
func TestWakeBudgetAskRetryClearsHoldAndGrantsFreshBudget(t *testing.T) {
	f := newL3HoldFixture(t)
	d := f.createDossier(t)
	spendWakeBudget(t, f, d)

	// The next wake trigger, with the budget already spent, spends L0's one automatic extra
	// wake for this intent_rev instead of escalating (not a bare setWaiting: this goes through
	// the real coordinator wake-budget check).
	_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		fresh, err := c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.noteWakeTrigger(fresh, domain.WakeAcceptanceFailure, "acceptance check failed")
	})
	check(t, err)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "waiting on l2 for the automatic extra wake", d.WaitingOn, domain.WaitL2)

	// Spend that extra wake too, as coord's own CloseWindow would: now the next trigger for the
	// same intent_rev escalates to L3.
	spendWakeTriggers(t, f, d, 1, coord.MaxWakesPerDossierRev)
	_, err = write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		fresh, err := c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.noteWakeTrigger(fresh, domain.WakeAcceptanceFailure, "acceptance check failed again")
	})
	check(t, err)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "waiting on l3 once wake budget is spent", d.WaitingOn, domain.WaitL3)
	ask := openAskFor(t, f.svc, f.ctx, d.ID)
	if !strings.HasPrefix(ask.RootCauseKey, l2WakeBudgetAskPrefix) {
		t.Fatalf("ask root cause = %q, want prefix %q", ask.RootCauseKey, l2WakeBudgetAskPrefix)
	}

	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "l3 hold released after retry", d.WaitingOn, domain.WaitNone)

	// The dossier's one scheduled worker run from the retry needs to finish before another
	// wake trigger can be noted against it (noteWakeTrigger only applies to a live dossier,
	// and the retry already queued one); record it as failed so the next wake is legitimate.
	pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	equal(t, "retry lease", pull.Leased, true)
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
		RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed,
	}))(t)

	// A fresh wake budget: the next L2 wake trigger for the same intent rev wakes L2 again
	// instead of immediately re-escalating to L3.
	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "waiting on l2 for a fresh wake, not re-escalated", d.WaitingOn, domain.WaitL2)
}

// TestEscalateIntentAskRetryClearsHold is the escalate_intent counterpart to
// TestWakeBudgetAskRetryClearsHoldAndGrantsFreshBudget: answering retry on an escalate_intent
// Ask must also grant a fresh wake budget for the current intent_rev, not just clear the wait.
func TestEscalateIntentAskRetryClearsHold(t *testing.T) {
	f := newL3HoldFixture(t)
	d := f.createDossier(t)
	spendWakeBudget(t, f, d)

	_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
		fresh, err := c.tx.Dossier(c.ctx, d.ID)
		if err != nil {
			return struct{}{}, err
		}
		fresh, err = c.setWaiting(fresh, domain.WaitL3, "l2_escalate_intent")
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, c.openL3HoldAsk(fresh, escalateIntentAskPrefix+string(fresh.ID),
			l3HoldAskQuestion(fresh, "L2 escalated an ambiguous intent to L3"))
	})
	check(t, err)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "waiting on l3 while ask is open", d.WaitingOn, domain.WaitL3)
	ask := openAskFor(t, f.svc, f.ctx, d.ID)
	if !strings.HasPrefix(ask.RootCauseKey, escalateIntentAskPrefix) {
		t.Fatalf("ask root cause = %q, want prefix %q", ask.RootCauseKey, escalateIntentAskPrefix)
	}

	unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: "retry"}))(t)

	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "l3 hold released after retry", d.WaitingOn, domain.WaitNone)

	pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	equal(t, "retry lease", pull.Leased, true)
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
		RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed,
	}))(t)

	// A fresh wake budget: the next L2 wake trigger for the same intent rev wakes L2 again
	// instead of immediately re-escalating to L3.
	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "waiting on l2 for a fresh wake, not re-escalated", d.WaitingOn, domain.WaitL2)
}
