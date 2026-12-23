package kernel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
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
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), steer.New(ids), nil)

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

// write runs one kernel command as L0.
func (f l3HoldFixture) write(t *testing.T, apply func(c command) error) {
	t.Helper()
	_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) { return struct{}{}, apply(c) })
	check(t, err)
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

// openEveryHoldAsk opens one Ask of each kind that explains an L3 hold.
func openEveryHoldAsk(c command, d domain.Dossier) error {
	for _, prefix := range []string{domain.ReworkCapAskPrefix, domain.L2WakeBudgetAskPrefix, domain.EscalateIntentAskPrefix, domain.FixForwardNoNewTestAskPrefix, domain.PlatformRefusedAskPrefix} {
		if err := c.openHoldAsk(d, prefix+string(d.ID), "Why alice's item is held.", "retry", "cancel"); err != nil {
			return err
		}
	}
	return nil
}

// TestHoldAskRetry: every hold tells the owner why through one Ask that L0 opens. "retry" ends
// the hold with all its Asks, queues a worker and grants a fresh wake budget.
func TestHoldAskRetry(t *testing.T) {
	const retry, retryOrCancel = "retry", "retry,cancel"
	for _, tc := range []struct {
		prefix, options string
		hold            func(t *testing.T, f l3HoldFixture, d domain.Dossier)
	}{
		{domain.ReworkCapAskPrefix, retryOrCancel, func(t *testing.T, f l3HoldFixture, d domain.Dossier) {
			f.write(t, func(c command) error {
				c.actor = f.nodeActor
				return c.escalateReworkCap(d, "worker run exited cleanly but produced no new commit")
			})
		}},
		{domain.L2WakeBudgetAskPrefix, retry, func(t *testing.T, f l3HoldFixture, d domain.Dossier) {
			wake := func(want domain.WaitingOn) {
				f.write(t, func(c command) error {
					d, err := c.tx.Dossier(c.ctx, d.ID)
					if err != nil {
						return err
					}
					return c.noteWakeTrigger(d, domain.WakeAcceptanceFailure, "acceptance check failed")
				})
				equal(t, "waiting on", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).WaitingOn, want)
			}
			wake(domain.WaitL2) // L0's one automatic extra wake
			spendWakeTriggers(t, f, d, 1, coord.MaxWakesPerDossierRev)
			wake(domain.WaitL3)
		}},
		{domain.EscalateIntentAskPrefix, retry, func(t *testing.T, f l3HoldFixture, d domain.Dossier) {
			f.write(t, func(c command) error {
				d, err := c.setWaiting(d, domain.WaitL3, "l2_escalate_intent")
				if err != nil {
					return err
				}
				return c.openHoldAsk(d, domain.EscalateIntentAskPrefix+string(d.ID), l3HoldAskQuestion(d, "L2 escalated an ambiguous intent to L3"), retry)
			})
		}},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			f := newL3HoldFixture(t)
			d := f.createDossier(t)
			spendWakeTriggers(t, f, d, coord.MaxWakesPerDossierRev, 0)
			tc.hold(t, f, d)
			d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
			equal(t, "waiting on before retry", d.WaitingOn, domain.WaitL3)
			ask := openAskFor(t, f.svc, f.ctx, d.ID)
			equal(t, "root cause", ask.RootCauseKey, tc.prefix+string(d.ID))
			equal(t, "addressee", ask.Addressee, owner.ID)
			equal(t, "options", strings.Join(ask.Options, ","), tc.options)
			for _, row := range unwrap(f.svc.Audit(f.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskOpened}}))(t) {
				equal(t, "opened by", row.Actor, l0)
			}
			f.write(t, func(c command) error {
				return c.openHoldAsk(d, domain.FixForwardNoNewTestAskPrefix+string(d.ID), "Another reason.", "acknowledge")
			})

			unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask.ID, Option: retry}))(t)
			equal(t, "waiting on after retry", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).WaitingOn, domain.WaitNone)
			equal(t, "open Asks after retry", len(unwrap(f.svc.L3Brief(f.ctx, owner, owner.ID))(t).OpenAsks), 0)

			for range 2 { // the first stop resumes, the second wakes L2
				pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
				equal(t, "retry lease", pull.Leased, true)
				unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
					RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed,
				}))(t)
			}
			equal(t, "next failure wakes L2 again", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).WaitingOn, domain.WaitL2)
		})
	}
}

// TestHoldAsksCloseWithTheHold: whatever ends a hold withdraws every Ask that explains it, not as
// an answer by the owner, and leaves the other Asks of the item open.
func TestHoldAsksCloseWithTheHold(t *testing.T) {
	answerCancel := func(ff *fleetFixture, d domain.Dossier) {
		for _, ask := range unwrap(ff.db.tx.Asks(ff.t.Context(), &d.ID))(ff.t) {
			if strings.HasPrefix(ask.RootCauseKey, domain.ReworkCapAskPrefix) {
				unwrap(ff.svc.AnswerAsk(ff.t.Context(), owner, AskAnswer{AskID: ask.ID, Option: "cancel"}))(ff.t)
			}
		}
	}
	cancel := func(ff *fleetFixture, d domain.Dossier) { ff.steer(d, domain.SteerCancel, domain.SteerPayload{}) }
	for _, tc := range []struct {
		name  string
		from  domain.DossierState
		end   func(ff *fleetFixture, d domain.Dossier)
		state domain.DossierState
	}{
		{"goal steer", domain.DossierOpen, func(ff *fleetFixture, d domain.Dossier) {
			ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal for alice"}})
		}, domain.DossierOpen},
		{"approach steer and note keep the hold", domain.DossierOpen, func(ff *fleetFixture, d domain.Dossier) {
			text := "Try a different approach for bob"
			ff.steer(d, domain.SteerApproach, domain.SteerPayload{Approach: &text})
			d = ff.dossier(d.ID)
			unwrap(ff.svc.ApplySteer(ff.t.Context(), owner, steer.Request{
				DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerAppendOnly, Scope: domain.SteerInfo, Payload: domain.SteerPayload{Note: &text},
			}))(ff.t)
		}, ""},
		{"confirmation", domain.DossierDelivered, func(ff *fleetFixture, d domain.Dossier) {
			unwrap(write(ff.t.Context(), ff.svc.(*service), l0, func(c command) (domain.Dossier, error) {
				return c.confirmDelivery(d, domain.ConfirmHuman, domain.EventDetail{})
			}))(ff.t)
		}, domain.DossierConfirmed},
		{"cancel steer", domain.DossierOpen, cancel, domain.DossierCancelled},
		{"cancel answer", domain.DossierOpen, answerCancel, domain.DossierCancelled},
		{"cancel answer on a parked item", domain.DossierParked, answerCancel, domain.DossierCancelled},
		{"fold", domain.DossierCancelled, func(ff *fleetFixture, d domain.Dossier) {
			parent := unwrap(ff.svc.CreateDossier(ff.t.Context(), owner, ff.draft()))(ff.t)
			unwrap(ff.svc.FoldDossier(ff.t.Context(), owner, d.ID, d.Rev, parent.ID))(ff.t)
		}, domain.DossierCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			ff, d, _ := unmergedFixture(t)
			d.State, d.WaitingOn = tc.from, domain.WaitL3
			if tc.from == domain.DossierParked {
				d.ParkReason = &domain.ParkReason{Kind: domain.ParkSteer, Text: "alice waits"}
			}
			put(&ff.db.tx.dossiers, d.ID, d)
			unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (struct{}, error) { return struct{}{}, openEveryHoldAsk(c, d) }))(t)
			other := domain.Ask{
				ID: "other", Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: domain.ConsolidateIntentAskPrefix + string(d.ID), Question: "Keep this open for bob?",
				Options: []string{"yes"}, Deadline: ff.clock.at.Add(time.Hour), State: domain.AskOpen, OpenedAt: ff.clock.at,
			}
			put(&ff.db.tx.asks, other.ID, other)

			tc.end(ff, ff.dossier(d.ID))
			if tc.state != "" {
				equal(t, "state", ff.dossier(d.ID).State, tc.state)
			}
			reasons := map[domain.ID]string{}
			for _, row := range unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAskWithdrawn}}))(t) {
				equal(t, "human intervention", row.Detail.HumanIntervention, false)
				reasons[row.EntityID] = row.Detail.ReasonCode
			}
			for _, ask := range unwrap(ff.db.tx.Asks(ctx, &d.ID))(t) {
				switch {
				case ask.ID == other.ID:
					equal(t, "other Ask stays open", ask.State == domain.AskOpen, !domain.TerminalState(tc.state) || tc.from == tc.state)
				case tc.state == "":
					equal(t, "hold Ask stays open", ask.State, domain.AskOpen)
				case ask.State == domain.AskWithdrawn:
					equal(t, "withdrawn without an answer", ask.AnswerOption == nil && ask.AnswerVerdict == nil, true)
					equal(t, "withdrawn reason", reasons[ask.ID], "obsolete")
				default:
					equal(t, "answered option", *ask.AnswerOption, "cancel")
				}
			}
		})
	}
}

func TestGrantedL3RetriesReworkBudget(t *testing.T) {
	setup := func(t *testing.T, withGrant bool) (l3HoldFixture, domain.Dossier, domain.Principal, domain.ID) {
		t.Helper()
		f := newL3HoldFixture(t)
		d := f.createDossier(t)
		l3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
		unwrap(f.svc.IssueToken(f.ctx, owner, IssueTokenRequest{
			Principal: l3, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("alice-l3-token")),
		}))(t)
		var grantID domain.ID
		if withGrant {
			grant := unwrap(f.svc.CreateGrant(f.ctx, owner, CreateGrantRequest{
				GranteeID: l3.ID, Scope: "acceptance",
			}))(t)
			grantID = grant.ID
		}
		return f, d, l3, grantID
	}
	escalate := func(t *testing.T, f l3HoldFixture, id domain.ID) domain.Ask {
		t.Helper()
		_, err := write(f.ctx, f.svc.(*service), l0, func(c command) (struct{}, error) {
			if err := c.revokeRuns(id, "failed"); err != nil {
				return struct{}{}, err
			}
			d, err := c.tx.Dossier(c.ctx, id)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, c.escalateReworkCap(d, "worker run exited cleanly but produced no new commit")
		})
		check(t, err)
		return openAskFor(t, f.svc, f.ctx, id)
	}

	t.Run("retry queues worker run, records grant and digest, refuses third, allows after goal revision and by person", func(t *testing.T) {
		f, d, l3, grantID := setup(t, true)

		// First retry succeeds, queues a worker run, records L3 + grant + reason, and enters the daily digest.
		ask1 := escalate(t, f, d.ID)
		f.write(t, func(c command) error {
			return c.openHoldAsk(d, domain.EscalateIntentAskPrefix+string(d.ID), "Another reason.", "retry")
		})
		ans1 := unwrap(f.svc.AnswerAsk(f.ctx, l3, AskAnswer{
			AskID: ask1.ID, Option: "retry", Reason: "transient failure, try again",
		}))(t)
		equal(t, "first retry answered", ans1.State, domain.AskAnswered)
		equal(t, "first retry option", *ans1.AnswerOption, "retry")
		equal(t, "wait cleared", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).WaitingOn, domain.WaitNone)

		pull1 := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		equal(t, "first retry queues a worker run", pull1.Leased, true)
		equal(t, "first retry run role", pull1.Run.Role, domain.RunWorker)

		var row domain.AuditRow
		for _, r := range unwrap(f.svc.Audit(f.ctx, store.AuditFilter{
			DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventAskAnswered},
		}))(t) {
			if r.EntityID == ask1.ID {
				row = r
			}
		}
		equal(t, "recorded as the L3", row.Actor, l3)
		equal(t, "not a person", row.Detail.HumanIntervention, false)
		equal(t, "grant recorded", slices.Contains(row.Detail.RelatedIDs, grantID), true)
		equal(t, "reason recorded", len(row.Detail.Changes), 1)
		withdrawn := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventAskWithdrawn}}))(t)
		equal(t, "other hold Ask withdrawn", len(withdrawn), 1)
		equal(t, "withdrawal is no delegated answer", withdrawn[0].Detail.ReasonCode, "obsolete")
		equal(t, "withdrawal cites no grant", slices.Contains(withdrawn[0].Detail.RelatedIDs, grantID), false)

		check(t, f.svc.Sweep(f.ctx))
		digests := unwrap(f.svc.Digests(f.ctx, domain.DigestRelayedDaily))(t)
		equal(t, "one daily digest", len(digests), 1)
		equal(t, "digest addressee", digests[0].Addressee, owner.ID)
		sent := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDigestRelayedSent}}))(t)
		equal(t, "digest cites the answered Ask", slices.Contains(sent[0].Detail.RelatedIDs, ask1.ID), true)

		// Second retry in the same goal revision succeeds too.
		ask2 := escalate(t, f, d.ID)
		unwrap(f.svc.AnswerAsk(f.ctx, l3, AskAnswer{
			AskID: ask2.ID, Option: "retry", Reason: "second attempt with clean state",
		}))(t)
		pull2 := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		equal(t, "second retry queues a worker run", pull2.Leased, true)

		// Third retry in the same goal revision is refused.
		ask3 := escalate(t, f, d.ID)
		_, err := f.svc.AnswerAsk(f.ctx, l3, AskAnswer{
			AskID: ask3.ID, Option: "retry", Reason: "third attempt",
		})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("third retry err = %v, want ErrInvalid", err)
		}
		if !strings.Contains(err.Error(), "person") || !strings.Contains(err.Error(), "goal") {
			t.Fatalf("third retry err = %q, want message saying the person has to decide or the goal has to change", err.Error())
		}
		equal(t, "third ask stays open", unwrap(f.svc.Ask(f.ctx, ask3.ID))(t).State, domain.AskOpen)

		// The person can still retry after the L3 limit.
		ans3 := unwrap(f.svc.AnswerAsk(f.ctx, owner, AskAnswer{AskID: ask3.ID, Option: "retry"}))(t)
		equal(t, "person can retry after limit", ans3.State, domain.AskAnswered)
		pull3 := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		equal(t, "person retry queues a worker run", pull3.Leased, true)

		// A new goal revision allows the L3 to retry again.
		cur := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: cur.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating,
			Scope:   domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Ship the revised change"}},
		}))(t)
		ask4 := escalate(t, f, d.ID)
		ans4 := unwrap(f.svc.AnswerAsk(f.ctx, l3, AskAnswer{
			AskID: ask4.ID, Option: "retry", Reason: "new goal revision",
		}))(t)
		equal(t, "retry allowed after new goal revision", ans4.State, domain.AskAnswered)
	})

	t.Run("no grant", func(t *testing.T) {
		f, d, l3, _ := setup(t, false)
		ask := escalate(t, f, d.ID)
		_, err := f.svc.AnswerAsk(f.ctx, l3, AskAnswer{AskID: ask.ID, Option: "retry", Reason: "no grant"})
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("no grant err = %v, want ErrForbidden", err)
		}
		equal(t, "ask stays open", unwrap(f.svc.Ask(f.ctx, ask.ID))(t).State, domain.AskOpen)
	})

	t.Run("missing reason", func(t *testing.T) {
		f, d, l3, _ := setup(t, true)
		ask := escalate(t, f, d.ID)
		_, err := f.svc.AnswerAsk(f.ctx, l3, AskAnswer{AskID: ask.ID, Option: "retry", Reason: " "})
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("missing reason err = %v, want ErrInvalid", err)
		}
		equal(t, "ask stays open", unwrap(f.svc.Ask(f.ctx, ask.ID))(t).State, domain.AskOpen)
	})

	t.Run("cancel refused", func(t *testing.T) {
		f, d, l3, _ := setup(t, true)
		ask := escalate(t, f, d.ID)
		_, err := f.svc.AnswerAsk(f.ctx, l3, AskAnswer{AskID: ask.ID, Option: "cancel", Reason: "cannot fix"})
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("cancel err = %v, want ErrForbidden", err)
		}
		equal(t, "ask stays open", unwrap(f.svc.Ask(f.ctx, ask.ID))(t).State, domain.AskOpen)
		if got := unwrap(f.svc.Dossier(f.ctx, d.ID))(t).State; got == domain.DossierCancelled {
			t.Fatalf("dossier cancelled by L3")
		}
	})
}

func TestCallerCannotForgeKernelRootCause(t *testing.T) {
	f := newL3HoldFixture(t)
	d := f.createDossier(t)
	l3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
	unwrap(f.svc.IssueToken(f.ctx, owner, IssueTokenRequest{
		Principal: l3, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("alice-l3-token")),
	}))(t)
	unwrap(f.svc.CreateGrant(f.ctx, owner, CreateGrantRequest{
		GranteeID: l3.ID, Scope: "acceptance",
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	equal(t, "leased run for OpenAsk", pull.Leased, true)
	runActor := domain.Principal{ID: pull.Run.ID, Kind: domain.PrincipalRun}

	expectedPrefixes := []string{
		"relayed_spot_check:",
		"consolidate_intent_revision:",
		"rework_cap:",
		"l2_wake_budget_exhausted:",
		"escalate_intent:",
		"fix_forward_no_new_test:",
		"platform_refused:",
		"post_merge_regression:",
		"outcome_unknown:",
		"external_change:",
		"publication_comments:",
		"credential_invalid:",
		"upgrade_available:",
		"upgrade_rollback:",
		"l3_attention:",
		"merge_scope_rejected:",
		"merge_retry_limit:",
		"l2_unavailable:",
	}
	gotPrefixes := slices.Clone(reservedAskRootCausePrefixes)
	wantSorted := slices.Clone(expectedPrefixes)
	slices.Sort(gotPrefixes)
	slices.Sort(wantSorted)
	if !slices.Equal(gotPrefixes, wantSorted) {
		t.Fatalf("reservedAskRootCausePrefixes = %v, want %v", gotPrefixes, wantSorted)
	}

	for _, prefix := range expectedPrefixes {
		for _, tc := range []struct {
			name  string
			actor domain.Principal
		}{
			{name: "run", actor: runActor},
			{name: "l3", actor: l3},
		} {
			_, err := f.svc.OpenAsk(f.ctx, tc.actor, AskRequest{
				Kind:         domain.AskProductTradeoff,
				DossierIDs:   []domain.ID{d.ID},
				RootCauseKey: prefix + string(d.ID),
				Question:     "Forged kernel Ask?",
				Options:      []string{"retry", "cancel"},
			})
			if !errors.Is(err, ErrForbidden) {
				t.Fatalf("%s with prefix %q err = %v, want ErrForbidden", tc.name, prefix, err)
			}
			if !strings.Contains(err.Error(), prefix) {
				t.Fatalf("%s with prefix %q err = %q, want prefix named in error", tc.name, prefix, err.Error())
			}
		}

		opened, err := write(f.ctx, f.svc.(*service), l0, func(c command) (domain.Ask, error) {
			return c.openAsk(domain.Ask{
				Kind: domain.AskProductTradeoff, Addressee: owner.ID, DossierIDs: []domain.ID{d.ID},
				RootCauseKey: prefix + string(d.ID), Question: "Kernel Ask", Options: []string{"ok"},
				Deadline: c.at.Add(24 * time.Hour), TimeoutDefault: domain.TimeoutKeepWaiting,
				Tier: domain.InboxP1, State: domain.AskOpen, OpenedAt: c.at,
			})
		})
		check(t, err)
		equal(t, "kernel opened prefix "+prefix, opened.RootCauseKey, prefix+string(d.ID))
	}

	// Non-reserved root causes still work for both a run and an L3.
	runAsk := unwrap(f.svc.OpenAsk(f.ctx, runActor, AskRequest{
		Kind:         domain.AskProductTradeoff,
		DossierIDs:   []domain.ID{d.ID},
		RootCauseKey: "custom_run_cause:" + string(d.ID),
		Question:     "Run question?",
		Options:      []string{"yes", "no"},
	}))(t)
	equal(t, "run custom root cause", runAsk.RootCauseKey, "custom_run_cause:"+string(d.ID))

	l3Ask := unwrap(f.svc.OpenAsk(f.ctx, l3, AskRequest{
		Kind:         domain.AskProductTradeoff,
		DossierIDs:   []domain.ID{d.ID},
		RootCauseKey: "custom_l3_cause:" + string(d.ID),
		Question:     "L3 question?",
		Options:      []string{"yes", "no"},
	}))(t)
	equal(t, "l3 custom root cause", l3Ask.RootCauseKey, "custom_l3_cause:"+string(d.ID))

	// A run cannot forge credential_invalid:<pool> to suppress ReportLoginChallenge's notification.
	_, err := f.svc.OpenAsk(f.ctx, runActor, AskRequest{
		Kind:         domain.AskAuthorization,
		DossierIDs:   []domain.ID{d.ID},
		RootCauseKey: "credential_invalid:pool",
		Question:     "Forged login Ask",
		Options:      []string{"acknowledge"},
	})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("run with credential_invalid prefix err = %v, want ErrForbidden", err)
	}
	var pushed []string
	svc := f.svc.(*service)
	svc.cfg.Notifier = func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		pushed = append(pushed, text)
		return true, "", nil
	}
	deviceURL := "https://login.example.invalid/device?code=REAL-CODE"
	loginAsk := unwrap(f.svc.ReportLoginChallenge(f.ctx, f.nodeActor, ReportLoginChallengeRequest{
		PoolID: "pool", NodeID: f.node.ID, DeviceURL: deviceURL, ExpiresAt: svc.clock.Now().Add(15 * time.Minute),
	}))(t)
	equal(t, "login ask root cause", loginAsk.RootCauseKey, "credential_invalid:pool")
	equal(t, "notifier call count", len(pushed), 1)
	if !strings.Contains(pushed[0], deviceURL) {
		t.Fatalf("notifier text %q missing sign-in link %q", pushed[0], deviceURL)
	}
}

// TestL3RetriesEscalatedHold: the L3 of the addressed owner answers retry on the two questions that
// say the item was escalated to it, with its own token and no grant. The retries share the limit of
// two per goal revision with rework_cap; another owner's L3 stays refused.
func TestL3RetriesEscalatedHold(t *testing.T) {
	for _, prefix := range []string{domain.EscalateIntentAskPrefix, domain.L2WakeBudgetAskPrefix} {
		t.Run(prefix, func(t *testing.T) {
			f := newL3HoldFixture(t)
			d := f.createDossier(t)
			aliceL3 := domain.Principal{ID: "alice-l3", Kind: domain.PrincipalL3}
			unwrap(f.svc.IssueToken(f.ctx, owner, IssueTokenRequest{
				Principal: aliceL3, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("alice-l3-token")),
			}))(t)
			bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
			bobL3 := domain.Principal{ID: "bob-l3", Kind: domain.PrincipalL3}
			unwrap(f.svc.IssueToken(f.ctx, bob, IssueTokenRequest{
				Principal: bobL3, Owner: bob.ID, TokenHash: domain.SHA256Hex([]byte("bob-l3-token")),
			}))(t)
			escalate := func() domain.Ask {
				f.write(t, func(c command) error {
					cur, err := c.tx.Dossier(c.ctx, d.ID)
					if err != nil {
						return err
					}
					d, err := c.setWaiting(cur, domain.WaitL3, "escalated")
					if err != nil {
						return err
					}
					return c.openHoldAsk(d, prefix+string(d.ID), "Why alice's item is held.", "retry")
				})
				return openAskFor(t, f.svc, f.ctx, d.ID)
			}
			retry := func(who domain.Principal, ask domain.Ask) error {
				_, err := f.svc.AnswerAsk(f.ctx, who, AskAnswer{AskID: ask.ID, Option: "retry"})
				return err
			}

			ask := escalate()
			if err := retry(bobL3, ask); !errors.Is(err, ErrForbidden) {
				t.Fatalf("another owner's L3 err = %v, want ErrForbidden", err)
			}
			for i := range 2 {
				check(t, retry(aliceL3, ask))
				equal(t, "hold ends", unwrap(f.svc.Dossier(f.ctx, d.ID))(t).WaitingOn, domain.WaitNone)
				pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
				equal(t, "worker run leased", pull.Leased && pull.Run.Role == domain.RunWorker, true)
				if i == 0 {
					unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
						RunID: pull.Run.ID, LeaseEpoch: pull.Run.LeaseEpoch, Outcome: domain.RunFailed,
					}))(t)
					ask = escalate()
				}
			}
			ask = escalate()
			if err := retry(aliceL3, ask); !errors.Is(err, ErrInvalid) {
				t.Fatalf("third retry err = %v, want ErrInvalid", err)
			}
			equal(t, "third question stays open", unwrap(f.svc.Ask(f.ctx, ask.ID))(t).State, domain.AskOpen)
		})
	}
}
