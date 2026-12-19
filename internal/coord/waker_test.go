package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var epoch = time.Date(2030, 6, 1, 12, 0, 0, 0, time.UTC)

const intentHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func testDossier(id, kr string) domain.Dossier {
	return domain.Dossier{
		ID: domain.ID(id), KRID: domain.ID(kr), Owner: "owner-1", Rev: 3,
		Intent: domain.Intent{
			IntentDraft: domain.IntentDraft{
				Goal: "ship the slice",
				Acceptance: []domain.Check{{
					ID: "check-1", Kind: domain.CheckProbe, Spec: "exit 0", Required: true,
				}},
			},
			Rev: 2, SHA256: intentHash,
		},
		Weight: domain.WeightStandard, State: domain.DossierOpen, WaitingOn: domain.WaitNone,
		PolicyPackVer: coordinatorPolicy,
		CreatedBy:     domain.Principal{ID: "human-1", Kind: domain.PrincipalHuman},
		CreatedAt:     epoch, LastEventAt: epoch,
	}
}

type seqIDs struct{ n int }

func (s *seqIDs) NewID() domain.ID {
	s.n++
	return domain.ID(fmt.Sprintf("id-%04d", s.n))
}

type harness struct {
	t   *testing.T
	db  *ledger
	ids *seqIDs
	w   Waker
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ids := &seqIDs{}
	return &harness{t: t, db: openLedger(t), ids: ids, w: New(ids)}
}

func (h *harness) ctx() context.Context { return h.t.Context() }

func (h *harness) finishRun(run domain.Run, at time.Time) {
	h.do(func(tx *ledgerTx) error {
		if _, err := tx.tx.ExecContext(h.ctx(), `UPDATE runs SET ended_at = ?, outcome = ? WHERE id = ?`, at.UnixMicro(), domain.RunSucceeded, run.ID); err != nil {
			return err
		}
		_, err := FinishRun(h.ctx(), tx, h.ids, run, at, "coordinator_completed")
		return err
	})
}

func (h *harness) do(fn func(*ledgerTx) error) {
	h.t.Helper()
	if err := h.db.transact(h.ctx(), fn); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) save(dossiers ...domain.Dossier) {
	h.t.Helper()
	h.do(func(tx *ledgerTx) error {
		for _, dossier := range dossiers {
			if err := tx.putDossier(h.ctx(), dossier); err != nil {
				return err
			}
		}
		return nil
	})
}

func (h *harness) dossier(id domain.ID) domain.Dossier {
	h.t.Helper()
	var dossier domain.Dossier
	h.do(func(tx *ledgerTx) error {
		var err error
		dossier, err = tx.Dossier(h.ctx(), id)
		return err
	})
	return dossier
}

func (h *harness) note(id domain.ID, cause domain.WakeCause, detail string, at time.Time) NoteResult {
	h.t.Helper()
	var result NoteResult
	h.do(func(tx *ledgerTx) error {
		var err error
		result, err = h.w.NoteTrigger(h.ctx(), tx, TriggerRequest{
			DossierID: id, Cause: cause, Detail: detail, Now: at,
		})
		return err
	})
	return result
}

func (h *harness) close(shard string, at time.Time) CloseWindowResult {
	h.t.Helper()
	var result CloseWindowResult
	h.do(func(tx *ledgerTx) error {
		var err error
		result, err = h.w.CloseWindow(h.ctx(), tx, shard, at)
		return err
	})
	return result
}

func (h *harness) decide(life Lifecycle, run domain.Run, decision domain.CoordinatorDecision, at time.Time) ApplyResult {
	h.t.Helper()
	var result ApplyResult
	h.do(func(tx *ledgerTx) error {
		var err error
		result, err = h.w.ApplyDecision(h.ctx(), tx, life, run, decision, at)
		return err
	})
	return result
}

func (h *harness) triggers(shard string, pendingOnly bool) []domain.WakeTrigger {
	h.t.Helper()
	var triggers []domain.WakeTrigger
	h.do(func(tx *ledgerTx) error {
		var err error
		triggers, err = tx.WakeTriggers(h.ctx(), shard, pendingOnly)
		return err
	})
	return triggers
}

func (h *harness) lock(key string) (domain.ShardLock, bool) {
	h.t.Helper()
	var lock domain.ShardLock
	var found bool
	h.do(func(tx *ledgerTx) error {
		var err error
		lock, err = tx.ShardLock(h.ctx(), key)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	return lock, found
}

func (h *harness) events() []domain.AuditRow {
	h.t.Helper()
	var events []domain.AuditRow
	h.do(func(tx *ledgerTx) error {
		var err error
		events, err = tx.Audit(h.ctx(), store.AuditFilter{})
		return err
	})
	return events
}

func (h *harness) outbox() []domain.OutboxRow {
	h.t.Helper()
	var rows []domain.OutboxRow
	h.do(func(tx *ledgerTx) error {
		var err error
		rows, err = tx.Outbox(h.ctx(), 0, 100000)
		return err
	})
	return rows
}

func (h *harness) run(id domain.ID) domain.Run {
	h.t.Helper()
	var run domain.Run
	h.do(func(tx *ledgerTx) error {
		var err error
		run, err = tx.Run(h.ctx(), id)
		return err
	})
	return run
}

func (h *harness) seedRuns(shard string, started ...time.Time) {
	h.t.Helper()
	h.do(func(tx *ledgerTx) error {
		for i, at := range started {
			if err := seedCoordinatorRun(h.ctx(), tx, domain.ID(fmt.Sprintf("seed-run-%s-%d", shard, i)), shard, at); err != nil {
				return err
			}
		}
		return nil
	})
}

func seedCoordinatorRun(ctx context.Context, tx *ledgerTx, id domain.ID, shard string, started time.Time) error {
	tier := string(domain.TierStrong)
	provenance := domain.RunFromScheduled
	return insertRun(ctx, tx.tx, domain.Run{
		ID: id, Role: domain.RunCoordinator, ModelTier: &tier, NodeID: "",
		ShardKey: shard, RouterStateVer: coordinatorRouter, PolicyPackVer: coordinatorPolicy,
		Provenance: &provenance, StartedAt: started,
		EndedAt: &started, Outcome: new(domain.RunSucceeded),
	})
}

func seedConsumed(ctx context.Context, tx *ledgerTx, id, shard string, dossier domain.ID, rev domain.Revision, run domain.ID, at time.Time) error {
	_, err := tx.tx.ExecContext(ctx, `INSERT INTO wake_triggers
		(id, shard_key, dossier_id, intent_rev, cause, detail, created_at, consumed_by_run_id, consumed_at)
		VALUES (?, ?, ?, ?, 'coordination', 'seed', ?, ?, ?)`,
		id, shard, dossier, rev, at.UnixMicro(), run, at.UnixMicro())
	return err
}

type recordingLife struct {
	calls int
	last  domain.CoordinatorDecision
	err   error
	bump  bool
}

func (l *recordingLife) ApplyCoordinatorEffect(ctx context.Context, tx store.Tx, _ domain.Run, dossier domain.Dossier, decision domain.CoordinatorDecision, _ time.Time) (domain.Dossier, *domain.Attempt, error) {
	l.calls++
	l.last = decision
	if l.err != nil {
		return domain.Dossier{}, nil, l.err
	}
	if l.bump {
		dossier.Rev++
		if err := tx.(*ledgerTx).putDossier(ctx, dossier); err != nil {
			return domain.Dossier{}, nil, err
		}
	}
	attempt := &domain.Attempt{
		AttemptNo: len(dossier.Attempts) + 1, IntentRev: dossier.Intent.Rev, Approach: decision.Brief,
		LearnedHypothesis: decision.Hypothesis, DecidedBy: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel},
		RouterStateVer: coordinatorRouter, PolicyPackVer: coordinatorPolicy,
	}
	if decision.FailureClass != "" {
		class := decision.FailureClass
		attempt.FailureClass = &class
		attempt.CountsAgainstBudget = class.ConsumesBudget()
	}
	return dossier, attempt, nil
}

func decisionFor(dossier domain.Dossier, action domain.CoordinatorAction) domain.CoordinatorDecision {
	return domain.CoordinatorDecision{
		DossierID: dossier.ID, Decision: action, Brief: "adjust the approach", BaseRev: dossier.Rev,
		FailureClass: domain.FailureWrongApproach, Hypothesis: "the check targeted the wrong layer",
	}
}

func assertCoordinatorRun(t *testing.T, run domain.Run, shard string, at time.Time) {
	t.Helper()
	if run.Role != domain.RunCoordinator || run.Runtime != "" || run.Model != nil || run.NodeID != "" || run.LeaseEpoch != 0 {
		t.Fatalf("coordinator run identity = %+v", run)
	}
	if run.DossierID != nil || run.IntentRev != 0 || run.SessionID != "" || run.PoolID != "" || run.WorktreePath != "" {
		t.Fatalf("coordinator run linkage = %+v", run)
	}
	if run.ReservedCost != 0 || run.Outcome != nil || run.EndedAt != nil || run.Tokens != nil || run.Cost != nil {
		t.Fatalf("coordinator run accounting = %+v", run)
	}
	if run.ModelTier == nil || *run.ModelTier != string(domain.TierMid) {
		t.Fatalf("model tier = %v", run.ModelTier)
	}
	if run.ShardKey != shard || run.RouterStateVer != coordinatorRouter || run.PolicyPackVer != coordinatorPolicy {
		t.Fatalf("routing = %+v", run)
	}
	if run.Provenance == nil || *run.Provenance != domain.RunFromScheduled || !run.StartedAt.Equal(at) {
		t.Fatalf("provenance = %v started = %s", run.Provenance, run.StartedAt)
	}
}

func countKind(events []domain.AuditRow, kind domain.EventKind) int {
	n := 0
	for _, event := range events {
		if event.Kind == kind {
			n++
		}
	}
	return n
}

func reasons(events []domain.AuditRow, kind domain.EventKind) []string {
	var out []string
	for _, event := range events {
		if event.Kind == kind {
			out = append(out, event.Detail.ReasonCode)
		}
	}
	return out
}

func triggerByID(triggers []domain.WakeTrigger, id domain.ID) domain.WakeTrigger {
	for _, trigger := range triggers {
		if trigger.ID == id {
			return trigger
		}
	}
	return domain.WakeTrigger{}
}

func TestCoalesceWindowAndRunShape(t *testing.T) {
	h := newHarness(t)
	dossier := testDossier("d-1", "kr-1")
	class := domain.FailureWrongApproach
	dossier.Attempts = []domain.Attempt{{
		AttemptNo: 1, IntentRev: 2, Approach: "first cut", FailureClass: &class,
		LearnedHypothesis: "layer was wrong", CountsAgainstBudget: true,
	}}
	h.save(dossier)

	first := h.note(dossier.ID, domain.WakeAcceptanceFailure, "probe failed", epoch)
	second := h.note(dossier.ID, domain.WakeReviewBlock, "review blocked", epoch.Add(30*time.Second))
	if first.ShardKey != "KR:kr-1" || second.ShardKey != first.ShardKey || first.Trigger == nil || second.Trigger == nil {
		t.Fatalf("notes = %+v %+v", first, second)
	}
	if first.Trigger.ID != "id-0001" || second.Trigger.ID != "id-0003" {
		t.Fatalf("trigger ids = %s %s", first.Trigger.ID, second.Trigger.ID)
	}
	early := h.close("KR:kr-1", epoch.Add(59*time.Second))
	if !early.Deferred || early.Reason != ReasonCoalesceWindow || len(early.Packs) != 0 || len(early.QueuedRuns) != 0 {
		t.Fatalf("early close = %+v", early)
	}
	if len(h.triggers("KR:kr-1", true)) != 2 {
		t.Fatal("early close consumed triggers")
	}

	closedAt := epoch.Add(CoalesceWindow)
	closed := h.close("KR:kr-1", closedAt)
	if closed.Deferred || closed.ShardKey != "KR:kr-1" || closed.ShardEpoch != 1 || len(closed.Packs) != 1 || len(closed.QueuedRuns) != 1 {
		t.Fatalf("close = %+v", closed)
	}
	pack := closed.Packs[0]
	if pack.ShardEpoch != 1 || pack.FromCursor != 0 || pack.ThroughCursor != 2 || pack.EstimatedTokens <= 0 {
		t.Fatalf("pack cursors = %+v", pack)
	}
	if len(pack.Triggers) != 2 || pack.Triggers[0].ID != "id-0001" || pack.Triggers[1].ID != "id-0003" {
		t.Fatalf("pack triggers = %+v", pack.Triggers)
	}
	if pack.Triggers[0].ConsumedByRunID == nil || *pack.Triggers[0].ConsumedByRunID != "id-0005" {
		t.Fatalf("consumed by = %+v", pack.Triggers[0])
	}
	if len(pack.Triggered) != 1 || pack.Triggered[0].Dossier.ID != dossier.ID || len(pack.Triggered[0].Dossier.Attempts) != 1 {
		t.Fatalf("triggered = %+v", pack.Triggered)
	}
	if len(pack.DirectDeps) != 0 {
		t.Fatalf("deps = %+v", pack.DirectDeps)
	}
	run := closed.QueuedRuns[0]
	if run.ID != "id-0005" {
		t.Fatalf("run id = %s", run.ID)
	}
	assertCoordinatorRun(t, run, "KR:kr-1", closedAt)
	stored := h.run(run.ID)
	assertCoordinatorRun(t, stored, "KR:kr-1", closedAt)

	lock, found := h.lock("KR:kr-1")
	if !found || lock.Epoch != 1 || lock.HolderRunID == nil || *lock.HolderRunID != run.ID || lock.Buckets != 1 || lock.UnderMergeSince != nil {
		t.Fatalf("lock = %+v found %v", lock, found)
	}
	if lock.LeaseExpiresAt == nil || !lock.LeaseExpiresAt.Equal(closedAt.Add(ShardLeaseTTL)) {
		t.Fatalf("lease = %v", lock.LeaseExpiresAt)
	}
	if len(h.triggers("KR:kr-1", true)) != 0 {
		t.Fatal("triggers still pending")
	}

	events := h.events()
	wantKinds := []domain.EventKind{
		domain.EventL2WakeRequested, domain.EventL2WakeRequested,
		domain.EventRunQueued, domain.EventL2Woken, domain.EventShardLocked,
	}
	if len(events) != len(wantKinds) {
		t.Fatalf("events = %+v", events)
	}
	for i, kind := range wantKinds {
		if events[i].Kind != kind || events[i].Actor != (domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}) || !events[i].At.Equal(eventTime(i, closedAt)) {
			t.Fatalf("event %d = %+v", i, events[i])
		}
		if events[i].DossierRev != nil {
			t.Fatalf("event %d writes a dossier revision", i)
		}
	}
	if events[0].EventID != "id-0002" || events[1].EventID != "id-0004" || events[2].EventID != "id-0006" || events[3].EventID != "id-0007" || events[4].EventID != "id-0008" {
		t.Fatalf("event ids = %s %s %s %s %s", events[0].EventID, events[1].EventID, events[2].EventID, events[3].EventID, events[4].EventID)
	}
	if events[0].Detail.ReasonCode != string(domain.WakeAcceptanceFailure) || events[0].EntityID != "id-0001" || events[0].DossierID == nil {
		t.Fatalf("first wake event = %+v", events[0])
	}
	if events[3].Detail.ReasonCode != "epoch=1 from=0 through=2" || len(events[3].Detail.RelatedIDs) != 2 {
		t.Fatalf("woken = %+v", events[3])
	}
	if events[4].Detail.ReasonCode != "acquired" || len(events[4].Detail.RelatedIDs) != 1 || events[4].Detail.RelatedIDs[0] != run.ID {
		t.Fatalf("lock event = %+v", events[4])
	}
	if h.dossier(dossier.ID).Rev != 3 {
		t.Fatal("close mutated the dossier")
	}
}

func eventTime(index int, closedAt time.Time) time.Time {
	switch index {
	case 0:
		return epoch
	case 1:
		return epoch.Add(30 * time.Second)
	default:
		return closedAt
	}
}

func TestCoalesceBoundary(t *testing.T) {
	tests := []struct {
		name   string
		delay  time.Duration
		closed bool
	}{
		{name: "one microsecond early", delay: CoalesceWindow - time.Microsecond, closed: false},
		{name: "nanoseconds inside the last microsecond stay open", delay: CoalesceWindow - 500*time.Nanosecond, closed: false},
		{name: "exact window", delay: CoalesceWindow, closed: true},
		{name: "nanoseconds past the boundary truncate onto it", delay: CoalesceWindow + 500*time.Nanosecond, closed: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			h := newHarness(t)
			dossier := testDossier("d-1", "kr-1")
			h.save(dossier)
			h.note(dossier.ID, domain.WakeInconclusive, "verifier inconclusive", epoch)
			result := h.close("KR:kr-1", epoch.Add(test.delay))
			if test.closed {
				if result.Deferred || len(result.QueuedRuns) != 1 {
					t.Fatalf("close = %+v", result)
				}
				return
			}
			if !result.Deferred || result.Reason != ReasonCoalesceWindow || len(result.QueuedRuns) != 0 {
				t.Fatalf("close = %+v", result)
			}
		})
	}
}

func TestShardLockEpochAndLease(t *testing.T) {
	h := newHarness(t)
	dossier := testDossier("d-1", "kr-1")
	h.save(dossier)
	h.note(dossier.ID, domain.WakeCoordination, "needs a peer", epoch)
	firstAt := epoch.Add(CoalesceWindow)
	first := h.close("KR:kr-1", firstAt)
	if len(first.QueuedRuns) != 1 || first.ShardEpoch != 1 {
		t.Fatalf("first close = %+v", first)
	}
	h.note(dossier.ID, domain.WakeL3Request, "ask again", firstAt)

	held := h.close("KR:kr-1", firstAt.Add(ShardLeaseTTL-time.Microsecond))
	if !held.Deferred || held.Reason != ReasonShardLocked || held.ShardEpoch != 1 || len(held.Packs) != 0 {
		t.Fatalf("held close = %+v", held)
	}
	if len(h.triggers("KR:kr-1", true)) != 1 {
		t.Fatal("held close consumed the second trigger")
	}

	freeAt := firstAt.Add(ShardLeaseTTL)
	stillQueued := h.close("KR:kr-1", freeAt)
	if !stillQueued.Deferred || stillQueued.Reason != ReasonShardLocked || stillQueued.ShardEpoch != 1 {
		t.Fatalf("queue dwell expired the shard owner: %+v", stillQueued)
	}
	var calls recordingLife
	if res := h.decide(&calls, first.QueuedRuns[0], decisionFor(dossier, domain.CoordPatch), freeAt); !res.Applied {
		t.Fatalf("queued wake lost its shard epoch: %+v", res)
	}
	h.finishRun(first.QueuedRuns[0], freeAt)
	second := h.close("KR:kr-1", freeAt)
	if second.Deferred || second.ShardEpoch != 2 || len(second.QueuedRuns) != 1 {
		t.Fatalf("second close = %+v", second)
	}
	if second.Packs[0].ShardEpoch != 2 || second.Packs[0].FromCursor == 0 {
		t.Fatalf("second pack = %+v", second.Packs[0])
	}
	lock, found := h.lock("KR:kr-1")
	if !found || lock.Epoch != 2 || lock.HolderRunID == nil || *lock.HolderRunID != second.QueuedRuns[0].ID {
		t.Fatalf("lock = %+v", lock)
	}
	if !lock.LeaseExpiresAt.Equal(freeAt.Add(ShardLeaseTTL)) {
		t.Fatalf("lease = %s", lock.LeaseExpiresAt)
	}

	life := &recordingLife{bump: true}
	before := len(h.events())
	_, err := func() (ApplyResult, error) {
		var result ApplyResult
		err := h.db.transact(h.ctx(), func(tx *ledgerTx) error {
			var callErr error
			result, callErr = h.w.ApplyDecision(h.ctx(), tx, life, first.QueuedRuns[0], decisionFor(dossier, domain.CoordPatch), freeAt)
			return callErr
		})
		return result, err
	}()
	if !errors.Is(err, ErrStaleShardEpoch) || life.calls != 0 || len(h.events()) != before {
		t.Fatalf("stale apply err = %v calls = %d events = %d", err, life.calls, len(h.events()))
	}
	if h.dossier(dossier.ID).Rev != 3 {
		t.Fatal("stale epoch wrote the dossier")
	}
}

func TestContextPackSplitDepsAndSteers(t *testing.T) {
	h := newHarness(t)
	small := testDossier("d-root", "kr-pack")
	depA := testDossier("dep-a", "kr-pack")
	depB := testDossier("dep-b", "kr-pack")
	transitive := testDossier("dep-c", "kr-pack")
	depB.DependsOn = []domain.ID{transitive.ID}
	small.DependsOn = []domain.ID{"", small.ID, depB.ID, depA.ID, depA.ID, "missing-dep"}
	h.save(small, depA, depB, transitive)
	earlier := epoch
	same := epoch.Add(time.Second)
	h.do(func(tx *ledgerTx) error {
		for _, steer := range []domain.Steer{
			{ID: "steer-late", DossierID: small.ID, CreatedAt: same},
			{ID: "steer-b", DossierID: small.ID, CreatedAt: earlier},
			{ID: "steer-a", DossierID: small.ID, CreatedAt: earlier},
			{ID: "steer-dep", DossierID: depA.ID, CreatedAt: earlier},
		} {
			if err := tx.putSteer(h.ctx(), steer); err != nil {
				return err
			}
		}
		return nil
	})
	h.note(small.ID, domain.WakeCoordination, "root < \n \t 😀", epoch)
	h.note(depB.ID, domain.WakeCoordination, "same pack dep", epoch)
	closed := h.close("KR:kr-pack", epoch.Add(CoalesceWindow))
	if len(closed.Packs) != 1 {
		t.Fatalf("packs = %d", len(closed.Packs))
	}
	pack := closed.Packs[0]
	var persisted ContextPack
	for _, ev := range h.events() {
		if ev.Kind == domain.EventRunQueued && ev.EntityID == closed.QueuedRuns[0].ID {
			for _, change := range ev.Detail.Changes {
				if change.Field == "brief" {
					var brief string
					if err := json.Unmarshal(change.After, &brief); err != nil {
						t.Fatal(err)
					}
					if err := json.Unmarshal([]byte(brief), &persisted); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
	if len(persisted.Triggered) != 2 || len(persisted.DirectDeps) != 2 || persisted.ShardEpoch != pack.ShardEpoch {
		t.Fatalf("queued coordinator brief lost its scoped pack: %+v", persisted)
	}
	assertPackSize(t, pack)
	if len(pack.Triggered) != 2 || pack.Triggered[0].Dossier.ID != small.ID || pack.Triggered[1].Dossier.ID != depB.ID {
		t.Fatalf("triggered order = %+v", pack.Triggered)
	}
	if len(pack.DirectDeps) != 2 || pack.DirectDeps[0].ID != depA.ID || pack.DirectDeps[1].ID != transitive.ID {
		t.Fatalf("deps = %+v", pack.DirectDeps)
	}
	steers := pack.Triggered[0].OpenSteers
	got := []domain.ID{steers[0].ID, steers[1].ID, steers[2].ID}
	want := []domain.ID{"steer-a", "steer-b", "steer-late"}
	if len(steers) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("steers = %+v", steers)
	}

	left := testDossier("d-a", "kr-size")
	right := testDossier("d-b", "kr-size")
	medium := strings.Repeat("a", DefaultContextCapTokens*3)
	left.Approach, right.Approach = medium, medium
	h.save(left, right)
	h.note(right.ID, domain.WakeAcceptanceFailure, "right", epoch)
	h.note(left.ID, domain.WakeAcceptanceFailure, "left", epoch)
	split := h.close("KR:kr-size", epoch.Add(CoalesceWindow))
	if len(split.Packs) != 2 || len(split.QueuedRuns) != 2 || split.ShardEpoch != 1 {
		t.Fatalf("split = %+v", split)
	}
	if split.Packs[0].FromCursor != split.Packs[1].FromCursor || split.Packs[0].ThroughCursor != split.Packs[1].ThroughCursor {
		t.Fatalf("cursor range diverged: %+v %+v", split.Packs[0], split.Packs[1])
	}
	if split.Packs[0].ShardEpoch != 1 || split.Packs[1].ShardEpoch != 1 {
		t.Fatalf("epochs = %d %d", split.Packs[0].ShardEpoch, split.Packs[1].ShardEpoch)
	}
	if len(split.Packs[0].Triggered) != 1 || split.Packs[0].Triggered[0].Dossier.ID != left.ID {
		t.Fatalf("first pack = %+v", split.Packs[0].Triggered)
	}
	if len(split.Packs[1].Triggered) != 1 || split.Packs[1].Triggered[0].Dossier.ID != right.ID {
		t.Fatalf("second pack = %+v", split.Packs[1].Triggered)
	}
	if len(split.Packs[0].DirectDeps) != 0 || len(split.Packs[1].DirectDeps) != 0 {
		t.Fatalf("unexpected deps = %+v %+v", split.Packs[0].DirectDeps, split.Packs[1].DirectDeps)
	}
	for _, pack := range split.Packs {
		assertPackSize(t, pack)
	}
	if split.Packs[0].EstimatedTokens > DefaultContextCapTokens || split.Packs[1].EstimatedTokens > DefaultContextCapTokens {
		t.Fatalf("medium packs exceeded the cap: %d %d", split.Packs[0].EstimatedTokens, split.Packs[1].EstimatedTokens)
	}
	holder, found := h.lock("KR:kr-size")
	if !found || holder.HolderRunID == nil || *holder.HolderRunID != split.QueuedRuns[1].ID {
		t.Fatalf("holder = %+v", holder)
	}

	hugeText := medium + medium
	parent := testDossier("d-parent", "kr-huge")
	child := testDossier("d-child", "kr-huge")
	parent.Approach, child.Approach = hugeText, hugeText
	parent.DependsOn = []domain.ID{child.ID}
	h.save(parent, child)
	h.note(child.ID, domain.WakeAcceptanceFailure, "child", epoch)
	h.note(parent.ID, domain.WakeAcceptanceFailure, "parent", epoch)
	hugeClose := h.close("KR:kr-huge", epoch.Add(CoalesceWindow))
	if len(hugeClose.Packs) != 2 {
		t.Fatalf("huge packs = %d", len(hugeClose.Packs))
	}
	if len(hugeClose.Packs[0].Triggered) != 1 || hugeClose.Packs[0].Triggered[0].Dossier.ID != child.ID {
		t.Fatalf("huge order = %+v", hugeClose.Packs[0].Triggered)
	}
	if len(hugeClose.Packs[1].DirectDeps) != 1 || hugeClose.Packs[1].DirectDeps[0].ID != child.ID {
		t.Fatalf("cross-pack dep = %+v", hugeClose.Packs[1].DirectDeps)
	}
	for _, pack := range hugeClose.Packs {
		assertPackSize(t, pack)
	}
	if hugeClose.Packs[0].EstimatedTokens <= DefaultContextCapTokens || hugeClose.Packs[1].EstimatedTokens <= DefaultContextCapTokens {
		t.Fatalf("huge tokens = %d %d", hugeClose.Packs[0].EstimatedTokens, hugeClose.Packs[1].EstimatedTokens)
	}

	againAt := epoch.Add(time.Hour)
	for i, run := range split.QueuedRuns {
		h.decide(&recordingLife{}, run, decisionFor(split.Packs[i].Triggered[0].Dossier, domain.CoordPatch), againAt)
		h.finishRun(run, againAt)
	}
	againLeft := h.note(left.ID, domain.WakeAcceptanceFailure, "again left", againAt)
	againRight := h.note(right.ID, domain.WakeAcceptanceFailure, "again right", againAt)
	h.seedRuns("KR:kr-size", repeatAt(againAt, 5)...)
	partialAt := againAt.Add(CoalesceWindow)
	partial := h.close("KR:kr-size", partialAt)
	if len(partial.Packs) != 1 || len(partial.QueuedRuns) != 1 || partial.Packs[0].Triggered[0].Dossier.ID != left.ID {
		t.Fatalf("partial = %+v", partial)
	}
	pending := h.triggers("KR:kr-size", true)
	if len(pending) != 1 || pending[0].ID != againRight.Trigger.ID || againLeft.Trigger == nil {
		t.Fatalf("leftover = %+v", pending)
	}
}

func repeatAt(at time.Time, n int) []time.Time {
	out := make([]time.Time, n)
	for i := range out {
		out[i] = at
	}
	return out
}

func assertPackSize(t *testing.T, pack ContextPack) {
	t.Helper()
	payload := struct {
		Dossiers       []DossierContext `json:"dossiers"`
		Dependencies   []domain.Dossier `json:"dependencies"`
		TriggerDetails []string         `json:"trigger_details"`
	}{
		Dossiers:     pack.Triggered,
		Dependencies: append([]domain.Dossier{}, pack.DirectDeps...),
	}
	for _, trigger := range pack.Triggers {
		payload.TriggerDetails = append(payload.TriggerDetails, trigger.Detail)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	want := (len(raw) + bytesPerToken - 1) / bytesPerToken
	if pack.EstimatedTokens != want {
		t.Fatalf("pack size = %d tokens, want %d", pack.EstimatedTokens, want)
	}
}

func TestWakeBudget(t *testing.T) {
	h := newHarness(t)
	primary := testDossier("d-a", "kr-1")
	sibling := testDossier("d-b", "kr-1")
	h.save(primary, sibling)
	life := &recordingLife{bump: true}
	for window := 0; window < MaxWakesPerDossierRev; window++ {
		at := epoch.Add(time.Duration(window) * time.Hour)
		for n := 0; n < 3; n++ {
			noted := h.note(primary.ID, domain.WakeAcceptanceFailure, fmt.Sprintf("w%d-%d", window, n), at.Add(time.Duration(n)*time.Second))
			if noted.EscalatedToL3 || noted.Trigger == nil {
				t.Fatalf("window %d note %d = %+v", window, n, noted)
			}
		}
		closed := h.close("KR:kr-1", at.Add(CoalesceWindow))
		if len(closed.QueuedRuns) != 1 || len(closed.Packs) != 1 || len(closed.Packs[0].Triggers) != 3 {
			t.Fatalf("window %d close = %+v", window, closed)
		}
		current := h.dossier(primary.ID)
		applied := h.decide(life, closed.QueuedRuns[0], decisionFor(current, domain.CoordPatch), at.Add(CoalesceWindow))
		if !applied.Applied || applied.RequeuedRun != nil || applied.EscalatedToL3 {
			t.Fatalf("window %d apply = %+v", window, applied)
		}
		h.finishRun(closed.QueuedRuns[0], at.Add(CoalesceWindow))
	}
	if life.calls != MaxWakesPerDossierRev {
		t.Fatalf("lifecycle calls = %d", life.calls)
	}

	// The budget is now spent, but L0 grants one automatic extra wake for this intent_rev
	// instead of escalating: the third window still wakes L2 normally, with the grant recorded
	// in the audit trail.
	extraAt := epoch.Add(2 * time.Hour)
	extraNote := h.note(primary.ID, domain.WakeAcceptanceFailure, "extra wake", extraAt)
	if extraNote.EscalatedToL3 || extraNote.Trigger == nil {
		t.Fatalf("automatic extra wake note = %+v", extraNote)
	}
	grants := 0
	for _, event := range h.events() {
		if event.Kind != domain.EventL2WakeBudgetAutoRetried {
			continue
		}
		grants++
		if event.EntityID != primary.ID || event.Detail.ReasonCode != autoWakeRetryReason(primary.Intent.Rev) {
			t.Fatalf("auto-retry grant event = %+v", event)
		}
	}
	if grants != 1 {
		t.Fatalf("auto-retry grants = %d, want 1", grants)
	}
	extraClosed := h.close("KR:kr-1", extraAt.Add(CoalesceWindow))
	if len(extraClosed.QueuedRuns) != 1 || len(extraClosed.Packs) != 1 || len(extraClosed.Packs[0].Triggers) != 1 {
		t.Fatalf("extra window close = %+v", extraClosed)
	}
	extraCurrent := h.dossier(primary.ID)
	extraApplied := h.decide(life, extraClosed.QueuedRuns[0], decisionFor(extraCurrent, domain.CoordPatch), extraAt.Add(CoalesceWindow))
	if !extraApplied.Applied || extraApplied.RequeuedRun != nil || extraApplied.EscalatedToL3 {
		t.Fatalf("extra window apply = %+v", extraApplied)
	}
	h.finishRun(extraClosed.QueuedRuns[0], extraAt.Add(CoalesceWindow))
	if life.calls != MaxWakesPerDossierRev+1 {
		t.Fatalf("lifecycle calls after automatic extra wake = %d", life.calls)
	}

	// The extra wake is now also spent: the next would-be wake escalates to L3.
	blockedAt := epoch.Add(3 * time.Hour)
	blocked := h.note(primary.ID, domain.WakeAcceptanceFailure, "fourth wake", blockedAt)
	if !blocked.EscalatedToL3 || blocked.Reason != ReasonWakeBudget || blocked.Trigger != nil || blocked.ShardRateLimited {
		t.Fatalf("escalation = %+v", blocked)
	}
	if len(h.triggers("", true)) != 0 {
		t.Fatal("escalation left a pending trigger")
	}
	if h.dossier(primary.ID).Rev != 6 || h.dossier(primary.ID).WaitingOn != domain.WaitNone || h.dossier(primary.ID).State != domain.DossierOpen {
		t.Fatalf("escalation mutated dossier %+v", h.dossier(primary.ID))
	}
	escalations := 0
	for _, event := range h.events() {
		if event.Kind != domain.EventL3Escalated {
			continue
		}
		escalations++
		if event.Detail.ReasonCode != ReasonWakeBudget || event.EntityID != primary.ID || event.DossierRev != nil {
			t.Fatalf("escalation event = %+v", event)
		}
	}
	if escalations != 1 {
		t.Fatalf("escalations = %d", escalations)
	}

	current := h.dossier(primary.ID)
	current.Intent.Rev = 3
	h.save(current)
	reset := h.note(primary.ID, domain.WakeInconclusive, "new intent", blockedAt)
	if reset.EscalatedToL3 || reset.Trigger == nil || reset.Trigger.IntentRev != 3 {
		t.Fatalf("intent reset = %+v", reset)
	}
	siblingNote := h.note(sibling.ID, domain.WakeReviewBlock, "other dossier", blockedAt)
	if siblingNote.EscalatedToL3 || siblingNote.ShardKey != "KR:kr-1" {
		t.Fatalf("sibling = %+v", siblingNote)
	}

	admitted := newHarness(t)
	late := testDossier("d-late", "kr-late")
	admitted.save(late)
	pending := admitted.note(late.ID, domain.WakeCoordination, "admitted", epoch)
	admitted.do(func(tx *ledgerTx) error {
		for i := 0; i < MaxWakesPerDossierRev; i++ {
			runID := domain.ID(fmt.Sprintf("seed-wake-%d", i))
			if err := seedCoordinatorRun(admitted.ctx(), tx, runID, "KR:kr-late", epoch.Add(-time.Minute)); err != nil {
				return err
			}
			if err := seedConsumed(admitted.ctx(), tx, fmt.Sprintf("seed-trigger-%d", i), "KR:kr-late", late.ID, late.Intent.Rev, runID, epoch.Add(-time.Minute)); err != nil {
				return err
			}
		}
		return nil
	})
	closed := admitted.close("KR:kr-late", epoch.Add(CoalesceWindow))
	if len(closed.Packs) != 1 || closed.Packs[0].Triggers[0].ID != pending.Trigger.ID {
		t.Fatalf("admitted close = %+v", closed)
	}
	// The budget is filled, but this is the first exhaustion for late's intent_rev: L0 grants
	// the automatic extra wake instead of escalating.
	later := admitted.note(late.ID, domain.WakeCoordination, "after the budget filled", epoch.Add(CoalesceWindow))
	if later.EscalatedToL3 || later.Trigger == nil {
		t.Fatalf("post-close note = %+v", later)
	}

	// The extra wake is now also spent (the grant for this intent_rev already happened): the
	// next would-be wake escalates.
	again := admitted.note(late.ID, domain.WakeCoordination, "after the extra wake too", epoch.Add(CoalesceWindow))
	if !again.EscalatedToL3 || again.Trigger != nil {
		t.Fatalf("post-extra note = %+v", again)
	}
}

func TestShardHourlyBudget(t *testing.T) {
	t.Run("exact hour boundary", func(t *testing.T) {
		h := newHarness(t)
		dossier := testDossier("d-1", "kr-1")
		h.save(dossier)
		now := epoch
		starts := []time.Time{now.Add(-time.Hour)}
		for i := 0; i < MaxWakesPerShardHour-1; i++ {
			starts = append(starts, now.Add(-30*time.Minute))
		}
		h.seedRuns("KR:kr-1", starts...)
		noted := h.note(dossier.ID, domain.WakeAcceptanceFailure, "inside", now)
		if noted.ShardRateLimited || noted.Trigger == nil {
			t.Fatalf("boundary note = %+v", noted)
		}
		h.do(func(tx *ledgerTx) error {
			return seedCoordinatorRun(h.ctx(), tx, "seed-inside", "KR:kr-1", now.Add(-time.Minute))
		})
		limited := h.note(dossier.ID, domain.WakeAcceptanceFailure, "limited", now)
		if !limited.ShardRateLimited || limited.Reason != ReasonShardHourlyBudget || limited.Trigger == nil || limited.EscalatedToL3 {
			t.Fatalf("limited note = %+v", limited)
		}
		if countKind(h.events(), domain.EventL2BudgetExhausted) != 0 {
			t.Fatal("note emitted budget exhaustion")
		}
		closed := h.close("KR:kr-1", now.Add(CoalesceWindow))
		if !closed.Deferred || closed.Reason != ReasonShardHourlyBudget || len(closed.Packs) != 0 {
			t.Fatalf("exhausted close = %+v", closed)
		}
		if countKind(h.events(), domain.EventL2BudgetExhausted) != 1 {
			t.Fatal("close did not emit one budget event")
		}
		again := h.close("KR:kr-1", now.Add(CoalesceWindow+time.Second))
		if !again.Deferred || countKind(h.events(), domain.EventL2BudgetExhausted) != 2 {
			t.Fatalf("repeat close = %+v events = %d", again, countKind(h.events(), domain.EventL2BudgetExhausted))
		}
		pending := h.triggers("KR:kr-1", true)
		if len(pending) != 2 {
			t.Fatalf("pending = %d", len(pending))
		}
	})

	t.Run("budget frees after an hour", func(t *testing.T) {
		h := newHarness(t)
		dossier := testDossier("d-1", "kr-1")
		h.save(dossier)
		var starts []time.Time
		for i := 0; i < MaxWakesPerShardHour; i++ {
			starts = append(starts, epoch.Add(time.Duration(i)*time.Minute))
		}
		h.seedRuns("KR:kr-1", starts...)
		noted := h.note(dossier.ID, domain.WakeAcceptanceFailure, "queued while full", epoch.Add(6*time.Minute))
		if !noted.ShardRateLimited {
			t.Fatal("expected the hourly limit")
		}
		freeAt := starts[len(starts)-1].Add(time.Hour)
		closed := h.close("KR:kr-1", freeAt)
		if closed.Deferred || len(closed.QueuedRuns) != 1 || closed.QueuedRuns[0].StartedAt != freeAt {
			t.Fatalf("freed close = %+v", closed)
		}
	})

	t.Run("buckets have independent budgets", func(t *testing.T) {
		h := newHarness(t)
		zero, one := distinctBuckets(t, 2)
		dossiers := make([]domain.Dossier, HotShardActiveLimit+1)
		dossiers[0] = testDossier(string(zero), "kr-hot")
		dossiers[1] = testDossier(string(one), "kr-hot")
		for i := 2; i < len(dossiers); i++ {
			dossiers[i] = testDossier(fmt.Sprintf("fill-%02d", i), "kr-hot")
		}
		h.save(dossiers...)
		first := h.note(zero, domain.WakeCoordination, "bucket zero", epoch)
		second := h.note(one, domain.WakeCoordination, "bucket one", epoch)
		if first.ShardKey == second.ShardKey || !strings.Contains(first.ShardKey, "#") || !strings.Contains(second.ShardKey, "#") {
			t.Fatalf("bucket keys = %s %s", first.ShardKey, second.ShardKey)
		}
		h.seedRuns(first.ShardKey, repeatAt(epoch.Add(time.Minute), MaxWakesPerShardHour)...)
		limited := h.note(zero, domain.WakeCoordination, "zero again", epoch.Add(2*time.Minute))
		open := h.note(one, domain.WakeCoordination, "one again", epoch.Add(2*time.Minute))
		if !limited.ShardRateLimited || open.ShardRateLimited || open.Trigger == nil {
			t.Fatalf("limited = %+v open = %+v", limited, open)
		}
	})

	t.Run("escalation wins over the hourly limit", func(t *testing.T) {
		h := newHarness(t)
		dossier := testDossier("d-1", "kr-1")
		h.save(dossier)
		h.do(func(tx *ledgerTx) error {
			for i := 0; i < MaxWakesPerShardHour; i++ {
				runID := domain.ID(fmt.Sprintf("budget-run-%d", i))
				if err := seedCoordinatorRun(h.ctx(), tx, runID, "KR:kr-1", epoch); err != nil {
					return err
				}
				if i < MaxWakesPerDossierRev {
					if err := seedConsumed(h.ctx(), tx, fmt.Sprintf("budget-trigger-%d", i), "KR:kr-1", dossier.ID, dossier.Intent.Rev, runID, epoch); err != nil {
						return err
					}
				}
			}
			// The automatic extra wake for this intent_rev is already spent, so the next
			// would-be wake escalates rather than granting another one.
			grant := domain.AuditRow{
				EventID: "budget-grant", Kind: domain.EventL2WakeBudgetAutoRetried, EntityKind: domain.EntityDossier,
				EntityID: dossier.ID, DossierID: &dossier.ID, At: epoch,
				Actor:  domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel},
				Detail: domain.EventDetail{ReasonCode: autoWakeRetryReason(dossier.Intent.Rev)},
			}
			return tx.AppendEvent(h.ctx(), grant)
		})
		before := len(h.triggers("", false))
		noted := h.note(dossier.ID, domain.WakeL3Request, "over both caps", epoch.Add(time.Minute))
		if !noted.EscalatedToL3 || noted.ShardRateLimited || noted.Trigger != nil || noted.Reason != ReasonWakeBudget {
			t.Fatalf("note = %+v", noted)
		}
		if len(h.triggers("", false)) != before || countKind(h.events(), domain.EventL2BudgetExhausted) != 0 {
			t.Fatal("escalation wrote a rate-limit trigger")
		}
	})
}

func distinctBuckets(t *testing.T, n int) (domain.ID, domain.ID) {
	t.Helper()
	var zero, one domain.ID
	for i := 0; i < 1000 && (zero == "" || one == ""); i++ {
		id := domain.ID(fmt.Sprintf("b-%04d", i))
		switch bucketIndex(id, n) {
		case 0:
			if zero == "" {
				zero = id
			}
		case 1:
			if one == "" {
				one = id
			}
		}
	}
	if zero == "" || one == "" {
		t.Fatal("did not find two bucket indexes")
	}
	return zero, one
}

func TestHotShardSplitAndMerge(t *testing.T) {
	h := newHarness(t)
	const kr = "kr-hot"
	dossiers := make([]domain.Dossier, HotShardActiveLimit)
	for i := range dossiers {
		dossiers[i] = testDossier(fmt.Sprintf("d-%02d", i), kr)
	}
	dossiers[14].State = domain.DossierParked
	h.save(dossiers...)
	parked := h.note(dossiers[14].ID, domain.WakeCoordination, "parked counts", epoch)
	if parked.ShardKey != "KR:"+kr || parked.EscalatedToL3 {
		t.Fatalf("parked note = %+v", parked)
	}
	dossiers = append(dossiers, testDossier("d-15", kr))
	h.save(dossiers[15])
	moved := h.note(dossiers[1].ID, domain.WakeCoordination, "splits", epoch.Add(time.Second))
	wantBucket := fmt.Sprintf("KR:%s#%d", kr, bucketIndex(dossiers[1].ID, 2))
	if moved.ShardKey != wantBucket {
		t.Fatalf("split key = %s, want %s", moved.ShardKey, wantBucket)
	}
	original := triggerByID(h.triggers("", false), parked.Trigger.ID)
	if original.ShardKey != "KR:"+kr {
		t.Fatalf("old trigger moved to %s", original.ShardKey)
	}
	base, found := h.lock("KR:" + kr)
	if !found || base.Buckets != 2 || base.Epoch != 0 || base.HolderRunID != nil || base.UnderMergeSince != nil {
		t.Fatalf("base lock = %+v found %v", base, found)
	}
	if reasons(h.events(), domain.EventShardLocked)[0] != "hot_split" {
		t.Fatalf("hot reasons = %v", reasons(h.events(), domain.EventShardLocked))
	}
	closed := h.close(wantBucket, epoch.Add(time.Second+CoalesceWindow))
	if len(closed.QueuedRuns) != 1 || closed.ShardEpoch != 1 {
		t.Fatalf("bucket close = %+v", closed)
	}
	base, _ = h.lock("KR:" + kr)
	if base.Buckets != 2 || base.Epoch != 0 {
		t.Fatalf("base lock changed after child close: %+v", base)
	}
	if triggerByID(h.triggers("", false), moved.Trigger.ID).ShardKey != wantBucket {
		t.Fatal("consumed trigger moved")
	}

	for i := 2; i <= 13; i++ {
		dossiers[i].State = domain.DossierConfirmed
	}
	h.save(dossiers[2:14]...)
	holdAt := epoch.Add(48 * time.Hour)
	held := h.note(dossiers[15].ID, domain.WakeCoordination, "hold", holdAt)
	if !strings.HasPrefix(held.ShardKey, "KR:"+kr+"#") {
		t.Fatalf("hold key = %s", held.ShardKey)
	}
	base, _ = h.lock("KR:" + kr)
	if base.Buckets != 2 || base.UnderMergeSince == nil || !base.UnderMergeSince.Equal(holdAt) {
		t.Fatalf("hold lock = %+v", base)
	}
	early := h.note(dossiers[15].ID, domain.WakeCoordination, "hold not elapsed", holdAt.Add(HotShardMergeHold-time.Microsecond))
	if !strings.Contains(early.ShardKey, "#") {
		t.Fatalf("early merge key = %s", early.ShardKey)
	}

	dossiers[2].State = domain.DossierOpen
	h.save(dossiers[2])
	clearedAt := holdAt.Add(time.Hour)
	cleared := h.note(dossiers[15].ID, domain.WakeCoordination, "back to five", clearedAt)
	if !strings.Contains(cleared.ShardKey, "#") {
		t.Fatalf("cleared key = %s", cleared.ShardKey)
	}
	base, _ = h.lock("KR:" + kr)
	if base.Buckets != 2 || base.UnderMergeSince != nil {
		t.Fatalf("cleared lock = %+v", base)
	}

	dossiers[2].State = domain.DossierConfirmed
	h.save(dossiers[2])
	restart := clearedAt.Add(time.Hour)
	again := h.note(dossiers[15].ID, domain.WakeCoordination, "hold restarts", restart)
	if !strings.Contains(again.ShardKey, "#") {
		t.Fatalf("restart key = %s", again.ShardKey)
	}
	merged := h.note(dossiers[0].ID, domain.WakeCoordination, "merged", restart.Add(HotShardMergeHold))
	if merged.ShardKey != "KR:"+kr {
		t.Fatalf("merged key = %s", merged.ShardKey)
	}
	base, _ = h.lock("KR:" + kr)
	if base.Buckets != 1 || base.UnderMergeSince != nil {
		t.Fatalf("merged lock = %+v", base)
	}
	if triggerByID(h.triggers("", false), parked.Trigger.ID).ShardKey != "KR:"+kr {
		t.Fatal("pre-split trigger moved during merge")
	}
	if triggerByID(h.triggers("", false), moved.Trigger.ID).ShardKey != wantBucket {
		t.Fatal("bucket trigger moved during merge")
	}
	gotReasons := reasons(h.events(), domain.EventShardLocked)
	wantReasons := []string{"hot_split", "acquired", "merge_hold", "hot_shard", "merge_hold", "merge_back"}
	if strings.Join(gotReasons, ",") != strings.Join(wantReasons, ",") {
		t.Fatalf("reasons = %v", gotReasons)
	}
}

func TestObjectiveShardKey(t *testing.T) {
	h := newHarness(t)
	bare := testDossier("d-bare", "")
	h.save(bare)
	err := h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.NoteTrigger(h.ctx(), tx, TriggerRequest{DossierID: bare.ID, Cause: domain.WakeCoordination, Detail: "none", Now: epoch})
		return err
	})
	if !errors.Is(err, ErrInvalidTrigger) {
		t.Fatalf("no objective err = %v", err)
	}
	h.do(func(tx *ledgerTx) error {
		if err := tx.putObjective(h.ctx(), "obj-1"); err != nil {
			return err
		}
		return tx.putObjective(h.ctx(), "obj-2")
	})
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.NoteTrigger(h.ctx(), tx, TriggerRequest{DossierID: bare.ID, Cause: domain.WakeCoordination, Detail: "two", Now: epoch})
		return err
	})
	if !errors.Is(err, ErrInvalidTrigger) {
		t.Fatalf("two objectives err = %v", err)
	}

	only := newHarness(t)
	rows := make([]domain.Dossier, HotShardActiveLimit)
	for i := range rows {
		rows[i] = testDossier(fmt.Sprintf("o-%02d", i), "")
	}
	for i := 0; i < 20; i++ {
		rows = append(rows, testDossier(fmt.Sprintf("kr-%02d", i), "kr-other"))
	}
	only.save(rows...)
	only.do(func(tx *ledgerTx) error { return tx.putObjective(only.ctx(), "obj-1") })
	noted := only.note(rows[0].ID, domain.WakeCoordination, "objective", epoch)
	if noted.ShardKey != "O:obj-1" {
		t.Fatalf("objective key = %s", noted.ShardKey)
	}
	extra := testDossier("o-extra", "")
	only.save(extra)
	split := only.note(extra.ID, domain.WakeCoordination, "objective split", epoch)
	want := fmt.Sprintf("O:obj-1#%d", bucketIndex(extra.ID, 2))
	if split.ShardKey != want {
		t.Fatalf("objective split = %s, want %s", split.ShardKey, want)
	}
	if triggerByID(only.triggers("", false), noted.Trigger.ID).ShardKey != "O:obj-1" {
		t.Fatal("objective trigger moved")
	}
}

func TestApplyDecision(t *testing.T) {
	h := newHarness(t)
	left := testDossier("d-a", "kr-1")
	right := testDossier("d-b", "kr-1")
	h.save(left, right)
	h.note(left.ID, domain.WakeAcceptanceFailure, "left-1", epoch)
	h.note(left.ID, domain.WakeReviewBlock, "left-2", epoch.Add(time.Second))
	h.note(right.ID, domain.WakeCoordination, "right", epoch.Add(2*time.Second))
	closed := h.close("KR:kr-1", epoch.Add(CoalesceWindow))
	if len(closed.Packs) != 1 || len(closed.Packs[0].Triggers) != 3 || len(closed.QueuedRuns) != 1 {
		t.Fatalf("close = %+v", closed)
	}
	run := closed.QueuedRuns[0]
	life := &recordingLife{}
	stale := decisionFor(left, domain.CoordPatch)
	stale.BaseRev = 99
	rejected := h.decide(life, run, stale, epoch.Add(CoalesceWindow))
	if life.calls != 0 || rejected.Applied || !rejected.StaleBaseRev || rejected.CurrentRev != left.Rev || rejected.EscalatedToL3 || rejected.RequeuedRun != nil {
		t.Fatalf("stale = %+v calls = %d", rejected, life.calls)
	}
	pending := h.triggers("KR:kr-1", true)
	if len(pending) != 2 {
		t.Fatalf("requeued = %+v", pending)
	}
	for _, trigger := range pending {
		if trigger.DossierID != left.ID || trigger.IntentRev != left.Intent.Rev || trigger.CreatedAt != epoch.Add(CoalesceWindow) {
			t.Fatalf("requeued trigger = %+v", trigger)
		}
	}
	if pending[0].Cause != domain.WakeAcceptanceFailure || pending[1].Cause != domain.WakeReviewBlock {
		t.Fatalf("causes = %s %s", pending[0].Cause, pending[1].Cause)
	}
	lock, _ := h.lock("KR:kr-1")
	if lock.Epoch != 1 || lock.HolderRunID == nil {
		t.Fatalf("shard released before the run finished: %+v", lock)
	}
	if reasons(h.events(), domain.EventL2Decision)[0] != ReasonStaleBaseRev || countKind(h.events(), domain.EventL3Escalated) != 0 {
		t.Fatalf("stale events = %+v", h.events())
	}

	life.bump = true
	applied := h.decide(life, run, decisionFor(right, domain.CoordStop), epoch.Add(CoalesceWindow))
	if life.calls != 1 || !applied.Applied || applied.StaleBaseRev || applied.EscalatedToL3 || applied.CurrentRev != right.Rev+1 || applied.RequeuedRun != nil {
		t.Fatalf("applied = %+v calls = %d", applied, life.calls)
	}
	if applied.Attempt == nil || applied.Attempt.FailureClass == nil || *applied.Attempt.FailureClass != domain.FailureWrongApproach {
		t.Fatalf("attempt = %+v", applied.Attempt)
	}
	if h.dossier(right.ID).Rev != right.Rev+1 || h.dossier(left.ID).Rev != left.Rev {
		t.Fatal("revision mismatch after apply")
	}
	h.finishRun(run, epoch.Add(CoalesceWindow))
	sameEpoch, _ := h.lock("KR:kr-1")
	if sameEpoch.Epoch != 1 || sameEpoch.HolderRunID != nil {
		t.Fatalf("lock after a non-stale decision = %+v", sameEpoch)
	}

	retried := h.close("KR:kr-1", epoch.Add(2*CoalesceWindow))
	if len(retried.QueuedRuns) != 1 || retried.ShardEpoch != 2 {
		t.Fatalf("retry close = %+v", retried)
	}
	// Left's per-rev wake budget is now spent, but this is the first exhaustion for its
	// intent_rev: L0 grants one automatic extra wake instead of escalating.
	second := h.decide(life, retried.QueuedRuns[0], stale, epoch.Add(2*CoalesceWindow))
	if life.calls != 1 || second.Applied || !second.StaleBaseRev || second.EscalatedToL3 || second.RequeuedRun != nil {
		t.Fatalf("second stale = %+v calls = %d", second, life.calls)
	}
	grantedPending := h.triggers("KR:kr-1", true)
	if len(grantedPending) != 2 {
		t.Fatalf("requeued after automatic extra wake = %+v", grantedPending)
	}
	if countKind(h.events(), domain.EventL2WakeBudgetAutoRetried) != 1 || countKind(h.events(), domain.EventL3Escalated) != 0 {
		t.Fatal("missing automatic extra wake grant")
	}
	h.finishRun(retried.QueuedRuns[0], epoch.Add(2*CoalesceWindow))

	// The extra wake is also spent once that second close+decide cycle resolves: the next
	// stale decision for the same intent_rev escalates to L3.
	thirdClose := h.close("KR:kr-1", epoch.Add(3*CoalesceWindow))
	if len(thirdClose.QueuedRuns) != 1 || thirdClose.ShardEpoch != 3 {
		t.Fatalf("third close = %+v", thirdClose)
	}
	third := h.decide(life, thirdClose.QueuedRuns[0], stale, epoch.Add(3*CoalesceWindow))
	if life.calls != 1 || third.Applied || !third.StaleBaseRev || !third.EscalatedToL3 || third.RequeuedRun != nil {
		t.Fatalf("third stale = %+v calls = %d", third, life.calls)
	}
	if len(h.triggers("KR:kr-1", true)) != 0 {
		t.Fatalf("pending after escalation = %+v", h.triggers("KR:kr-1", true))
	}
	if countKind(h.events(), domain.EventL3Escalated) != 1 || reasons(h.events(), domain.EventL3Escalated)[0] != ReasonWakeBudget {
		t.Fatal("missing wake-budget escalation")
	}
	h.finishRun(thirdClose.QueuedRuns[0], epoch.Add(3*CoalesceWindow))
	released, _ := h.lock("KR:kr-1")
	if released.Epoch != 3 || released.HolderRunID != nil {
		t.Fatalf("lock after stale retry = %+v", released)
	}

}

func TestApplyDecisionEdges(t *testing.T) {
	h := newHarness(t)
	left := testDossier("d-a", "kr-1")
	right := testDossier("d-b", "kr-1")
	outsider := testDossier("d-c", "kr-1")
	h.save(left, right, outsider)
	h.note(left.ID, domain.WakeAcceptanceFailure, "left", epoch)
	h.note(right.ID, domain.WakeAcceptanceFailure, "right", epoch)
	closed := h.close("", epoch.Add(CoalesceWindow))
	if len(closed.QueuedRuns) != 1 || len(closed.Packs[0].Triggered) != 2 {
		t.Fatalf("close = %+v", closed)
	}
	run := closed.QueuedRuns[0]
	life := &recordingLife{bump: true}

	missing := decisionFor(outsider, domain.CoordPatch)
	err := h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.ApplyDecision(h.ctx(), tx, life, run, missing, epoch.Add(CoalesceWindow))
		return err
	})
	if !errors.Is(err, ErrDossierNotInWake) || life.calls != 0 {
		t.Fatalf("outsider err = %v calls = %d", err, life.calls)
	}

	bad := decisionFor(left, domain.CoordPatch)
	bad.FailureClass = "made_up"
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.ApplyDecision(h.ctx(), tx, life, run, bad, epoch.Add(CoalesceWindow))
		return err
	})
	if !errors.Is(err, ErrInvalidDecision) || life.calls != 0 {
		t.Fatalf("class err = %v", err)
	}

	emptyClass := decisionFor(left, domain.CoordRedesign)
	emptyClass.FailureClass = ""
	emptyClass.BaseRev = left.Rev
	applied := h.decide(life, run, emptyClass, epoch.Add(CoalesceWindow))
	if !applied.Applied || applied.EscalatedToL3 || life.calls != 1 || life.last.FailureClass != "" {
		t.Fatalf("empty class = %+v", applied)
	}
	lock, _ := h.lock("KR:kr-1")
	if lock.HolderRunID == nil || lock.Epoch != 1 {
		t.Fatalf("first dossier released the shard early: %+v", lock)
	}
	before := len(h.events())
	later := h.decide(life, run, decisionFor(right, domain.CoordPatch), epoch.Add(CoalesceWindow))
	if !later.Applied || later.CurrentRev != right.Rev+1 || later.RequeuedRun != nil || len(h.events()) == before {
		t.Fatalf("second dossier decision = %+v", later)
	}

	worker := run
	worker.Role = domain.RunWorker
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.ApplyDecision(h.ctx(), tx, life, worker, decisionFor(right, domain.CoordPatch), epoch.Add(time.Minute))
		return err
	})
	if !errors.Is(err, ErrNotCoordinator) {
		t.Fatalf("worker err = %v", err)
	}

	h.do(func(tx *ledgerTx) error {
		return seedCoordinatorRun(h.ctx(), tx, "run-without-wake", "KR:kr-1", epoch)
	})
	bare := h.run("run-without-wake")
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.ApplyDecision(h.ctx(), tx, life, bare, decisionFor(left, domain.CoordPatch), epoch.Add(time.Minute))
		return err
	})
	if !errors.Is(err, ErrNotCoordinator) {
		t.Fatalf("unwoken err = %v", err)
	}

	current := h.dossier(left.ID)
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.ApplyDecision(h.ctx(), tx, writeThenFail{}, run, decisionFor(current, domain.CoordPatch), epoch.Add(time.Minute))
		return err
	})
	if err == nil {
		t.Fatal("expected lifecycle error")
	}
	if got := h.dossier(left.ID).Rev; got != left.Rev+1 {
		t.Fatalf("rev after rolled back lifecycle = %d, want %d", got, left.Rev+1)
	}
	if countKind(h.events(), domain.EventL2Decision) != 2 {
		t.Fatalf("decision events = %v", reasons(h.events(), domain.EventL2Decision))
	}
}

type writeThenFail struct{}

func (writeThenFail) ApplyCoordinatorEffect(ctx context.Context, tx store.Tx, _ domain.Run, dossier domain.Dossier, _ domain.CoordinatorDecision, _ time.Time) (domain.Dossier, *domain.Attempt, error) {
	dossier.Rev++
	if err := tx.(*ledgerTx).putDossier(ctx, dossier); err != nil {
		return domain.Dossier{}, nil, err
	}
	return domain.Dossier{}, nil, errors.New("lifecycle failed")
}

func TestCloseWindowAcrossShards(t *testing.T) {
	h := newHarness(t)
	alpha := testDossier("d-a", "kr-a")
	beta := testDossier("d-b", "kr-b")
	h.save(alpha, beta)
	h.note(beta.ID, domain.WakeCoordination, "beta", epoch)
	first := h.close("KR:kr-b", epoch.Add(CoalesceWindow))
	if len(first.QueuedRuns) != 1 {
		t.Fatalf("beta close = %+v", first)
	}
	h.note(beta.ID, domain.WakeCoordination, "beta again", epoch.Add(CoalesceWindow))
	h.note(alpha.ID, domain.WakeCoordination, "alpha", epoch.Add(CoalesceWindow+30*time.Second))
	mixedAt := epoch.Add(2 * CoalesceWindow)
	mixed := h.close("", mixedAt)
	if len(mixed.Packs) != 0 || !mixed.Deferred || mixed.Reason != "deferred" {
		t.Fatalf("mixed = %+v", mixed)
	}

	ready := newHarness(t)
	left := testDossier("d-a", "kr-a")
	right := testDossier("d-b", "kr-b")
	young := testDossier("d-c", "kr-c")
	ready.save(left, right, young)
	ready.note(left.ID, domain.WakeAcceptanceFailure, "left", epoch)
	ready.note(right.ID, domain.WakeInconclusive, "right", epoch.Add(10*time.Second))
	ready.note(young.ID, domain.WakeReviewBlock, "young", epoch.Add(30*time.Second))
	closed := ready.close("", epoch.Add(CoalesceWindow+10*time.Second))
	if closed.Deferred || closed.ShardKey != "" || len(closed.Packs) != 2 || len(closed.QueuedRuns) != 2 {
		t.Fatalf("multi = %+v", closed)
	}
	if closed.Packs[0].ShardKey != "KR:kr-a" || closed.Packs[1].ShardKey != "KR:kr-b" {
		t.Fatalf("pack order = %s %s", closed.Packs[0].ShardKey, closed.Packs[1].ShardKey)
	}
	if len(ready.triggers("KR:kr-c", true)) != 1 {
		t.Fatal("young shard was closed")
	}
	one := ready.close("KR:kr-a", epoch.Add(2*time.Hour))
	if len(one.Packs) != 0 || one.Deferred {
		t.Fatalf("empty shard = %+v", one)
	}
}

func TestInvalidWakeAndDecision(t *testing.T) {
	h := newHarness(t)
	dossier := testDossier("d-1", "kr-1")
	confirmed := testDossier("d-confirmed", "kr-1")
	confirmed.State = domain.DossierConfirmed
	cancelled := testDossier("d-cancelled", "kr-1")
	cancelled.State = domain.DossierCancelled
	noIntent := testDossier("d-draft", "kr-1")
	noIntent.Intent.Rev = 0
	h.save(dossier, confirmed, cancelled, noIntent)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	err := h.db.transact(context.Background(), func(tx *ledgerTx) error {
		_, err := h.w.NoteTrigger(canceled, tx, TriggerRequest{DossierID: dossier.ID, Cause: domain.WakeCoordination, Detail: "x", Now: epoch})
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled note = %v", err)
	}

	tests := []struct {
		name string
		req  TriggerRequest
		err  error
	}{
		{name: "zero time", req: TriggerRequest{DossierID: dossier.ID, Cause: domain.WakeCoordination, Detail: "x"}, err: ErrInvalidTrigger},
		{name: "empty dossier", req: TriggerRequest{Cause: domain.WakeCoordination, Detail: "x", Now: epoch}, err: ErrInvalidTrigger},
		{name: "unknown cause", req: TriggerRequest{DossierID: dossier.ID, Cause: "nope", Detail: "x", Now: epoch}, err: ErrInvalidTrigger},
		{name: "confirmed", req: TriggerRequest{DossierID: confirmed.ID, Cause: domain.WakeCoordination, Detail: "x", Now: epoch}, err: ErrNotWakeable},
		{name: "cancelled", req: TriggerRequest{DossierID: cancelled.ID, Cause: domain.WakeCoordination, Detail: "x", Now: epoch}, err: ErrNotWakeable},
		{name: "no intent revision", req: TriggerRequest{DossierID: noIntent.ID, Cause: domain.WakeCoordination, Detail: "x", Now: epoch}, err: ErrInvalidTrigger},
		{name: "missing dossier", req: TriggerRequest{DossierID: "missing", Cause: domain.WakeCoordination, Detail: "x", Now: epoch}, err: store.ErrNotFound},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := h.db.transact(h.ctx(), func(tx *ledgerTx) error {
				_, err := h.w.NoteTrigger(h.ctx(), tx, test.req)
				return err
			})
			if !errors.Is(err, test.err) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.NoteTrigger(h.ctx(), nil, TriggerRequest{DossierID: dossier.ID, Cause: domain.WakeCoordination, Now: epoch})
		return err
	})
	if err == nil {
		t.Fatal("nil transaction was accepted")
	}
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := New(nil).NoteTrigger(h.ctx(), tx, TriggerRequest{DossierID: dossier.ID, Cause: domain.WakeCoordination, Now: epoch})
		return err
	})
	if err == nil {
		t.Fatal("nil id generator was accepted")
	}

	for _, cause := range []domain.WakeCause{
		domain.WakeAcceptanceFailure, domain.WakeInconclusive, domain.WakeCoordination, domain.WakeReviewBlock, domain.WakeL3Request,
	} {
		noted := h.note(dossier.ID, cause, "ok", epoch)
		if noted.Trigger == nil || noted.Trigger.Cause != cause || noted.ShardKey != "KR:kr-1" {
			t.Fatalf("cause %s = %+v", cause, noted)
		}
	}
	closed := h.close("KR:kr-1", epoch.Add(CoalesceWindow))
	run := closed.QueuedRuns[0]
	life := &recordingLife{}
	decisionTests := []struct {
		name     string
		run      domain.Run
		decision domain.CoordinatorDecision
		life     Lifecycle
		now      time.Time
		err      error
	}{
		{name: "nil lifecycle", run: run, decision: decisionFor(dossier, domain.CoordPatch), now: epoch, err: nil},
		{name: "zero time", run: run, decision: decisionFor(dossier, domain.CoordPatch), life: life, err: ErrInvalidTrigger},
		{name: "bad action", run: run, decision: domain.CoordinatorDecision{DossierID: dossier.ID, Decision: "invent", BaseRev: dossier.Rev}, life: life, now: epoch, err: ErrInvalidDecision},
		{name: "empty decision dossier", run: run, decision: domain.CoordinatorDecision{Decision: domain.CoordPatch, BaseRev: dossier.Rev}, life: life, now: epoch, err: ErrInvalidDecision},
	}
	for _, test := range decisionTests {
		t.Run(test.name, func(t *testing.T) {
			err := h.db.transact(h.ctx(), func(tx *ledgerTx) error {
				_, err := h.w.ApplyDecision(h.ctx(), tx, test.life, test.run, test.decision, test.now)
				if test.life == nil && err == nil {
					return errors.New("nil lifecycle accepted")
				}
				return err
			})
			if test.err == nil {
				if err == nil || strings.Contains(err.Error(), "accepted") {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if !errors.Is(err, test.err) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	finished := run
	outcome := domain.RunSucceeded
	finished.Outcome = &outcome
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.ApplyDecision(h.ctx(), tx, life, finished, decisionFor(dossier, domain.CoordPatch), epoch)
		return err
	})
	if !errors.Is(err, ErrNotCoordinator) {
		t.Fatalf("finished run err = %v", err)
	}
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.CloseWindow(canceled, tx, "KR:kr-1", epoch)
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled close = %v", err)
	}
	err = h.db.transact(h.ctx(), func(tx *ledgerTx) error {
		_, err := h.w.ApplyDecision(canceled, tx, life, run, decisionFor(dossier, domain.CoordPatch), epoch)
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled decision = %v", err)
	}
}

func TestCoordinatorRunUsesBaseTier(t *testing.T) {
	h := newHarness(t)
	d := testDossier("d-tier", "kr-1")
	h.save(d)
	h.note(d.ID, domain.WakeAcceptanceFailure, "failed", epoch)
	result := h.close("KR:kr-1", epoch.Add(CoalesceWindow))
	if len(result.QueuedRuns) != 1 {
		t.Fatalf("queued runs: %d", len(result.QueuedRuns))
	}
	tier := result.QueuedRuns[0].ModelTier
	want := string(domain.BaseTier(nil, domain.RunCoordinator, false))
	if tier == nil || *tier != want {
		t.Fatalf("tier = %v, want %s", tier, want)
	}
}
