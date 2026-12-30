package dispatch

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func sqliteFleet(t *testing.T) (store.Database, *seqIDs, time.Time, domain.Dossier, domain.Node, domain.PoolSnapshot, domain.PoolSnapshot) {
	t.Helper()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "ledger.db")
	db, err := store.OpenSQLite(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenSQLite error: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ids := &seqIDs{prefix: "sql"}
	fleet, dos, node, poolA := seedBasicFixture(now)
	node2 := node
	node2.ID, node2.TokenHash = "node-2", hashHex("node-2-token")
	poolB := poolA
	poolB.ID, poolB.Runtime, poolB.NodeID = "pool-b", "claude", node2.ID
	poolB.Models = []string{"claude-haiku", "claude-sonnet", "claude-opus"}
	poolB.ModelCapabilities = []domain.ModelCapability{
		{Name: "claude-haiku", Tier: domain.TierLow}, {Name: "claude-sonnet", Tier: domain.TierMid}, {Name: "claude-opus", Tier: domain.TierStrong},
	}

	event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
		return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, Actor: dos.CreatedBy, At: now}
	}
	if err := db.Update(ctx, func(tx store.Tx) error {
		obj, kr := fleet.objectives["obj-1"], fleet.krs[dos.KRID]
		if err := tx.InsertObjective(ctx, obj, event(domain.EventOKREntered, domain.EntityObjective, obj.ID)); err != nil {
			return err
		}
		if err := tx.InsertKeyResult(ctx, kr, event(domain.EventOKREntered, domain.EntityKeyResult, kr.ID)); err != nil {
			return err
		}
		created := event(domain.EventDossierCreated, domain.EntityDossier, dos.ID)
		created.DossierID, created.DossierRev = &dos.ID, &dos.Rev
		if err := tx.InsertDossier(ctx, dos, created); err != nil {
			return err
		}
		repo := domain.Repository{ID: "repo-1", Root: t.TempDir(), Rev: 1, RegisteredAt: now}
		if err := tx.InsertRepository(ctx, repo, event(domain.EventRepoRegistered, domain.EntityRepository, repo.ID)); err != nil {
			return err
		}
		for _, n := range []domain.Node{node, node2} {
			if err := tx.InsertNode(ctx, n, event(domain.EventNodeRegistered, domain.EntityNode, n.ID)); err != nil {
				return err
			}
		}
		phase0 := domain.Run{
			ID: "phase0-run", DossierID: &dos.ID, Role: domain.RunVerifier, Runtime: "local",
			NodeID: "local-node", LeaseEpoch: 1, IntentRev: dos.Intent.Rev, QueuedAt: now.Add(-time.Hour),
			RouterStateVer: "phase0-local", PolicyPackVer: "phase0-v1",
		}
		if err := tx.InsertRun(ctx, phase0, event(domain.EventRunQueued, domain.EntityRun, phase0.ID)); err != nil {
			return err
		}
		for _, pool := range []domain.PoolSnapshot{poolA, poolB} {
			if err := tx.UpsertPool(ctx, pool, event(domain.EventPoolProbeRecorded, domain.EntityPool, pool.ID)); err != nil {
				return err
			}
		}
		return tx.UpsertBudgetPolicy(ctx, fleet.policies["team"], event(domain.EventBudgetSet, domain.EntityBudget, "team"))
	}); err != nil {
		t.Fatalf("seed SQLite failed: %v", err)
	}

	return db, ids, now, dos, node2, poolA, poolB
}

func TestSQLiteRunLifecycleAndAuditOutboxPairing(t *testing.T) {
	ctx := t.Context()
	db, ids, now, dos, node2, poolA, poolB := sqliteFleet(t)

	s := New(ids)
	pools := []domain.PoolSnapshot{poolA, poolB}

	// Execute Enqueue -> Pull -> HeartbeatExpiry -> Pull -> ClassifyKernelFailure(quota) inside real SQLite transactions.
	var firstRunID, firstClaimID, secondRunID, secondClaimID, failoverRunID domain.ID
	if err := db.Update(ctx, func(tx store.Tx) error {
		enq, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: dos.ID, Role: domain.RunWorker, Pools: pools, Now: now})
		if err != nil || !enq.Queued {
			t.Fatalf("Enqueue failed: err=%v res=%+v", err, enq)
		}
		firstRunID = enq.Run.ID
		pull, err := s.Pull(ctx, tx, PullRequest{NodeID: "node-1", Pools: pools, Now: now})
		if err != nil || !pull.Leased || pull.Run.ID != firstRunID || len(pull.PathClaims) != 1 {
			t.Fatalf("Pull 1 failed: err=%v res=%+v", err, pull)
		}
		firstClaimID = pull.PathClaims[0].ID
		return nil
	}); err != nil {
		t.Fatalf("tx1 failed: %v", err)
	}

	if err := db.Update(ctx, func(tx store.Tx) error {
		return tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{NodeID: poolA.NodeID, LastSeenAt: now}, now.Add(LeaseTTL), nil, false)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx store.Tx) error {
		early, err := s.HeartbeatExpiry(ctx, tx, pools, now.Add(LeaseTTL-time.Microsecond), nil)
		if err != nil || len(early) != 0 {
			t.Fatalf("early expiry = %+v, %v", early, err)
		}
		expired, err := s.HeartbeatExpiry(ctx, tx, pools, now.Add(LeaseTTL), nil)
		if err != nil || len(expired) != 1 {
			t.Fatalf("HeartbeatExpiry = %+v, %v", expired, err)
		}
		reclaimed := expired[0]
		if reclaimed.LostRun.ID != firstRunID || reclaimed.LostRun.LeaseEpoch != 2 ||
			reclaimed.LostRun.Outcome == nil || *reclaimed.LostRun.Outcome != domain.RunLeaseLost ||
			reclaimed.Attempt.FailureClass == nil || *reclaimed.Attempt.FailureClass != domain.FailureEnvironment ||
			reclaimed.Attempt.CountsAgainstBudget {
			t.Fatalf("reclaimed lease = %+v", reclaimed)
		}
		replacement := reclaimed.RequeuedRun
		if replacement == nil || replacement.LeaseEpoch != 0 || replacement.NodeID != "" {
			t.Fatalf("expected unleased replacement, got %+v", replacement)
		}
		pull2, err := s.Pull(ctx, tx, PullRequest{NodeID: node2.ID, Pools: pools, Now: now.Add(LeaseTTL + QuotaWaitWindow + time.Second)})
		if err != nil || !pull2.Leased || pull2.Run.ID != replacement.ID || pull2.Run.NodeID != node2.ID ||
			pull2.Run.LeaseEpoch != 1 || len(pull2.PathClaims) != 1 {
			t.Fatalf("replacement Pull = %+v, %v", pull2, err)
		}
		secondRunID, secondClaimID = pull2.Run.ID, pull2.PathClaims[0].ID

		kf, err := s.ClassifyKernelFailure(ctx, tx, KernelFailureRequest{
			Run: *pull2.Run, Dossier: dos, ErrorClass: "quota", Reason: "429 rate limited",
			Evidence: []string{"ev-quota-1"}, Pools: pools, Now: now.Add(LeaseTTL + 2*time.Second),
		})
		if err != nil || kf.RequeuedRun == nil ||
			kf.OpenPoolID == nil || *kf.OpenPoolID != poolB.ID ||
			kf.Attempt.FailureClass == nil || *kf.Attempt.FailureClass != domain.FailureQuota || kf.Attempt.CountsAgainstBudget {
			t.Fatalf("quota ClassifyKernelFailure = %+v, %v", kf, err)
		}
		failoverRunID = kf.RequeuedRun.ID
		return nil
	}); err != nil {
		t.Fatalf("tx2 failed: %v", err)
	}

	// Verify real SQLite rows and 1:1 audit/outbox pairing (K3).
	if err := db.View(ctx, func(r store.Reader) error {
		runs, err := r.Runs(ctx, &dos.ID)
		if err != nil {
			return err
		}
		if len(runs) != 4 {
			t.Fatalf("expected 4 persisted runs in SQLite, got %d", len(runs))
		}
		phase0, err := r.Run(ctx, "phase0-run")
		if err != nil || phase0.EndedAt != nil || phase0.LeaseEpoch != 1 {
			t.Fatalf("Phase 0 lease = %+v, %v", phase0, err)
		}
		claims, err := r.PathClaims(ctx, nil)
		if err != nil {
			return err
		}
		for _, id := range []domain.ID{firstClaimID, secondClaimID} {
			if !slices.ContainsFunc(claims, func(claim domain.PathClaim) bool { return claim.ID == id && claim.ReleasedAt != nil }) {
				t.Errorf("expected released claim %s, got %+v", id, claims)
			}
		}
		r1, err := r.Run(ctx, firstRunID)
		if err != nil {
			return err
		}
		if r1.LeaseEpoch != 2 || r1.Outcome == nil || *r1.Outcome != domain.RunLeaseLost {
			t.Fatalf("unexpected persisted lost run: %+v", r1)
		}
		r3, err := r.Run(ctx, failoverRunID)
		if err != nil {
			return err
		}
		if r3.FailoverFrom == nil || *r3.FailoverFrom != secondRunID {
			t.Fatalf("expected persisted FailoverFrom=%s, got %+v", secondRunID, r3)
		}
		audit, err := r.Audit(ctx, store.AuditFilter{})
		if err != nil {
			return err
		}
		outbox, err := r.Outbox(ctx, 0, 100)
		if err != nil {
			return err
		}
		if len(audit) != len(outbox) {
			t.Fatalf("audit (%d) and outbox (%d) counts must match (K3)", len(audit), len(outbox))
		}
		failovers := 0
		for _, event := range audit {
			if !slices.ContainsFunc(outbox, func(row domain.OutboxRow) bool { return row.Event.EventID == event.EventID }) {
				t.Errorf("audit event %s missing from outbox", event.EventID)
			}
			if event.Kind == domain.EventRunFailover {
				failovers++
				if event.EntityID != failoverRunID || !slices.Contains(event.Detail.RelatedIDs, secondRunID) {
					t.Errorf("unexpected failover audit event %+v", event)
				}
			}
		}
		if failovers != 1 {
			t.Fatalf("failover events = %d, want 1", failovers)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify SQLite view failed: %v", err)
	}
}

func TestSQLiteDeterminismAndDuplicateEnqueueGuard(t *testing.T) {
	ctx := t.Context()
	runOnce := func() (enq EnqueueResult, pull PullResult) {
		db, ids, now, d, _, pool, _ := sqliteFleet(t)
		s := New(ids)
		if err := db.Update(ctx, func(tx store.Tx) error {
			req := EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{pool}, Now: now}
			var err error
			enq, err = s.Enqueue(ctx, tx, req)
			if err != nil || !enq.Queued {
				t.Fatalf("Enqueue: err=%v res=%+v", err, enq)
			}
			dup, err := s.Enqueue(ctx, tx, req)
			if err != nil || dup.Queued {
				t.Fatalf("duplicate Enqueue: err=%v res=%+v", err, dup)
			}
			pull, err = s.Pull(ctx, tx, PullRequest{NodeID: pool.NodeID, Pools: req.Pools, Now: now})
			if err != nil || !pull.Leased {
				t.Fatalf("Pull: err=%v res=%+v", err, pull)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return enq, pull
	}

	e1, p1 := runOnce()
	e2, p2 := runOnce()
	if e1.Run.ID != e2.Run.ID || p1.Run.ID != p2.Run.ID || p1.Brief != p2.Brief {
		t.Fatalf("non-deterministic output across identical runs")
	}
	if len(p1.PathClaims) != len(p2.PathClaims) || p1.PathClaims[0].ID != p2.PathClaims[0].ID {
		t.Fatalf("non-deterministic path claims")
	}
}

// Spend far past the team cap never blocks the lease; the dossier's own token cap,
// spent after the run was queued, does (SPEC §10.1).
func TestSQLitePullRechecksTokenCapAfterQueueing(t *testing.T) {
	ctx := t.Context()
	db, ids, at, d, _, pool, _ := sqliteFleet(t)
	s := New(ids)
	if err := db.Update(ctx, func(tx store.Tx) error {
		queued, err := s.Enqueue(ctx, tx, EnqueueRequest{DossierID: d.ID, Role: domain.RunWorker, Now: at})
		if err != nil || !queued.Queued {
			t.Fatalf("enqueue = %+v, %v", queued, err)
		}
		next := d
		next.Rev++
		next.Budget.TokensCap = new(int64(100))
		if err := tx.UpdateDossier(ctx, d.Rev, next, domain.AuditRow{
			EventID: ids.NewID(), Kind: domain.EventDossierBudgetRaised, EntityKind: domain.EntityDossier,
			EntityID: d.ID, DossierID: &d.ID, DossierRev: &next.Rev, Actor: kernelPrincipal, At: at,
		}); err != nil {
			return err
		}
		run := domain.Run{
			ID: "settled", DossierID: &d.ID, IntentRev: d.Intent.Rev, Role: domain.RunWorker,
			Runtime: pool.Runtime, NodeID: pool.NodeID, PoolID: pool.ID, LeaseEpoch: 1,
			RouterStateVer: RouterStateVer, PolicyPackVer: PolicyPackVer,
			QueuedAt: at.Add(-time.Minute), EndedAt: &at, Outcome: new(domain.RunSucceeded),
			Tokens: new(int64(100)), Cost: new(1000.0), CostBasis: new(domain.BasisMeasured),
		}
		return tx.InsertRun(ctx, run, domain.AuditRow{
			EventID: ids.NewID(), Kind: domain.EventRunCompleted, EntityKind: domain.EntityRun,
			EntityID: run.ID, DossierID: &d.ID, Actor: kernelPrincipal, At: at,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx store.Tx) error {
		got, err := s.Pull(ctx, tx, PullRequest{NodeID: pool.NodeID, Now: at})
		if err != nil || got.Leased {
			t.Fatalf("pull at the token cap = %+v, %v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
