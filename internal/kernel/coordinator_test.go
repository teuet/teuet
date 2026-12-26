package kernel

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// TestDefaultPolicyPackCarriesIntentGuidance proves the intent-writing rules reach both briefs a
// real L3 and a real coordinator read, on a ledger seeded by EnsureSeeded: the L3 brief field and
// the pack a coordinator run is actually leased (PullLease through dispatch, not a payload read).
func TestDefaultPolicyPackCarriesIntentGuidance(t *testing.T) {
	// One distinctive phrase per numbered intent-writing rule in the default coordinator template.
	rules := []string{
		"contradicts itself, the repository rules, or the existing schema, use escalate_intent",
		"Every numbered requirement in an intent needs its own required check",
		"include a real captured output sample",
		"Batch related fixes in the same files",
		"mid by default",
		"Send clarifications through `say`",
	}
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, nil, nil)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		return genome.New(ids).EnsureSeeded(ctx, tx, clock.at.Add(-genome.ShadowColdStartWindow))
	}))

	l3 := unwrap(svc.L3Brief(ctx, owner, owner.ID))(t)
	for _, rule := range rules {
		if !strings.Contains(l3.IntentGuidance, rule) {
			t.Errorf("L3 brief intent guidance missing %q", rule)
		}
	}

	nodeAct := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
	unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-1", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-1-token")),
		AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"fake"},
	}))(t)
	unwrap(svc.ReportProbe(ctx, nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: "node-1", Runtime: "fake", ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	check(t, db.Update(ctx, func(tx store.Tx) error {
		tier := string(domain.BaseTier(nil, domain.RunCoordinator, false))
		provenance := domain.RunFromScheduled
		run := domain.Run{
			ID: ids.NewID(), Role: domain.RunCoordinator, ModelTier: &tier, ShardKey: "KR:shard",
			RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", Provenance: &provenance, QueuedAt: clock.at,
		}
		pack := unwrap(json.Marshal(coord.ContextPack{ShardKey: run.ShardKey}))(t)
		brief := unwrap(json.Marshal(string(pack)))(t)
		queued := domain.AuditRow{
			EventID: ids.NewID(), Kind: domain.EventRunQueued, EntityKind: domain.EntityRun, EntityID: run.ID,
			Actor: domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}, At: clock.at,
			Detail: domain.EventDetail{Changes: []domain.FieldChange{{Field: "brief", After: brief}}},
		}
		return tx.InsertRun(ctx, run, queued)
	}))
	leased := unwrap(svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: "node-1"}))(t)
	if !leased.Leased || leased.Run == nil || leased.Run.Role != domain.RunCoordinator {
		t.Fatalf("expected a coordinator lease, got %+v", leased)
	}
	var pack coord.ContextPack
	check(t, json.Unmarshal([]byte(leased.Brief), &pack))
	for _, rule := range rules {
		if !strings.Contains(pack.IntentGuidance, rule) {
			t.Errorf("leased coordinator brief missing %q", rule)
		}
	}
}

func TestCoordinatorLeasesAfterHotShardSplit(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, nil, nil)
	o := unwrap(svc.CreateObjective(ctx, owner, "Objective", 2))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, o.ID, "Result"))(t)
	f := &wakeFixture{
		fixture: &fixture{t: t, store: db, clock: clock, ids: ids, svc: svc, kr: kr},
		coord:   svc.(*service).cfg.Coord,
	}
	f.online()

	plain := "KR:" + string(kr.ID)
	alice := f.create()
	f.wake(alice)
	f.sweep()
	readPlainLock := func() (lock domain.ShardLock) {
		t.Helper()
		check(t, db.View(ctx, func(r store.Reader) (err error) {
			lock, err = r.ShardLock(ctx, plain)
			return err
		}))
		if lock.HolderRunID == nil || lock.LeaseExpiresAt == nil {
			t.Fatalf("plain lock is missing its holder or expiry: %+v", lock)
		}
		return lock
	}
	oldRunID := *readPlainLock().HolderRunID

	var bob domain.Dossier
	for range coord.HotShardActiveLimit {
		bob = f.create()
	}
	clock.at = clock.at.Add(3 * time.Hour)
	f.wake(bob)
	f.sweep()

	lock := readPlainLock()
	equal(t, "split bucket count", lock.Buckets, 2)
	equal(t, "plain lock holder after split", *lock.HolderRunID, oldRunID)
	if clock.at.Before(*lock.LeaseExpiresAt) {
		t.Fatalf("plain lock expires at %s, after test time %s", lock.LeaseExpiresAt, clock.at)
	}
	check(t, db.View(ctx, func(r store.Reader) error {
		run := unwrap(r.Run(ctx, oldRunID))(t)
		equal(t, "plain run lease epoch before pull", run.LeaseEpoch, int64(0))
		equal(t, "plain run end time before pull", run.EndedAt, nil)
		return nil
	}))

	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	pull := func() PullLeaseResult {
		t.Helper()
		return unwrap(svc.PullLease(ctx, node, PullLeaseRequest{NodeID: node.ID}))(t)
	}
	clock.at = clock.at.Add(dispatch.LeaseTTL)
	equal(t, "lease with a stale node heartbeat", pull().Leased, false)
	unwrap(svc.Heartbeat(ctx, node, HeartbeatRequest{NodeID: node.ID}))(t)

	for _, item := range []domain.Dossier{alice, bob} {
		lease := pull()
		if !lease.Leased || lease.Run == nil || lease.Run.Role != domain.RunCoordinator {
			t.Fatalf("expected a coordinator lease for item %s", item.ID)
		}
		run := lease.Run
		if item.ID == alice.ID {
			equal(t, "plain run leased after split", run.ID, oldRunID)
		} else if !strings.HasPrefix(run.ShardKey, plain+"#") {
			t.Fatalf("expected a bucket lease, got %q", run.ShardKey)
		}
		decision := unwrap(svc.ApplyCoordinatorDecision(ctx, node, ApplyCoordinatorDecisionRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
			Decision: domain.CoordinatorDecision{
				DossierID: item.ID, BaseRev: f.dossier(item.ID).Rev,
				Decision: domain.CoordNoAction, Brief: "No change needed.",
			},
		}))(t)
		equal(t, "coordinator decision applied", decision.Applied, true)
		unwrap(svc.RecordReceipt(ctx, node, RunReceipt{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, Outcome: domain.RunSucceeded,
		}))(t)
	}
}

func TestCoordinatorSeesWhyTheWorkerStopped(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	svc := ff.svc.(*service)
	svc.cfg.Dispatch = dispatch.New(ff.ids)
	svc.cfg.Coord = coord.New(ff.ids)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-strong", NodeID: ff.node.ID, Runtime: "fake",
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierStrong}}, OK: true,
	}))(t)
	ff.create()
	check(t, ff.svc.Sweep(ctx))

	reason := "alice noted goal contradicts existing schema: " + strings.Repeat("detail ", 180) + "end-marker"
	errMsg := "worker run exited cleanly but produced no new commit: " + reason
	for range 2 { // the first stop resumes, the second wakes L2
		worker := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !worker.Leased || worker.Run == nil || worker.Run.Role != domain.RunWorker {
			t.Fatalf("expected worker lease, got %+v", worker)
		}
		unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, RunReceipt{
			RunID: worker.Run.ID, LeaseEpoch: worker.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: "failure", ErrorMessage: errMsg,
			Cost: ptr(0.1), CostBasis: ptr(domain.BasisMeasured),
		}))(t)
	}

	ff.clock.at = ff.clock.at.Add(coord.CoalesceWindow)
	check(t, ff.svc.Sweep(ctx))

	coordinator := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if !coordinator.Leased || coordinator.Run == nil || coordinator.Run.Role != domain.RunCoordinator {
		t.Fatalf("expected coordinator lease, got %+v", coordinator)
	}
	var pack coord.ContextPack
	check(t, json.Unmarshal([]byte(coordinator.Brief), &pack))
	if len(pack.Triggers) != 1 {
		t.Fatalf("triggers = %+v, want 1", pack.Triggers)
	}
	if !strings.HasSuffix(pack.Triggers[0].Detail, errMsg) {
		t.Fatalf("trigger detail = %q, want the end %q", pack.Triggers[0].Detail, errMsg)
	}
}
