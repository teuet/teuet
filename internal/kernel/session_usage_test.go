package kernel

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestSessionUsageAccounting(t *testing.T) {
	t.Run("session-counting two and three runs plus token cap", func(t *testing.T) {
		ctx := t.Context()
		f := newFixture(t)
		draft := f.draft()
		// Three runs use 1000 + 600 + 400 = 2000 per-run tokens (raw cumulative 1000, 1600, 2000).
		// Without subtraction the sum would be 4600 and blow past the 2500 cap after run 2.
		draft.Budget.TokensCap = ptr(int64(2500))
		d, err := f.svc.CreateDossier(ctx, owner, draft)
		check(t, err)

		run1 := f.start(d, domain.RunWorker)
		cost1, basis := 0.10, domain.BasisMeasured
		got1, err := f.svc.RecordReceipt(ctx, actorFor(run1), RunReceipt{
			RunID: run1.ID, LeaseEpoch: run1.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-alice", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(1000)), Cost: &cost1, CostBasis: &basis,
			TokenParts: domain.TokenParts{Input: ptr(int64(700)), CacheRead: ptr(int64(200)), Output: ptr(int64(100)), Turns: ptr(int64(2))},
		})
		check(t, err)
		equal(t, "run1 tokens", *got1.Tokens, int64(1000))
		equal(t, "run1 input", *got1.Input, int64(700))
		equal(t, "run1 cache_read", *got1.CacheRead, int64(200))
		equal(t, "run1 output", *got1.Output, int64(100))
		equal(t, "run1 turns", *got1.Turns, int64(2))
		equal(t, "run1 cost", *got1.Cost, 0.10)

		f.clock.at = f.clock.at.Add(time.Minute)
		run2 := f.start(d, domain.RunWorker)
		cost2 := 0.16
		got2, err := f.svc.RecordReceipt(ctx, actorFor(run2), RunReceipt{
			RunID: run2.ID, LeaseEpoch: run2.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-alice", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(1600)), Cost: &cost2, CostBasis: &basis,
			TokenParts: domain.TokenParts{Input: ptr(int64(1000)), CacheRead: ptr(int64(450)), Output: ptr(int64(150)), Turns: ptr(int64(3))},
		})
		check(t, err)
		equal(t, "run2 tokens", *got2.Tokens, int64(600))
		equal(t, "run2 input", *got2.Input, int64(300))
		equal(t, "run2 cache_read", *got2.CacheRead, int64(250))
		equal(t, "run2 output", *got2.Output, int64(50))
		equal(t, "run2 turns", *got2.Turns, int64(1))
		if got2.Cost == nil || *got2.Cost < 0.059 || *got2.Cost > 0.061 {
			t.Fatalf("run2 cost = %v, want ~0.06", got2.Cost)
		}

		// Token cap uses the subtracted per-run total (1000 + 600 = 1600 < 2500).
		facts := dispatch.NewBudgetFacts([]domain.Dossier{d}, []domain.Run{got1, got2}, f.clock.at, "")
		equal(t, "cap headroom after run2", facts.Dossier(d).CapReached(d.Budget), "")

		f.clock.at = f.clock.at.Add(time.Minute)
		run3 := f.start(d, domain.RunWorker)
		cost3 := 0.20
		got3, err := f.svc.RecordReceipt(ctx, actorFor(run3), RunReceipt{
			RunID: run3.ID, LeaseEpoch: run3.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-alice", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(2000)), Cost: &cost3, CostBasis: &basis,
			TokenParts: domain.TokenParts{Input: ptr(int64(1200)), CacheRead: ptr(int64(600)), Output: ptr(int64(200)), Turns: ptr(int64(5))},
		})
		check(t, err)
		equal(t, "run3 tokens", *got3.Tokens, int64(400))
		equal(t, "run3 input", *got3.Input, int64(200))
		equal(t, "run3 cache_read", *got3.CacheRead, int64(150))
		equal(t, "run3 output", *got3.Output, int64(50))
		equal(t, "run3 turns", *got3.Turns, int64(2))
	})

	t.Run("session spend keeps measured calls per run", func(t *testing.T) {
		ctx := t.Context()
		f := newFixture(t)
		d := f.create()
		for _, want := range []struct{ total, tokens, turns, before, waiting int64 }{
			{1000, 1000, 4, 600, 200},
			{2800, 1800, 3, 500, 0},
		} {
			f.clock.at = f.clock.at.Add(time.Minute)
			r := f.start(d, domain.RunWorker)
			got, err := f.svc.RecordReceipt(ctx, actorFor(r), RunReceipt{
				RunID: r.ID, LeaseEpoch: r.LeaseEpoch, Outcome: domain.RunSucceeded,
				SessionID: "sess-bob", UsageScope: domain.UsageScopeSession,
				Tokens: new(want.total), TokenParts: domain.TokenParts{Turns: new(want.turns)},
				TokensBeforeFirstWrite: new(want.before),
				StepUsage:              domain.StepUsage{PeakStepTokens: new(int64(700)), WaitingTokens: new(want.waiting)},
			})
			check(t, err)
			equal(t, "run tokens", *got.Tokens, want.tokens)
			equal(t, "run steps", *got.Turns, want.turns)
			equal(t, "before first write", *got.TokensBeforeFirstWrite, want.before)
			equal(t, "waiting tokens", *got.WaitingTokens, want.waiting)
		}
	})

	t.Run("vendor counter reset takes smaller total as-is and subsequent run subtracts from it", func(t *testing.T) {
		ctx := t.Context()
		f := newFixture(t)
		d := f.create()
		basis := domain.BasisMeasured

		r1 := f.start(d, domain.RunWorker)
		c1 := 0.25
		got1, err := f.svc.RecordReceipt(ctx, actorFor(r1), RunReceipt{
			RunID: r1.ID, LeaseEpoch: r1.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-reset", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(1000)), Cost: &c1, CostBasis: &basis,
			TokenParts: domain.TokenParts{Input: ptr(int64(100)), CacheRead: ptr(int64(800)), Output: ptr(int64(100)), Turns: ptr(int64(4))},
		})
		check(t, err)
		equal(t, "run1 tokens", *got1.Tokens, int64(1000))

		// Total falls (1000 -> 300) while input rises (100 -> 280): the reset is decided once by total,
		// so every part is taken as-is rather than subtracting 100 from 280.
		f.clock.at = f.clock.at.Add(time.Minute)
		r2 := f.start(d, domain.RunWorker)
		c2 := 0.05
		got2, err := f.svc.RecordReceipt(ctx, actorFor(r2), RunReceipt{
			RunID: r2.ID, LeaseEpoch: r2.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-reset", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(300)), Cost: &c2, CostBasis: &basis,
			TokenParts: domain.TokenParts{Input: ptr(int64(280)), CacheRead: ptr(int64(0)), Output: ptr(int64(20)), Turns: ptr(int64(2))},
		})
		check(t, err)
		equal(t, "run2 reset tokens", *got2.Tokens, int64(300))
		equal(t, "run2 reset input", *got2.Input, int64(280))
		equal(t, "run2 reset cache_read", *got2.CacheRead, int64(0))
		equal(t, "run2 reset output", *got2.Output, int64(20))
		equal(t, "run2 reset turns", *got2.Turns, int64(2))
		equal(t, "run2 reset cost", *got2.Cost, 0.05)
		equal(t, "run2 reset cost_basis", *got2.CostBasis, domain.BasisMeasured)

		f.clock.at = f.clock.at.Add(time.Minute)
		r3 := f.start(d, domain.RunWorker)
		c3 := 0.08
		got3, err := f.svc.RecordReceipt(ctx, actorFor(r3), RunReceipt{
			RunID: r3.ID, LeaseEpoch: r3.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-reset", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(500)), Cost: &c3, CostBasis: &basis,
			TokenParts: domain.TokenParts{Input: ptr(int64(400)), CacheRead: ptr(int64(50)), Output: ptr(int64(50)), Turns: ptr(int64(3))},
		})
		check(t, err)
		equal(t, "run3 post-reset delta", *got3.Tokens, int64(200))
		equal(t, "run3 post-reset input", *got3.Input, int64(120))
		equal(t, "run3 post-reset cache_read", *got3.CacheRead, int64(50))
		equal(t, "run3 post-reset output", *got3.Output, int64(30))
		equal(t, "run3 post-reset turns", *got3.Turns, int64(1))
		if got3.Cost == nil || *got3.Cost < 0.029 || *got3.Cost > 0.031 {
			t.Fatalf("run3 cost = %v, want ~0.03", got3.Cost)
		}
	})

	t.Run("unknown earlier total is unavailable with K7 reason", func(t *testing.T) {
		ctx := t.Context()
		f := newFixture(t)
		d := f.create()

		// Run 1 ends without usage.
		r1 := f.start(d, domain.RunWorker)
		_, err := f.svc.RecordReceipt(ctx, actorFor(r1), RunReceipt{
			RunID: r1.ID, LeaseEpoch: r1.LeaseEpoch, Outcome: domain.RunCancelled,
			SessionID: "sess-unknown", UsageScope: domain.UsageScopeSession,
		})
		check(t, err)

		// Run 2 continues the session; earlier total is unknown -> unavailable with reason.
		f.clock.at = f.clock.at.Add(time.Minute)
		r2 := f.start(d, domain.RunWorker)
		got2, err := f.svc.RecordReceipt(ctx, actorFor(r2), RunReceipt{
			RunID: r2.ID, LeaseEpoch: r2.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-unknown", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(1500)), TokenParts: domain.TokenParts{Input: ptr(int64(1200)), Output: ptr(int64(300))},
		})
		check(t, err)
		if got2.Tokens != nil {
			t.Fatalf("run2 tokens = %d, want nil (unavailable)", *got2.Tokens)
		}
		equal(t, "run2 unavailable reason", got2.TokensUnavailable, domain.TokensUnavailableUnknownPrior)

		// Run 3 can now subtract from Run 2's raw session total (1500).
		f.clock.at = f.clock.at.Add(time.Minute)
		r3 := f.start(d, domain.RunWorker)
		got3, err := f.svc.RecordReceipt(ctx, actorFor(r3), RunReceipt{
			RunID: r3.ID, LeaseEpoch: r3.LeaseEpoch, Outcome: domain.RunSucceeded,
			SessionID: "sess-unknown", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(2100)), TokenParts: domain.TokenParts{Input: ptr(int64(1700)), Output: ptr(int64(400))},
		})
		check(t, err)
		equal(t, "run3 tokens after baseline recovered", *got3.Tokens, int64(600))
		equal(t, "run3 input", *got3.Input, int64(500))
		equal(t, "run3 output", *got3.Output, int64(100))
	})

	t.Run("interrupted run preserves tokens used until interruption", func(t *testing.T) {
		ctx := t.Context()
		f := newFixture(t)
		d := f.create()
		r := f.start(d, domain.RunWorker)
		// Revoke the run via cancel steer (simulates interrupting an active run).
		res := f.steer(f.dossier(d.ID), domain.SteerCancel, domain.SteerPayload{})
		equal(t, "cancel steer applied", string(res.Outcome), "applied")

		loadRun := func() domain.Run {
			t.Helper()
			var got domain.Run
			check(t, f.backingStore().View(ctx, func(rd store.Reader) error {
				var err error
				got, err = rd.Run(ctx, r.ID)
				return err
			}))
			return got
		}
		afterRevoke := loadRun()
		equal(t, "revoked unavailable", afterRevoke.TokensUnavailable, domain.TokensUnavailableInterrupted)

		// Invalid late readings (negative tokens, cost without basis) are refused and leave the ledger unchanged.
		if _, err := f.svc.RecordReceipt(ctx, actorFor(r), RunReceipt{
			RunID: r.ID, LeaseEpoch: r.LeaseEpoch, Outcome: domain.RunCancelled,
			SessionID: "sess-int", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(-5)),
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("negative late tokens err = %v, want ErrInvalid", err)
		}
		badCost := 0.10
		if _, err := f.svc.RecordReceipt(ctx, actorFor(r), RunReceipt{
			RunID: r.ID, LeaseEpoch: r.LeaseEpoch, Outcome: domain.RunCancelled,
			SessionID: "sess-int", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(100)), Cost: &badCost,
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("cost without basis err = %v, want ErrInvalid", err)
		}
		unchanged := loadRun()
		if unchanged.Tokens != nil || unchanged.SessionUsage != nil || unchanged.Cost != nil {
			t.Fatalf("invalid late receipts mutated ledger: %+v", unchanged)
		}
		equal(t, "unavailable preserved after invalid late receipts", unchanged.TokensUnavailable, domain.TokensUnavailableInterrupted)

		// Node reports the tokens observed before interruption using its prior epoch.
		got, err := f.svc.RecordReceipt(ctx, actorFor(r), RunReceipt{
			RunID: r.ID, LeaseEpoch: r.LeaseEpoch, Outcome: domain.RunCancelled,
			SessionID: "sess-int", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(420)), TokenParts: domain.TokenParts{Input: ptr(int64(350)), Output: ptr(int64(70))},
		})
		check(t, err)
		equal(t, "interrupted tokens", *got.Tokens, int64(420))
		equal(t, "interrupted unavailable cleared", got.TokensUnavailable, "")

		// A second late receipt is refused as stale and leaves the recorded usage unchanged.
		if _, err := f.svc.RecordReceipt(ctx, actorFor(r), RunReceipt{
			RunID: r.ID, LeaseEpoch: r.LeaseEpoch, Outcome: domain.RunCancelled,
			SessionID: "sess-int", UsageScope: domain.UsageScopeSession,
			Tokens: ptr(int64(900)),
		}); !errors.Is(err, ErrStaleEpoch) {
			t.Fatalf("second late receipt err = %v, want ErrStaleEpoch", err)
		}
		still := loadRun()
		equal(t, "recorded usage unchanged after second late receipt", *still.Tokens, int64(420))
	})
}

func TestLeaseExpiryCauseAndLateUsage(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
	}))(t)

	ff.create()
	check(t, ff.svc.Sweep(ctx))

	lease1 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if !lease1.Leased {
		t.Fatalf("expected initial lease, got %+v", lease1)
	}
	run1 := *lease1.Run
	equal(t, "initial run cause", run1.Cause, domain.RunCauseFirst)

	// Expire run1 via the real sweep path.
	ff.clock.advanceWithSweeps(t, ff.svc, ff.clock.at.Add(dispatch.LeaseTTL+time.Second))
	check(t, ff.svc.Sweep(ctx))

	expired := ff.db.tx.runs[run1.ID]
	if expired.EndedAt == nil || expired.Outcome == nil || *expired.Outcome != domain.RunLeaseLost {
		t.Fatalf("expected run1 lease_lost, got %+v", expired)
	}
	expiredAt := *expired.EndedAt
	equal(t, "expired unavailable", expired.TokensUnavailable, domain.TokensUnavailableInterrupted)

	// Replacement run queued by sweep and leased has cause interrupted (without FailoverFrom for ordinary workers).
	lease2 := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if !lease2.Leased {
		t.Fatalf("expected replacement lease, got %+v", lease2)
	}
	equal(t, "replacement cause", lease2.Run.Cause, domain.RunCauseInterrupted)
	if lease2.Run.FailoverFrom != nil {
		t.Fatalf("ordinary worker replacement must not set FailoverFrom, got %v", *lease2.Run.FailoverFrom)
	}

	// Late usage receipt from the expired run's prior epoch is accepted, keeps lease_lost and EndedAt, and clears unavailable.
	got, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: run1.ID, LeaseEpoch: run1.LeaseEpoch, Outcome: domain.RunCancelled,
		SessionID: "sess-exp", UsageScope: domain.UsageScopeSession,
		Tokens: ptr(int64(350)), TokenParts: domain.TokenParts{Input: ptr(int64(300)), Output: ptr(int64(50))},
	})
	check(t, err)
	equal(t, "late receipt keeps outcome", *got.Outcome, domain.RunLeaseLost)
	equal(t, "late receipt keeps ended_at", got.EndedAt.Equal(expiredAt), true)
	equal(t, "late receipt tokens", *got.Tokens, int64(350))
	equal(t, "late receipt input", *got.Input, int64(300))
	equal(t, "late receipt output", *got.Output, int64(50))
	equal(t, "late receipt clears unavailable", got.TokensUnavailable, "")

	// A second late receipt is refused as stale and leaves the recorded usage unchanged.
	if _, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
		RunID: run1.ID, LeaseEpoch: run1.LeaseEpoch, Outcome: domain.RunCancelled,
		SessionID: "sess-exp", UsageScope: domain.UsageScopeSession,
		Tokens: ptr(int64(999)),
	}); !errors.Is(err, ErrStaleEpoch) {
		t.Fatalf("second late receipt on expired run err = %v, want ErrStaleEpoch", err)
	}
	equal(t, "expired run tokens unchanged", *ff.db.tx.runs[run1.ID].Tokens, int64(350))
}

func interruptedWorker(t *testing.T, cap *int64, session string) (*fleetFixture, domain.Run, domain.Run) {
	t.Helper()
	ctx := t.Context()
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
	}))(t)
	draft := ff.draft()
	draft.Budget.TokensCap = cap
	unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	first := pullRole(t, ff, domain.RunWorker).Run
	if session != "" {
		first.SessionID = session
		ff.db.tx.runs[first.ID] = *first
	}
	ff.clock.advanceWithSweeps(t, ff.svc, ff.clock.at.Add(dispatch.LeaseTTL+time.Second))
	check(t, ff.svc.Sweep(ctx))
	equal(t, "usage unavailable", ff.db.tx.runs[first.ID].TokensUnavailable, domain.TokensUnavailableInterrupted)
	next := pullRole(t, ff, domain.RunWorker).Run
	equal(t, "replacement cause", next.Cause, domain.RunCauseInterrupted)
	return ff, *first, *next
}

func TestTokenCapInterruptedRun(t *testing.T) {
	ff, first, next := interruptedWorker(t, new(int64(100)), "")
	view := unwrap(ff.svc.DossierView(t.Context(), *first.DossierID))(t)
	equal(t, "no usage reported", view.Tokens.WorkersMissing, 1)
	equal(t, "replacement item", *next.DossierID, *first.DossierID)
}

func TestTokenCapIgnoresRunRevokedWhileQueued(t *testing.T) {
	ctx := t.Context()
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
	}))(t)
	draft := ff.draft()
	draft.Budget.TokensCap = new(int64(100))
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))
	rev := ff.dossier(d.ID).Rev
	unwrap(ff.svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{Intent: &domain.IntentDraft{Goal: "Revised goal"}},
	}))(t)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "not held", ff.dossier(d.ID).WaitingOn, domain.WaitNone)
	pullRole(t, ff, domain.RunWorker)
}

func TestInterruptedSessionUsageAfterReplacement(t *testing.T) {
	for _, tc := range []struct {
		name         string
		knownSession bool
		wantTotal    int64
	}{
		{"already counted by replacement", false, 600},
		{"replacement had unknown baseline", true, 350},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const session = "sess-alice"
			var prior string
			if tc.knownSession {
				// A resumed run can have a session ID before its receipt arrives.
				prior = session
			}
			ff, interrupted, replacement := interruptedWorker(t, nil, prior)
			d := ff.dossier(*interrupted.DossierID)

			receipt := func(run domain.Run, outcome domain.RunOutcome, tokens int64) {
				t.Helper()
				_, err := ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
					RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: outcome,
					SessionID: session, UsageScope: domain.UsageScopeSession, Tokens: &tokens,
				})
				check(t, err)
			}
			// The replacement's 600-token snapshot includes all 350 tokens from the interrupted run.
			receipt(replacement, domain.RunSucceeded, 600)
			receipt(interrupted, domain.RunCancelled, 350)

			runs, err := ff.db.tx.Runs(ctx, &d.ID)
			check(t, err)
			var total int64
			for _, run := range runs {
				if run.Tokens != nil {
					total += *run.Tokens
				}
			}
			equal(t, "item tokens after the late receipt", total, tc.wantTotal)
		})
	}
}

func TestSessionUsageSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "ledger.db")
	clock := &manualClock{at: time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}

	openSvc := func() (store.Database, Service) {
		db, err := store.OpenSQLite(ctx, dbPath)
		check(t, err)
		svc := New(db, clock, ids, Config{}, testSteer{ids: ids}, nil)
		return db, svc
	}

	// Instance 1: create dossier and finish run 1 in sess-restart.
	db1, svc1 := openSvc()
	o, err := svc1.CreateObjective(ctx, owner, "Objective", 2)
	check(t, err)
	kr, err := svc1.CreateKeyResult(ctx, owner, o.ID, "Result")
	check(t, err)
	draft := newFixture(t).draft()
	draft.KRID = kr.ID
	d, err := svc1.CreateDossier(ctx, owner, draft)
	check(t, err)
	run1 := domain.Run{
		ID: "run-restart-1", DossierID: &d.ID, Role: domain.RunWorker, Runtime: "agy",
		NodeID: "node-alice", LeaseEpoch: 1, SessionID: "sess-restart", IntentRev: d.Intent.Rev,
		Cause: domain.RunCauseFirst, RouterStateVer: "r1", PolicyPackVer: "p1", QueuedAt: clock.at,
	}
	check(t, db1.Update(ctx, func(tx store.Tx) error {
		return tx.InsertRun(ctx, run1, domain.AuditRow{
			EventID: "ev-r1", Kind: domain.EventRunQueued, EntityKind: domain.EntityRun,
			EntityID: run1.ID, DossierID: &d.ID, Actor: owner, At: clock.at,
		})
	}))
	got1, err := svc1.RecordReceipt(ctx, actorFor(run1), RunReceipt{
		RunID: run1.ID, LeaseEpoch: 1, Outcome: domain.RunSucceeded,
		SessionID: "sess-restart", UsageScope: domain.UsageScopeSession,
		Tokens: ptr(int64(1200)), TokenParts: domain.TokenParts{Input: ptr(int64(1000)), Output: ptr(int64(200))},
	})
	check(t, err)
	equal(t, "run1 before restart", *got1.Tokens, int64(1200))
	check(t, db1.Close())

	// Simulate node and kernel restart: open fresh SQLite handle and kernel service.
	clock.at = clock.at.Add(2 * time.Minute)
	db2, svc2 := openSvc()
	defer db2.Close()
	run2 := domain.Run{
		ID: "run-restart-2", DossierID: &d.ID, Role: domain.RunWorker, Runtime: "agy",
		NodeID: "node-alice", LeaseEpoch: 1, SessionID: "sess-restart", IntentRev: d.Intent.Rev,
		Cause: domain.RunCauseRejected, RouterStateVer: "r1", PolicyPackVer: "p1", QueuedAt: clock.at,
	}
	check(t, db2.Update(ctx, func(tx store.Tx) error {
		return tx.InsertRun(ctx, run2, domain.AuditRow{
			EventID: "ev-r2", Kind: domain.EventRunQueued, EntityKind: domain.EntityRun,
			EntityID: run2.ID, DossierID: &d.ID, Actor: owner, At: clock.at,
		})
	}))
	got2, err := svc2.RecordReceipt(ctx, actorFor(run2), RunReceipt{
		RunID: run2.ID, LeaseEpoch: 1, Outcome: domain.RunSucceeded,
		SessionID: "sess-restart", UsageScope: domain.UsageScopeSession,
		Tokens: ptr(int64(1900)), TokenParts: domain.TokenParts{Input: ptr(int64(1500)), Output: ptr(int64(400))},
	})
	check(t, err)
	equal(t, "run2 after restart tokens", *got2.Tokens, int64(700))
	equal(t, "run2 after restart input", *got2.Input, int64(500))
	equal(t, "run2 after restart output", *got2.Output, int64(200))
	equal(t, "run2 cause persisted", got2.Cause, domain.RunCauseRejected)
}
