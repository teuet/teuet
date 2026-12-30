package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type seqIDs struct {
	prefix string
	n      int
}

func (g *seqIDs) NewID() domain.ID {
	g.n++
	return domain.ID(fmt.Sprintf("%s-%03d", g.prefix, g.n))
}

func testHash(ch string) domain.Hash {
	return domain.Hash(strings.Repeat(ch, 64))
}

func makeFleetNode(id domain.ID, tokenChar string, registered time.Time) domain.Node {
	return domain.Node{
		ID:           id,
		Rev:          1,
		Owner:        testActor.ID,
		TokenHash:    testHash(tokenChar),
		AcceptFrom:   []domain.ID{testActor.ID},
		Repos:        []domain.ID{"repo-1"},
		Runtimes:     []string{"codex", "claude"},
		Capabilities: []string{"sandbox", "git"},
		QuotaSharing: domain.QuotaOwnOnly,
		RegisteredAt: registered,
	}
}

func seedFleetBase(t *testing.T, db Database, now time.Time) (domain.Dossier, domain.Dossier, domain.Repository, domain.Node) {
	t.Helper()
	ctx := t.Context()
	d1 := makeDossier("d-1")
	d1.PolicyPackVer = "phase1-v1"
	d1.MinModelTier = ptr(domain.TierMid)
	d1.RequiredCapabilities = []string{"sandbox", "git"}
	d1.CreatedAt, d1.LastEventAt = now, now
	d2 := makeDossier("d-2")
	d2.PolicyPackVer = "phase1-v1"
	d2.RequiredCapabilities = []string{}
	d2.CreatedAt, d2.LastEventAt = now, now
	repo := domain.Repository{
		ID: "repo-1", Root: "/example/repo-1", Rev: 1,
		RefTips: []domain.GitTip{}, Bindings: []domain.RefBinding{},
		RegisteredAt: now,
	}
	node := makeFleetNode("node-1", "1", now)
	insertDossiers(t, db, d1, d2)
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertRepository(ctx, repo, event("ev-repo-1", domain.EventRepoRegistered, domain.EntityRepository, repo.ID)))
		return tx.InsertNode(ctx, node, event("ev-node-1", domain.EventNodeRegistered, domain.EntityNode, node.ID))
	}))
	return d1, d2, repo, node
}

func TestFleetRecordRoundTripsAndReopen(t *testing.T) {
	onBothStores(t, testFleetRecordRoundTripsAndReopen)
}

func testFleetRecordRoundTripsAndReopen(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	ids := &seqIDs{prefix: "ev"}
	db := open()

	now := testTime
	later := now.Add(2 * time.Minute)
	unrounded := now.In(time.FixedZone("offset", -5*60*60)).Add(456 * time.Nanosecond)
	d1, d2, repo, node1 := seedFleetBase(t, db, now)

	// Add a second objective and KR to verify deterministic ordering on Objectives() and KeyResults().
	o2 := domain.Objective{ID: "o-0", Title: "Earlier sorted objective", Priority: 1, CreatedBy: testActor, CreatedAt: now}
	kr2 := domain.KeyResult{ID: "kr-0", ObjectiveID: o2.ID, Title: "Earlier sorted KR", CreatedBy: testActor, CreatedAt: now}

	// Second node omits QuotaSharing to verify default own_only and nil slices serialize as [].
	node2 := domain.Node{
		ID:           "node-0",
		Rev:          1,
		Owner:        "human-2",
		TokenHash:    testHash("2"),
		RegisteredAt: now,
		LostAt:       &later,
	}
	node2Want := node2
	node2Want.AcceptFrom = []domain.ID{}
	node2Want.Repos = []domain.ID{}
	node2Want.Runtimes = []string{}
	node2Want.Capabilities = []string{}
	node2Want.QuotaSharing = domain.QuotaOwnOnly

	pool1 := domain.PoolSnapshot{
		DeclarationsAt: &now,
		QuotaWindow:    domain.QuotaWindow{Window: "90m", ResetsAt: &later},
		ID:             "pool-b",
		NodeID:         node1.ID,
		Runtime:        "codex",
		Models:         []string{"model-mid", "model-high"},
		AllowedRepos:   []domain.ID{repo.ID},
		Circuit:        domain.CircuitClosed,
		RemainingUnits: domain.Reading[int]{
			Value:     ptr(12),
			Freshness: &unrounded,
			Basis:     ptr(domain.BasisMeasured),
		},
		RemainingFraction: domain.Reading[float64]{
			Value:     ptr(0.75),
			Freshness: &unrounded,
			Basis:     ptr(domain.BasisMeasured),
		},
		LastProbeAt: &now,
		ProbeOK:     ptr(true),
		UpdatedAt:   now,
	}
	pool1Want := pool1
	pool1Want.RemainingUnits.Freshness = &now
	pool1Want.RemainingFraction.Freshness = &now

	pool2 := domain.PoolSnapshot{
		ID:                "pool-a",
		NodeID:            node2.ID,
		Runtime:           "claude",
		Models:            []string{"model-strong"},
		AllowedRepos:      []domain.ID{},
		Circuit:           domain.CircuitOpen,
		IncidentID:        "inc-1",
		RetryAt:           &later,
		RemainingUnits:    domain.Reading[int]{Unavailable: "provider_omitted"},
		RemainingFraction: domain.Reading[float64]{Unavailable: "provider_omitted"},
		LastProbeAt:       &now,
		ProbeOK:           ptr(false),
		UpdatedAt:         now,
	}

	queuedRun := domain.Run{
		ID:             "run-01",
		DossierID:      &d1.ID,
		Role:           domain.RunWorker,
		Runtime:        "codex",
		Model:          ptr("model-mid"),
		ModelTier:      ptr(string(domain.TierMid)),
		NodeID:         "",
		LeaseEpoch:     0,
		RouterStateVer: "phase1-static",
		PolicyPackVer:  "phase1-v1",
		IntentRev:      1,
		ReservedCost:   0.40,
		QueuedAt:       now,
		Provenance:     ptr(domain.RunFromScheduled),
	}.Classified()
	leasedRun := domain.Run{
		ID:                   "run-02",
		DossierID:            &d1.ID,
		Role:                 domain.RunReviewer,
		Runtime:              "claude",
		Model:                ptr("model-mid"),
		ModelTier:            ptr(string(domain.TierMid)),
		NodeID:               node1.ID,
		LeaseEpoch:           1,
		LeaseExpiresAt:       &later,
		SessionID:            "sess-abc",
		PoolID:               pool1.ID,
		ShardKey:             "KR:kr-1",
		WorktreePath:         "/worktrees/d-1/run-02",
		ReviewerIndependence: domain.ReviewerCrossVendor,
		RouterStateVer:       "phase1-static",
		PolicyPackVer:        "phase1-v1",
		IntentRev:            1,
		ReservedCost:         0.25,
		QueuedAt:             now,
	}.Classified()
	coordRun := domain.Run{
		ID:             "run-03",
		Role:           domain.RunCoordinator,
		Runtime:        "claude",
		Model:          ptr("model-strong"),
		ModelTier:      ptr(string(domain.TierStrong)),
		NodeID:         node1.ID,
		LeaseEpoch:     1,
		LeaseExpiresAt: &later,
		ShardKey:       "KR:kr-1",
		RouterStateVer: "phase1-static",
		PolicyPackVer:  "phase1-v1",
		IntentRev:      0,
		ReservedCost:   0.50,
		QueuedAt:       now,
	}.Classified()
	mergeRun := domain.Run{
		ID:             "run-04",
		Role:           domain.RunMerge,
		Runtime:        "merge-runner",
		NodeID:         node1.ID,
		LeaseEpoch:     1,
		LeaseNonceHash: testHash("3"),
		LeaseExpiresAt: &later,
		RouterStateVer: "phase1-static",
		PolicyPackVer:  "phase1-v1",
		IntentRev:      0,
		ReservedCost:   0,
		QueuedAt:       now,
	}.Classified()

	claim1 := domain.PathClaim{
		ID: "claim-a", RepoID: repo.ID, DossierID: d1.ID, RunID: leasedRun.ID,
		Paths: []string{"internal/store/sqlite_fleet.go"}, ClaimedAt: now,
	}
	claim2 := domain.PathClaim{
		ID: "claim-b", RepoID: repo.ID, DossierID: d2.ID, RunID: mergeRun.ID,
		Paths: nil, ClaimedAt: now, ReleasedAt: &later,
	}
	claim2Want := claim2
	claim2Want.Paths = []string{}

	opID := domain.SideEffectOpID(d1.ID, d1.Intent.Rev, domain.ActionPush, "refs/heads/main")
	se := domain.SideEffect{
		OpID: opID, DossierID: d1.ID, RunID: mergeRun.ID, LeaseEpoch: 1,
		LeaseNonceHash: mergeRun.LeaseNonceHash, NodeID: mergeRun.NodeID,
		IntentRev: d1.Intent.Rev, Action: domain.ActionPush, Target: "refs/heads/main",
		Irreversible: true, State: domain.SideEffectRequested, ResultRef: "", Reason: "merge batch",
		RequestedAt: now, UpdatedAt: now,
	}

	alert1 := domain.Alert{
		ID: "alert-1", Kind: domain.AlertFailover, RootCauseKey: "quota_exhausted:pool-a",
		Addressee: testActor.ID, Tier: domain.InboxP1, Message: "Pool A exhausted",
		DossierIDs: []domain.ID{d2.ID, d1.ID}, PoolID: &pool2.ID,
		State: domain.AlertOpen, OpenedAt: now,
	}
	alert1Want := alert1
	alert1Want.DossierIDs = []domain.ID{d1.ID, d2.ID}

	digest1 := domain.Digest{
		ID: "digest-1", Kind: "daily", Addressee: testActor.ID, PeriodKey: "2025-02-03",
		ItemCount: 1, Delivered: false, Unavailable: "notifier_unconfigured", SentAt: now,
	}

	trig1 := domain.WakeTrigger{
		ID: "trig-1", ShardKey: "KR:kr-1", DossierID: d1.ID, IntentRev: 1,
		Cause: domain.WakeAcceptanceFailure, Detail: "probe failed", CreatedAt: now,
	}
	trig2 := domain.WakeTrigger{
		ID: "trig-2", ShardKey: "KR:kr-1", DossierID: d2.ID, IntentRev: 1,
		Cause: domain.WakeReviewBlock, Detail: "P1 finding", CreatedAt: now,
		ConsumedByRunID: &coordRun.ID, ConsumedAt: &later,
	}

	lock1 := domain.ShardLock{
		ShardKey: "KR:kr-1", Epoch: 1, HolderRunID: &coordRun.ID, LeaseExpiresAt: &later,
		Buckets: 2, UnderMergeSince: &now, UpdatedAt: now,
	}

	policyTeam := domain.BudgetPolicy{
		Scope: "team", DailyCapUSD: 100.0, DefaultRunCap: ptr(0.0), DefaultDossierCap: ptr(15.0),
		UpdatedBy: testActor, UpdatedAt: now,
	}
	policyKR := domain.BudgetPolicy{
		Scope: "kr:kr-1", DailyCapUSD: 25.0,
		UpdatedBy: testActor, UpdatedAt: now,
	}

	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertObjective(ctx, o2, event(ids.NewID(), domain.EventOKREntered, domain.EntityObjective, o2.ID)))
		must(t, tx.InsertKeyResult(ctx, kr2, event(ids.NewID(), domain.EventOKREntered, domain.EntityKeyResult, kr2.ID)))
		must(t, tx.InsertNode(ctx, node2, event(ids.NewID(), domain.EventNodeRegistered, domain.EntityNode, node2.ID)))
		must(t, tx.UpsertPool(ctx, pool1, event(ids.NewID(), domain.EventPoolProbeRecorded, domain.EntityPool, pool1.ID)))
		must(t, tx.UpsertPool(ctx, pool2, event(ids.NewID(), domain.EventPoolCircuitOpened, domain.EntityPool, pool2.ID)))
		must(t, tx.InsertRun(ctx, queuedRun, event(ids.NewID(), domain.EventRunQueued, domain.EntityRun, queuedRun.ID)))
		must(t, tx.InsertRun(ctx, leasedRun, event(ids.NewID(), domain.EventRunLeased, domain.EntityRun, leasedRun.ID)))
		must(t, tx.InsertRun(ctx, coordRun, event(ids.NewID(), domain.EventRunLeased, domain.EntityRun, coordRun.ID)))
		must(t, tx.InsertRun(ctx, mergeRun, event(ids.NewID(), domain.EventRunLeased, domain.EntityRun, mergeRun.ID)))
		must(t, tx.InsertPathClaim(ctx, claim1, event(ids.NewID(), domain.EventPathClaimed, domain.EntityPathClaim, claim1.ID)))
		must(t, tx.InsertPathClaim(ctx, claim2, event(ids.NewID(), domain.EventPathClaimed, domain.EntityPathClaim, claim2.ID)))
		must(t, tx.InsertSideEffect(ctx, se, event(ids.NewID(), domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(se.OpID))))
		must(t, tx.InsertAlert(ctx, alert1, event(ids.NewID(), domain.EventAlertOpened, domain.EntityAlert, alert1.ID)))
		must(t, tx.InsertDigest(ctx, digest1, event(ids.NewID(), domain.EventDigestSent, domain.EntityDigest, digest1.ID)))
		must(t, tx.InsertWakeTrigger(ctx, trig1, event(ids.NewID(), domain.EventL2WakeRequested, domain.EntityWakeTrigger, trig1.ID)))
		must(t, tx.InsertWakeTrigger(ctx, trig2, event(ids.NewID(), domain.EventL2WakeRequested, domain.EntityWakeTrigger, trig2.ID)))
		must(t, tx.UpsertShardLock(ctx, 0, lock1, event(ids.NewID(), domain.EventShardLocked, domain.EntityShardLock, domain.ID(lock1.ShardKey))))
		must(t, tx.UpsertBudgetPolicy(ctx, policyTeam, event(ids.NewID(), domain.EventBudgetSet, domain.EntityBudget, domain.ID(policyTeam.Scope))))
		return tx.UpsertBudgetPolicy(ctx, policyKR, event(ids.NewID(), domain.EventBudgetSet, domain.EntityBudget, domain.ID(policyKR.Scope)))
	}))

	// The heartbeat test covers the audit exception; include these in the reopen fixture.
	initialEvents := readEvents(t, db)
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{NodeID: node1.ID, Build: "build-1", LastSeenAt: later}, later.Add(time.Minute), nil, false))
		return tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{NodeID: node2.ID, LastSeenAt: now}, later, nil, false)
	}))

	// Replay the writes whose exact input is also part of this round trip.
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertNode(ctx, node2, event("replay-node", domain.EventNodeRegistered, domain.EntityNode, node2.ID)))
		must(t, tx.UpsertPool(ctx, pool1, event("replay-pool", domain.EventPoolProbeRecorded, domain.EntityPool, pool1.ID)))
		must(t, tx.InsertPathClaim(ctx, claim1, event("replay-claim", domain.EventPathClaimed, domain.EntityPathClaim, claim1.ID)))
		must(t, tx.InsertSideEffect(ctx, se, event("replay-se", domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(se.OpID))))
		must(t, tx.InsertAlert(ctx, alert1, event("replay-alert", domain.EventAlertOpened, domain.EntityAlert, alert1.ID)))
		must(t, tx.InsertDigest(ctx, digest1, event("replay-digest", domain.EventDigestSent, domain.EntityDigest, digest1.ID)))
		must(t, tx.InsertWakeTrigger(ctx, trig1, event("replay-trig", domain.EventL2WakeRequested, domain.EntityWakeTrigger, trig1.ID)))
		must(t, tx.UpsertShardLock(ctx, 1, lock1, event("replay-lock", domain.EventShardLocked, domain.EntityShardLock, domain.ID(lock1.ShardKey))))
		return tx.UpsertBudgetPolicy(ctx, policyTeam, event("replay-budget", domain.EventBudgetSet, domain.EntityBudget, domain.ID(policyTeam.Scope)))
	}))

	must(t, db.Close())
	reopened := open()
	must(t, reopened.View(ctx, func(r Reader) error {
		objs, err := r.Objectives(ctx)
		must(t, err)
		equal(t, len(objs), 2)
		equal(t, objs[0].ID, domain.ID("o-0"))
		equal(t, objs[1].ID, domain.ID("o-1"))

		krs, err := r.KeyResults(ctx)
		must(t, err)
		equal(t, len(krs), 2)
		equal(t, krs[0].ID, domain.ID("kr-0"))
		equal(t, krs[1].ID, domain.ID("kr-1"))

		checkValue(t, d1, r.Dossier, ctx, d1.ID)
		checkValue(t, d2, r.Dossier, ctx, d2.ID)
		checkValue(t, queuedRun, r.Run, ctx, queuedRun.ID)
		checkValue(t, leasedRun, r.Run, ctx, leasedRun.ID)
		checkValue(t, coordRun, r.Run, ctx, coordRun.ID)
		checkValue(t, mergeRun, r.Run, ctx, mergeRun.ID)

		checkValue(t, node1, r.Node, ctx, node1.ID)
		checkValue(t, node2Want, r.Node, ctx, node2.ID)
		checkValue(t, node1, r.NodeByTokenHash, ctx, node1.TokenHash)
		checkValue(t, node2Want, r.NodeByTokenHash, ctx, node2.TokenHash)
		nodes, err := r.Nodes(ctx)
		must(t, err)
		equal(t, nodes, []domain.Node{node2Want, node1})

		hb1 := domain.NodeHeartbeat{NodeID: node1.ID, LastSeenAt: later, Build: "build-1", BuildChangedAt: &later, InstanceChangedAt: later}
		hb2 := domain.NodeHeartbeat{NodeID: node2.ID, LastSeenAt: now, InstanceChangedAt: now}
		checkValue(t, hb1, r.NodeHeartbeat, ctx, node1.ID)
		checkValue(t, hb2, r.NodeHeartbeat, ctx, node2.ID)
		hbs, err := r.NodeHeartbeats(ctx)
		must(t, err)
		equal(t, hbs, []domain.NodeHeartbeat{hb2, hb1})

		checkValue(t, pool1Want, r.Pool, ctx, pool1.ID)
		checkValue(t, pool2, r.Pool, ctx, pool2.ID)
		checkValue(t, []domain.PoolSnapshot{pool2, pool1Want}, r.Pools, ctx, nil)
		checkValue(t, []domain.PoolSnapshot{pool1Want}, r.Pools, ctx, &node1.ID)

		checkValue(t, []domain.PathClaim{claim1, claim2Want}, r.PathClaims, ctx, nil)
		checkValue(t, []domain.PathClaim{claim1, claim2Want}, r.PathClaims, ctx, &repo.ID)
		checkValue(t, []domain.PathClaim{}, r.PathClaims, ctx, ptr(domain.ID("other-repo")))

		checkValue(t, se, r.SideEffect, ctx, opID)
		checkValue(t, []domain.SideEffect{se}, r.SideEffects, ctx, SideEffectFilter{})
		checkValue(t, []domain.SideEffect{se}, r.SideEffects, ctx, SideEffectFilter{DossierID: &d1.ID})
		checkValue(t, []domain.SideEffect{}, r.SideEffects, ctx, SideEffectFilter{DossierID: &d2.ID})

		checkValue(t, alert1Want, r.Alert, ctx, alert1.ID)
		checkValue(t, []domain.Alert{alert1Want}, r.Alerts, ctx, nil)
		checkValue(t, []domain.Alert{alert1Want}, r.Alerts, ctx, ptr(domain.AlertOpen))
		checkValue(t, []domain.Alert{}, r.Alerts, ctx, ptr(domain.AlertResolved))

		checkValue(t, []domain.Digest{digest1}, r.Digests, ctx, "")
		checkValue(t, []domain.Digest{digest1}, r.Digests, ctx, "daily")
		checkValue(t, []domain.Digest{}, r.Digests, ctx, "p1_batch")

		allTrigs, err := r.WakeTriggers(ctx, "", false)
		must(t, err)
		equal(t, allTrigs, []domain.WakeTrigger{trig1, trig2})
		pendingTrigs, err := r.WakeTriggers(ctx, "KR:kr-1", true)
		must(t, err)
		equal(t, pendingTrigs, []domain.WakeTrigger{trig1})

		checkValue(t, lock1, r.ShardLock, ctx, lock1.ShardKey)
		locks, err := r.ShardLocks(ctx)
		must(t, err)
		equal(t, locks, []domain.ShardLock{lock1})

		checkValue(t, policyTeam, r.BudgetPolicy, ctx, "team")
		checkValue(t, policyKR, r.BudgetPolicy, ctx, "kr:kr-1")
		policies, err := r.BudgetPolicies(ctx)
		must(t, err)
		equal(t, policies, []domain.BudgetPolicy{policyKR, policyTeam})
		return nil
	}))
	equal(t, readEvents(t, reopened), initialEvents)
}

func TestFleetRecordHeartbeatNonAuditAndLeaseExtension(t *testing.T) {
	onBothStores(t, testFleetRecordHeartbeatNonAuditAndLeaseExtension)
}

func testFleetRecordHeartbeatNonAuditAndLeaseExtension(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()

	t0 := testTime
	tExp1 := t0.Add(120 * time.Second)
	tHB1 := t0.Add(30 * time.Second)
	tExp2 := tHB1.Add(120 * time.Second)
	tHB2 := t0.Add(60 * time.Second)
	tExp3 := tHB2.Add(120 * time.Second)

	d1, _, _, node1 := seedFleetBase(t, db, t0)
	node2 := makeFleetNode("node-2", "2", t0)

	activeRun := domain.Run{
		ID: "run-active", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex",
		NodeID: node1.ID, LeaseEpoch: 1, LeaseExpiresAt: &tExp1,
		RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", IntentRev: 1, ReservedCost: 0.2, QueuedAt: t0,
	}
	otherNodeRun := domain.Run{
		ID: "run-other-node", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex",
		NodeID: node2.ID, LeaseEpoch: 1, LeaseExpiresAt: &tExp1,
		RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", IntentRev: 1, ReservedCost: 0.2, QueuedAt: t0,
	}
	endedRun := domain.Run{
		ID: "run-ended", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex",
		NodeID: node1.ID, LeaseEpoch: 1, LeaseExpiresAt: &tExp1,
		RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", IntentRev: 1, ReservedCost: 0.2,
		QueuedAt: t0, EndedAt: &tHB1, Outcome: ptr(domain.RunSucceeded),
	}
	queuedRun := domain.Run{
		ID: "run-queued", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex",
		NodeID: "", LeaseEpoch: 0,
		RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", IntentRev: 1, ReservedCost: 0.2, QueuedAt: t0,
	}.Classified()

	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertNode(ctx, node2, event("ev-n2", domain.EventNodeRegistered, domain.EntityNode, node2.ID)))
		must(t, tx.InsertRun(ctx, activeRun, event("ev-r1", domain.EventRunLeased, domain.EntityRun, activeRun.ID)))
		must(t, tx.InsertRun(ctx, otherNodeRun, event("ev-r2", domain.EventRunLeased, domain.EntityRun, otherNodeRun.ID)))
		must(t, tx.InsertRun(ctx, endedRun, event("ev-r3", domain.EventRunCompleted, domain.EntityRun, endedRun.ID)))
		return tx.InsertRun(ctx, queuedRun, event("ev-r4", domain.EventRunQueued, domain.EntityRun, queuedRun.ID))
	}))
	baselineEvents := readEvents(t, db)
	assertNoAuditDelta := func(t *testing.T) {
		t.Helper()
		equal(t, readEvents(t, db), baselineEvents)
		audit := readValue(t, db, func(r Reader) ([]domain.AuditRow, error) { return r.Audit(ctx, AuditFilter{}) })
		equal(t, len(audit), len(baselineEvents))
	}

	tests := []struct {
		name          string
		nodeID        domain.ID
		at            time.Time
		expires       time.Time
		leases        []domain.LeaseHeartbeat
		wantErr       error
		wantSeen      *time.Time
		wantActiveExp time.Time
		wantOtherExp  time.Time
		wantEndedExp  time.Time
		wantQueuedNil bool
	}{
		{
			name:    "unknown node fails with ErrNotFound",
			nodeID:  "missing-node",
			at:      tHB1,
			expires: tExp2,
			leases:  []domain.LeaseHeartbeat{{RunID: activeRun.ID, LeaseEpoch: 1}},
			wantErr: ErrNotFound,
		},
		{
			name:    "mixed batch extends only matching active lease",
			nodeID:  node1.ID,
			at:      tHB1,
			expires: tExp2,
			leases: []domain.LeaseHeartbeat{
				{RunID: activeRun.ID, LeaseEpoch: 1},
				{RunID: otherNodeRun.ID, LeaseEpoch: 1},
				{RunID: endedRun.ID, LeaseEpoch: 1},
				{RunID: queuedRun.ID, LeaseEpoch: 0},
				{RunID: "nonexistent-run", LeaseEpoch: 1},
			},
			wantSeen:      &tHB1,
			wantActiveExp: tExp2,
			wantOtherExp:  tExp1,
			wantEndedExp:  tExp1,
			wantQueuedNil: true,
		},
		{
			name:          "stale epoch does not extend active lease",
			nodeID:        node1.ID,
			at:            tHB2,
			expires:       tExp3,
			leases:        []domain.LeaseHeartbeat{{RunID: activeRun.ID, LeaseEpoch: 99}},
			wantSeen:      &tHB2,
			wantActiveExp: tExp2,
			wantOtherExp:  tExp1,
			wantEndedExp:  tExp1,
			wantQueuedNil: true,
		},
		{
			name:          "matching epoch extends lease further",
			nodeID:        node1.ID,
			at:            tHB2,
			expires:       tExp3,
			leases:        []domain.LeaseHeartbeat{{RunID: activeRun.ID, LeaseEpoch: 1}},
			wantSeen:      &tHB2,
			wantActiveExp: tExp3,
			wantOtherExp:  tExp1,
			wantEndedExp:  tExp1,
			wantQueuedNil: true,
		},
		{
			name:          "earlier timestamps are monotonic and never regress",
			nodeID:        node1.ID,
			at:            t0,
			expires:       tExp1,
			leases:        []domain.LeaseHeartbeat{{RunID: activeRun.ID, LeaseEpoch: 1}},
			wantSeen:      &tHB2,
			wantActiveExp: tExp3,
			wantOtherExp:  tExp1,
			wantEndedExp:  tExp1,
			wantQueuedNil: true,
		},
		{
			name:          "heartbeat at expiry cannot renew the lease",
			nodeID:        node1.ID,
			at:            tExp3,
			expires:       tExp3.Add(120 * time.Second),
			leases:        []domain.LeaseHeartbeat{{RunID: activeRun.ID, LeaseEpoch: 1}},
			wantSeen:      &tExp3,
			wantActiveExp: tExp3,
			wantOtherExp:  tExp1,
			wantEndedExp:  tExp1,
			wantQueuedNil: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{NodeID: tc.nodeID, LastSeenAt: tc.at}, tc.expires, tc.leases, false)
			})
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got err %v, want %v", err, tc.wantErr)
				}
				assertNoAuditDelta(t)
				return
			}
			must(t, err)
			assertNoAuditDelta(t)

			must(t, db.View(ctx, func(r Reader) error {
				hb, err := r.NodeHeartbeat(ctx, tc.nodeID)
				must(t, err)
				equal(t, hb.LastSeenAt, *tc.wantSeen)

				gotActive, err := r.Run(ctx, activeRun.ID)
				must(t, err)
				equal(t, *gotActive.LeaseExpiresAt, tc.wantActiveExp)

				gotOther, err := r.Run(ctx, otherNodeRun.ID)
				must(t, err)
				equal(t, *gotOther.LeaseExpiresAt, tc.wantOtherExp)

				gotEnded, err := r.Run(ctx, endedRun.ID)
				must(t, err)
				equal(t, *gotEnded.LeaseExpiresAt, tc.wantEndedExp)

				gotQueued, err := r.Run(ctx, queuedRun.ID)
				must(t, err)
				equal(t, gotQueued.LeaseExpiresAt == nil, tc.wantQueuedNil)
				return nil
			}))
		})
	}

	// A standalone host can finish its first heartbeat after a worker starts.
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{NodeID: node2.ID, Build: "worker", Instance: "worker-a", LastSeenAt: tHB1}, tExp2, nil, false)
	}))
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{NodeID: node2.ID, Build: "host", Draining: true, LastSeenAt: tHB2}, time.Time{}, nil, true)
	}))
	hb := readValue(t, db, func(r Reader) (domain.NodeHeartbeat, error) { return r.NodeHeartbeat(ctx, node2.ID) })
	if hb.Instance != "worker-a" || hb.Build != "worker" || hb.LastSeenAt != tHB1 || hb.Draining {
		t.Fatal("observer displaced the worker")
	}

	// Verify persistence across reopen.
	must(t, db.Close())
	reopened := open()
	must(t, reopened.View(ctx, func(r Reader) error {
		hb, err := r.NodeHeartbeat(ctx, node1.ID)
		must(t, err)
		equal(t, hb.LastSeenAt, tExp3)
		gotActive, err := r.Run(ctx, activeRun.ID)
		must(t, err)
		equal(t, *gotActive.LeaseExpiresAt, tExp3)
		return nil
	}))
}

func TestFleetLeaseGrantOutboxRollbackAndStaleEpochs(t *testing.T) {
	onBothStores(t, testFleetLeaseGrantOutboxRollbackAndStaleEpochs)
}

func testFleetLeaseGrantOutboxRollbackAndStaleEpochs(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()

	t0 := testTime
	tGrant := t0.Add(5 * time.Second)
	tExp := tGrant.Add(120 * time.Second)
	tLost := tExp.Add(1 * time.Second)

	d1, _, _, node1 := seedFleetBase(t, db, t0)
	queued := domain.Run{
		ID: "run-lease-1", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex",
		Model: ptr("model-mid"), ModelTier: ptr(string(domain.TierMid)),
		NodeID: "", LeaseEpoch: 0,
		RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", IntentRev: 1, ReservedCost: 0.5, QueuedAt: t0,
	}.Classified()
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertRun(ctx, queued, event("ev-queued", domain.EventRunQueued, domain.EntityRun, queued.ID))
	}))
	beforeGrant := readEvents(t, db)

	// Force outbox failure during lease grant and prove rollback leaves run queued with zero new events.
	repair := failWrite(t, db, "outbox", "ev-lease-grant")

	leased := queued
	leased.NodeID = node1.ID
	leased.LeaseEpoch = 1
	leased.LeaseExpiresAt = &tExp
	leased.WorktreePath = "/worktrees/run-lease-1"
	grantEv := event("ev-lease-grant", domain.EventRunLeased, domain.EntityRun, leased.ID)
	grantEv.At = tGrant

	err := db.Update(ctx, func(tx Tx) error {
		return tx.UpdateRun(ctx, 0, leased, grantEv)
	})
	if err == nil {
		t.Fatal("lease grant succeeded despite outbox failure")
	}
	equal(t, readValue(t, db, func(r Reader) (domain.Run, error) { return r.Run(ctx, queued.ID) }), queued)
	equal(t, readEvents(t, db), beforeGrant)

	// Grant the lease cleanly.
	repair()
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateRun(ctx, 0, leased, grantEv)
	}))
	equal(t, readValue(t, db, func(r Reader) (domain.Run, error) { return r.Run(ctx, queued.ID) }), leased)
	equal(t, len(readEvents(t, db)), len(beforeGrant)+1)

	// Reclaim on expiry increments epoch 1 -> 2 and marks lease_lost.
	reclaimed := leased
	reclaimed.LeaseEpoch = 2
	reclaimed.EndedAt = &tLost
	reclaimed.Outcome = ptr(domain.RunLeaseLost)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateRun(ctx, 1, reclaimed, event("ev-lease-lost", domain.EventRunLeaseLost, domain.EntityRun, reclaimed.ID))
	}))
	afterReclaim := readEvents(t, db)

	// Stale epoch 1 receipt and decreasing epoch update are both rejected.
	staleReceipt := leased
	staleReceipt.EndedAt = &tLost
	staleReceipt.Outcome = ptr(domain.RunSucceeded)
	staleReceipt.SessionID = "sess-stale"

	decreasing := reclaimed
	decreasing.LeaseEpoch = 1

	for _, tc := range []struct {
		name      string
		expected  int64
		candidate domain.Run
	}{
		{"stale epoch 1 receipt", 1, staleReceipt},
		{"stale epoch 0 re-grant", 0, leased},
		{"decreasing epoch", 2, decreasing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.UpdateRun(ctx, tc.expected, tc.candidate, event(domain.ID("ev-bad-"+tc.name), domain.EventRunReceipt, domain.EntityRun, tc.candidate.ID))
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
			equal(t, readValue(t, db, func(r Reader) (domain.Run, error) { return r.Run(ctx, queued.ID) }), reclaimed)
			equal(t, readEvents(t, db), afterReclaim)
		})
	}
}

func TestFleetNodeRevisionCASAndConcurrency(t *testing.T) {
	onBothStores(t, testFleetNodeRevisionCASAndConcurrency)
}

func testFleetNodeRevisionCASAndConcurrency(t *testing.T, open func() *ledgerDB) {
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	db := open()
	other := open()

	_, _, _, node1 := seedFleetBase(t, db, testTime)

	// Duplicate token hash on another node conflicts.
	dupToken := makeFleetNode("node-dup", "1", testTime)
	err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertNode(ctx, dupToken, event("ev-dup-token", domain.EventNodeRegistered, domain.EntityNode, dupToken.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate token hash returned %v, want ErrConflict", err)
	}

	// Concurrent UpdateNode CAS race on rev 1 -> 2: exactly one wins.
	beforeRace := readEvents(t, db)
	assertOneCASWinner(t, ctx, db, other, func(i int, tx Tx) error {
		next := node1
		next.Rev = 2
		next.QuotaSharing = []domain.QuotaSharing{domain.QuotaTeamPool, domain.QuotaOwnOnly}[i]
		next.Capabilities = []string{"sandbox", fmt.Sprintf("tag-%d", i)}
		ev := event(domain.ID(fmt.Sprintf("ev-node-race-%d", i)), domain.EventNodeDeclarationChanged, domain.EntityNode, next.ID)
		return tx.UpdateNode(ctx, 1, next, ev)
	})
	equal(t, len(readEvents(t, db)), len(beforeRace)+1)

	current := readValue(t, db, func(r Reader) (domain.Node, error) { return r.Node(ctx, node1.ID) })
	equal(t, current.Rev, domain.Revision(2))

	// Invalid revision updates fail with ErrConflict.
	for _, tc := range []struct {
		name string
		base domain.Revision
		next domain.Revision
		id   domain.ID
	}{
		{"stale base rev", 1, 2, node1.ID},
		{"skipped rev", 2, 4, node1.ID},
		{"same rev", 2, 2, node1.ID},
		{"missing node", 1, 2, "node-missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := current
			candidate.ID = tc.id
			candidate.Rev = tc.next
			err := db.Update(ctx, func(tx Tx) error {
				return tx.UpdateNode(ctx, tc.base, candidate, event("ev-bad-"+domain.ID(tc.name), domain.EventNodeDeclarationChanged, domain.EntityNode, candidate.ID))
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
		})
	}
}

func TestFleetPoolUpsertAndConstraints(t *testing.T) {
	onBothStores(t, testFleetPoolUpsertAndConstraints)
}

func testFleetPoolUpsertAndConstraints(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	_, _, repo, node1 := seedFleetBase(t, db, testTime)

	pool := domain.PoolSnapshot{
		ID: "pool-1", NodeID: node1.ID, Runtime: "codex",
		Models: []string{"m1"}, AllowedRepos: []domain.ID{repo.ID},
		ModelCapabilities: []domain.ModelCapability{{Name: "m1", Price: &domain.ModelPrice{Input: 2, CacheRead: .2, Output: 10}}},
		Circuit:           domain.CircuitClosed,
		RemainingUnits:    domain.Reading[int]{Value: ptr(10), Basis: ptr(domain.BasisMeasured)},
		RemainingFraction: domain.Reading[float64]{Value: ptr(0.5), Basis: ptr(domain.BasisMeasured)},
		UpdatedAt:         testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertPool(ctx, pool, event("ev-pool-1", domain.EventPoolProbeRecorded, domain.EntityPool, pool.ID))
	}))
	afterInsert := readEvents(t, db)

	// Open circuit update writes a new audit/outbox pair.
	later := testTime.Add(time.Minute)
	opened := pool
	opened.Circuit = domain.CircuitOpen
	opened.IncidentID = "inc-429"
	opened.RetryAt = &later
	opened.LastProbeAt = &later
	opened.ProbeOK = ptr(false)
	opened.UpdatedAt = later
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertPool(ctx, opened, event("ev-pool-open", domain.EventPoolCircuitOpened, domain.EntityPool, opened.ID))
	}))
	equal(t, len(readEvents(t, db)), len(afterInsert)+1)
	equal(t, readValue(t, db, func(r Reader) (domain.PoolSnapshot, error) { return r.Pool(ctx, pool.ID) }), opened)

	// Replay is a no-op.
	afterOpen := readEvents(t, db)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertPool(ctx, opened, event("ev-pool-open-replay", domain.EventPoolCircuitOpened, domain.EntityPool, opened.ID))
	}))
	equal(t, readEvents(t, db), afterOpen)

	// Invalid probe pair and missing node are rejected and rolled back.
	badProbe := opened
	badProbe.ProbeOK = nil
	missingNode := opened
	missingNode.ID = "pool-bad-node"
	missingNode.NodeID = "node-missing"
	for _, tc := range []struct {
		name string
		p    domain.PoolSnapshot
	}{
		{"last_probe_at without probe_ok", badProbe},
		{"missing node fk", missingNode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.UpsertPool(ctx, tc.p, event("ev-bad-"+domain.ID(tc.name), domain.EventPoolProbeRecorded, domain.EntityPool, tc.p.ID))
			})
			if err == nil {
				t.Fatal("accepted invalid pool snapshot")
			}
			equal(t, readEvents(t, db), afterOpen)
		})
	}
}

func TestFleetPathClaimsLifecycle(t *testing.T) { onBothStores(t, testFleetPathClaimsLifecycle) }

func testFleetPathClaimsLifecycle(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d1, d2, repo, node1 := seedFleetBase(t, db, testTime)

	run := domain.Run{
		ID: "run-claim", DossierID: &d1.ID, Role: domain.RunWorker, Runtime: "codex",
		NodeID: node1.ID, LeaseEpoch: 1, LeaseExpiresAt: ptr(testTime.Add(2 * time.Minute)),
		RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", IntentRev: 1, ReservedCost: 0.1, QueuedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertRun(ctx, run, event("ev-run-c", domain.EventRunLeased, domain.EntityRun, run.ID))
	}))

	claim := domain.PathClaim{
		ID: "pc-1", RepoID: repo.ID, DossierID: d1.ID, RunID: run.ID,
		Paths: []string{}, ClaimedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertPathClaim(ctx, claim, event("ev-pc-1", domain.EventPathClaimed, domain.EntityPathClaim, claim.ID))
	}))

	releasedAt := testTime.Add(10 * time.Second)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.ReleasePathClaim(ctx, claim.ID, releasedAt, event("ev-pc-rel", domain.EventPathReleased, domain.EntityPathClaim, claim.ID))
	}))
	claim.ReleasedAt = &releasedAt
	claims := readValue(t, db, func(r Reader) ([]domain.PathClaim, error) { return r.PathClaims(ctx, &repo.ID) })
	equal(t, claims, []domain.PathClaim{claim})
	byDossier := func(r Reader) ([]domain.PathClaim, error) { return r.DossierPathClaims(ctx, d1.ID) }
	active := func(r Reader) ([]domain.PathClaim, error) { return r.ActivePathClaims(ctx) }
	equal(t, readValue(t, db, byDossier), []domain.PathClaim{claim})
	equal(t, len(readValue(t, db, active)), 0)
	afterRelease := readEvents(t, db)

	// Releasing again or releasing a missing claim fails with ErrConflict.
	for _, tc := range []struct {
		name string
		id   domain.ID
		at   time.Time
	}{
		{"already released", claim.ID, releasedAt.Add(time.Second)},
		{"missing claim", "pc-missing", releasedAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.ReleasePathClaim(ctx, tc.id, tc.at, event("ev-bad-"+domain.ID(tc.name), domain.EventPathReleased, domain.EntityPathClaim, tc.id))
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
			equal(t, readEvents(t, db), afterRelease)
		})
	}

	// Releasing before claimed_at violates CHECK and rolls back.
	claim2 := domain.PathClaim{
		ID: "pc-2", RepoID: repo.ID, DossierID: d1.ID, RunID: run.ID,
		Paths: []string{"a.go"}, ClaimedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertPathClaim(ctx, claim2, event("ev-pc-2", domain.EventPathClaimed, domain.EntityPathClaim, claim2.ID))
	}))
	equal(t, readValue(t, db, active), []domain.PathClaim{claim2})
	equal(t, readValue(t, db, byDossier), []domain.PathClaim{claim, claim2})
	equal(t, len(readValue(t, db, func(r Reader) ([]domain.PathClaim, error) {
		return r.DossierPathClaims(ctx, d2.ID)
	})), 0)
	err := db.Update(ctx, func(tx Tx) error {
		return tx.ReleasePathClaim(ctx, claim2.ID, testTime.Add(-time.Second), event("ev-pc-2-bad", domain.EventPathReleased, domain.EntityPathClaim, claim2.ID))
	})
	if err == nil {
		t.Fatal("accepted released_at < claimed_at")
	}
}

func TestFleetSideEffectOpIDIdempotencyAndStateCAS(t *testing.T) {
	onBothStores(t, testFleetSideEffectOpIDIdempotencyAndStateCAS)
}

func testFleetSideEffectOpIDIdempotencyAndStateCAS(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d1, _, _, node1 := seedFleetBase(t, db, testTime)

	run1 := domain.Run{
		ID: "run-m1", Role: domain.RunMerge, Runtime: "merge-runner",
		NodeID: node1.ID, LeaseEpoch: 1, LeaseExpiresAt: ptr(testTime.Add(2 * time.Minute)),
		RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1", IntentRev: 0, ReservedCost: 0, QueuedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertRun(ctx, run1, event("ev-rm1", domain.EventRunLeased, domain.EntityRun, run1.ID))
	}))

	opID := domain.SideEffectOpID(d1.ID, d1.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	se := domain.SideEffect{
		OpID: opID, DossierID: d1.ID, RunID: run1.ID, LeaseEpoch: 1,
		IntentRev: d1.Intent.Rev, Action: domain.ActionMerge, Target: "refs/heads/main",
		Irreversible: true, State: domain.SideEffectRequested,
		RequestedAt: testTime, UpdatedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertSideEffect(ctx, se, event("ev-se-req", domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(opID)))
	}))
	afterInsert := readEvents(t, db)

	// Identical OpID replay is idempotent and writes zero extra events.
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertSideEffect(ctx, se, event("ev-se-req-replay", domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(opID)))
	}))
	equal(t, readEvents(t, db), afterInsert)

	// Conflicting inserts: same OpID with different fields, or different OpID with same tuple.
	sameOpDiffFields := se
	sameOpDiffFields.Reason = "mutated"
	diffOpSameTuple := se
	diffOpSameTuple.OpID = testHash("c")
	for _, tc := range []struct {
		name string
		item domain.SideEffect
	}{
		{"same op_id different fields", sameOpDiffFields},
		{"different op_id same tuple", diffOpSameTuple},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.InsertSideEffect(ctx, tc.item, event("ev-se-bad-"+domain.ID(tc.name), domain.EventSideEffectRequested, domain.EntitySideEffect, domain.ID(tc.item.OpID)))
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
			equal(t, readEvents(t, db), afterInsert)
		})
	}

	// State CAS transitions: requested -> fence_rejected -> outcome_unknown -> committed.
	t1 := testTime.Add(10 * time.Second)
	rejected := se
	rejected.State = domain.SideEffectFenceRejected
	rejected.Reason = "stale_epoch"
	rejected.UpdatedAt = t1
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateSideEffect(ctx, domain.SideEffectRequested, rejected, event("ev-se-rej", domain.EventSideEffectFenceRejected, domain.EntitySideEffect, domain.ID(opID)))
	}))
	equal(t, readValue(t, db, func(r Reader) (domain.SideEffect, error) { return r.SideEffect(ctx, opID) }), rejected)

	// Stale expected state fails with ErrConflict.
	t2 := testTime.Add(20 * time.Second)
	committed := rejected
	committed.State = domain.SideEffectCommitted
	committed.ResultRef = "refs/heads/main@deadbeef"
	committed.Reason = ""
	committed.UpdatedAt = t2
	err := db.Update(ctx, func(tx Tx) error {
		return tx.UpdateSideEffect(ctx, domain.SideEffectRequested, committed, event("ev-se-stale", domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(opID)))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale expected state got %v, want ErrConflict", err)
	}

	// Matching expected state transitions cleanly and replays idempotently.
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateSideEffect(ctx, domain.SideEffectFenceRejected, committed, event("ev-se-commit", domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(opID)))
	}))
	afterCommit := readEvents(t, db)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateSideEffect(ctx, domain.SideEffectCommitted, committed, event("ev-se-commit-replay", domain.EventSideEffectCommitted, domain.EntitySideEffect, domain.ID(opID)))
	}))
	equal(t, readEvents(t, db), afterCommit)
	equal(t, readValue(t, db, func(r Reader) (domain.SideEffect, error) { return r.SideEffect(ctx, opID) }), committed)
}

func TestFleetAlertRootCauseUniquenessAndMembership(t *testing.T) {
	onBothStores(t, testFleetAlertRootCauseUniquenessAndMembership)
}

func testFleetAlertRootCauseUniquenessAndMembership(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d1, d2, _, _ := seedFleetBase(t, db, testTime)

	a1 := domain.Alert{
		ID: "alert-1", Kind: domain.AlertFailover, RootCauseKey: "quota_exhausted:pool-a",
		Addressee: testActor.ID, Tier: domain.InboxP1, Message: "Pool A quota exhausted",
		DossierIDs: []domain.ID{d1.ID}, State: domain.AlertOpen, OpenedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertAlert(ctx, a1, event("ev-a1", domain.EventAlertOpened, domain.EntityAlert, a1.ID))
	}))
	afterA1 := readEvents(t, db)

	// Duplicate open (kind, root_cause_key) under a new ID is rejected with ErrConflict.
	dupOpen := a1
	dupOpen.ID = "alert-dup"
	err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertAlert(ctx, dupOpen, event("ev-a-dup", domain.EventAlertOpened, domain.EntityAlert, dupOpen.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate open root cause got %v, want ErrConflict", err)
	}
	equal(t, readEvents(t, db), afterA1)

	// Different kind with same root_cause_key, and same kind with different root_cause_key, are both allowed.
	otherKind := a1
	otherKind.ID = "alert-kind"
	otherKind.Kind = domain.AlertCredentialInvalid
	otherRoot := a1
	otherRoot.ID = "alert-root"
	otherRoot.RootCauseKey = "quota_exhausted:pool-b"
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertAlert(ctx, otherKind, event("ev-a-kind", domain.EventAlertOpened, domain.EntityAlert, otherKind.ID)))
		return tx.InsertAlert(ctx, otherRoot, event("ev-a-root", domain.EventAlertOpened, domain.EntityAlert, otherRoot.ID))
	}))

	// UpdateAlert adding a second affected dossier while keeping alert open writes audit/outbox and persists membership.
	beforeMemberUpdate := readEvents(t, db)
	a1Updated := a1
	a1Updated.DossierIDs = []domain.ID{d2.ID, d1.ID}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAlert(ctx, domain.AlertOpen, a1Updated, event("ev-a1-add-d2", domain.EventInboxAggregated, domain.EntityAlert, a1.ID))
	}))
	equal(t, len(readEvents(t, db)), len(beforeMemberUpdate)+1)
	gotA1 := readValue(t, db, func(r Reader) (domain.Alert, error) { return r.Alert(ctx, a1.ID) })
	equal(t, gotA1.DossierIDs, []domain.ID{d1.ID, d2.ID})

	// Clearing just the membership also persists an audit/outbox pair.
	beforeClear := readEvents(t, db)
	gotA1.DossierIDs = nil
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAlert(ctx, domain.AlertOpen, gotA1, event("ev-a1-clear", domain.EventInboxAggregated, domain.EntityAlert, a1.ID))
	}))
	equal(t, len(readEvents(t, db)), len(beforeClear)+1)
	gotA1 = readValue(t, db, func(r Reader) (domain.Alert, error) { return r.Alert(ctx, a1.ID) })
	equal(t, gotA1.DossierIDs, []domain.ID{})

	// Resolving a1 frees the open (kind, root_cause_key) uniqueness slot.
	resolvedAt := testTime.Add(5 * time.Minute)
	a1Resolved := gotA1
	a1Resolved.State = domain.AlertResolved
	a1Resolved.ResolvedAt = &resolvedAt
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAlert(ctx, domain.AlertOpen, a1Resolved, event("ev-a1-resolve", domain.EventAlertResolved, domain.EntityAlert, a1.ID))
	}))

	// Stale UpdateAlert expecting AlertOpen conflicts.
	err = db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAlert(ctx, domain.AlertOpen, a1Resolved, event("ev-a1-stale", domain.EventAlertResolved, domain.EntityAlert, a1.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale alert update got %v, want ErrConflict", err)
	}

	// New open alert with the same (kind, root_cause_key) succeeds after resolution.
	aNew := a1
	aNew.ID = "alert-new-incident"
	aNew.OpenedAt = resolvedAt.Add(time.Minute)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.InsertAlert(ctx, aNew, event("ev-a-new", domain.EventAlertOpened, domain.EntityAlert, aNew.ID))
	}))

	// Reopening a1 while aNew is open collides with alerts_open_root_cause and fails with ErrConflict.
	reopenA1 := a1Resolved
	reopenA1.State = domain.AlertOpen
	reopenA1.ResolvedAt = nil
	err = db.Update(ctx, func(tx Tx) error {
		return tx.UpdateAlert(ctx, domain.AlertResolved, reopenA1, event("ev-a1-reopen", domain.EventAlertOpened, domain.EntityAlert, a1.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("reopening conflicting root cause got %v, want ErrConflict", err)
	}
}

func TestFleetDigestsUniqueness(t *testing.T) { onBothStores(t, testFleetDigestsUniqueness) }

func testFleetDigestsUniqueness(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()

	dDaily := domain.Digest{
		ID: "dig-1", Kind: "daily", Addressee: testActor.ID, PeriodKey: "2025-02-03",
		ItemCount: 0, Delivered: true, SentAt: testTime,
	}
	dP1 := domain.Digest{
		ID: "dig-2", Kind: "p1_batch", Addressee: testActor.ID, PeriodKey: "2025-02-03T12",
		ItemCount: 3, Delivered: false, Unavailable: "notifier_unconfigured", SentAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertDigest(ctx, dDaily, event("ev-dig-1", domain.EventDigestSent, domain.EntityDigest, dDaily.ID)))
		return tx.InsertDigest(ctx, dP1, event("ev-dig-2", domain.EventDigestSent, domain.EntityDigest, dP1.ID))
	}))
	after := readEvents(t, db)

	// Duplicate (kind, addressee, period_key) under a different ID conflicts.
	dup := dDaily
	dup.ID = "dig-dup"
	err := db.Update(ctx, func(tx Tx) error {
		return tx.InsertDigest(ctx, dup, event("ev-dig-dup", domain.EventDigestSent, domain.EntityDigest, dup.ID))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate digest period got %v, want ErrConflict", err)
	}
	equal(t, readEvents(t, db), after)

	must(t, db.View(ctx, func(r Reader) error {
		checkValue(t, []domain.Digest{dDaily, dP1}, r.Digests, ctx, "")
		checkValue(t, []domain.Digest{dDaily}, r.Digests, ctx, "daily")
		checkValue(t, []domain.Digest{dP1}, r.Digests, ctx, "p1_batch")
		return nil
	}))
}

func TestFleetWakeTriggersAndBatchConsume(t *testing.T) {
	onBothStores(t, testFleetWakeTriggersAndBatchConsume)
}

func testFleetWakeTriggersAndBatchConsume(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d1, d2, _, node1 := seedFleetBase(t, db, testTime)

	coord1 := domain.Run{
		ID: "run-coord-1", Role: domain.RunCoordinator, Runtime: "claude", Model: ptr("model-strong"),
		NodeID: node1.ID, LeaseEpoch: 1, LeaseExpiresAt: ptr(testTime.Add(2 * time.Minute)),
		ShardKey: "KR:kr-1", RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1",
		IntentRev: 0, ReservedCost: 0.3, QueuedAt: testTime,
	}
	coord2 := coord1
	coord2.ID = "run-coord-2"
	t1 := domain.WakeTrigger{
		ID: "wt-1", ShardKey: "KR:kr-1", DossierID: d1.ID, IntentRev: 1,
		Cause: domain.WakeAcceptanceFailure, Detail: "check failed", CreatedAt: testTime,
	}
	t2 := domain.WakeTrigger{
		ID: "wt-2", ShardKey: "KR:kr-1", DossierID: d2.ID, IntentRev: 1,
		Cause: domain.WakeInconclusive, Detail: "verifier inconclusive", CreatedAt: testTime,
	}
	t3 := domain.WakeTrigger{
		ID: "wt-3", ShardKey: "KR:kr-2", DossierID: d2.ID, IntentRev: 1,
		Cause: domain.WakeCoordination, Detail: "cross-dossier", CreatedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertRun(ctx, coord1, event("ev-c1", domain.EventRunLeased, domain.EntityRun, coord1.ID)))
		must(t, tx.InsertRun(ctx, coord2, event("ev-c2", domain.EventRunLeased, domain.EntityRun, coord2.ID)))
		must(t, tx.InsertWakeTrigger(ctx, t1, event("ev-wt1", domain.EventL2WakeRequested, domain.EntityWakeTrigger, t1.ID)))
		must(t, tx.InsertWakeTrigger(ctx, t2, event("ev-wt2", domain.EventL2WakeRequested, domain.EntityWakeTrigger, t2.ID)))
		return tx.InsertWakeTrigger(ctx, t3, event("ev-wt3", domain.EventL2WakeRequested, domain.EntityWakeTrigger, t3.ID))
	}))

	consumedAt := testTime.Add(60 * time.Second)
	// Duplicate IDs in slice are deduplicated; consumes wt-1 and wt-2 atomically under coord1.
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.ConsumeWakeTriggers(ctx, []domain.ID{t2.ID, t1.ID, t1.ID}, coord1.ID, consumedAt,
			event("ev-woken-1", domain.EventL2Woken, domain.EntityRun, coord1.ID))
	}))
	checkCursor := func(want int64) {
		t.Helper()
		must(t, db.View(ctx, func(r Reader) error {
			got, err := r.LatestWakeCursor(ctx, coord1.ShardKey)
			must(t, err)
			equal(t, got, want)
			got, err = r.LatestWakeCursor(ctx, t3.ShardKey)
			must(t, err)
			equal(t, got, int64(0))
			return nil
		}))
	}
	wakeCursor := readValue(t, db, func(r Reader) (int64, error) { return r.LatestOutboxCursor(ctx) })
	checkCursor(wakeCursor)
	afterConsume := readEvents(t, db)

	// Exact replay leaves audit/outbox unchanged.
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.ConsumeWakeTriggers(ctx, []domain.ID{t1.ID, t2.ID}, coord1.ID, consumedAt,
			event("ev-woken-1-replay", domain.EventL2Woken, domain.EntityRun, coord1.ID))
	}))
	equal(t, readEvents(t, db), afterConsume)

	// Failure cases: empty list, wrong entity kind, already consumed by another run, partial batch (rolls back pending wt-3).
	for _, tc := range []struct {
		name  string
		ids   []domain.ID
		runID domain.ID
		ev    domain.AuditRow
	}{
		{"empty trigger ids", nil, coord2.ID, event("ev-bad-empty", domain.EventL2Woken, domain.EntityRun, coord2.ID)},
		{"wrong entity kind", []domain.ID{t3.ID}, coord2.ID, event("ev-bad-kind", domain.EventL2Woken, domain.EntityWakeTrigger, coord2.ID)},
		{"already consumed by other run", []domain.ID{t1.ID}, coord2.ID, event("ev-bad-double", domain.EventL2Woken, domain.EntityRun, coord2.ID)},
		{"partial batch rolls back pending", []domain.ID{t1.ID, t3.ID}, coord2.ID, event("ev-bad-partial", domain.EventL2Woken, domain.EntityRun, coord2.ID)},
		{"missing trigger id", []domain.ID{"wt-missing"}, coord2.ID, event("ev-bad-missing", domain.EventL2Woken, domain.EntityRun, coord2.ID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.ConsumeWakeTriggers(ctx, tc.ids, tc.runID, consumedAt, tc.ev)
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
			equal(t, readEvents(t, db), afterConsume)
		})
	}

	// Verify wt-3 is still pending while wt-1 and wt-2 are consumed.
	must(t, db.View(ctx, func(r Reader) error {
		pendingAll, err := r.WakeTriggers(ctx, "", true)
		must(t, err)
		equal(t, pendingAll, []domain.WakeTrigger{t3})

		pendingKR1, err := r.WakeTriggers(ctx, "KR:kr-1", true)
		must(t, err)
		equal(t, pendingKR1, []domain.WakeTrigger{})

		allKR1, err := r.WakeTriggers(ctx, "KR:kr-1", false)
		must(t, err)
		equal(t, len(allKR1), 2)
		equal(t, *allKR1[0].ConsumedByRunID, coord1.ID)
		equal(t, *allKR1[1].ConsumedByRunID, coord1.ID)
		return nil
	}))
}

func TestFleetShardLockEpochCASAndConcurrency(t *testing.T) {
	onBothStores(t, testFleetShardLockEpochCASAndConcurrency)
}

func testFleetShardLockEpochCASAndConcurrency(t *testing.T, open func() *ledgerDB) {
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	db := open()
	other := open()

	_, _, _, node1 := seedFleetBase(t, db, testTime)
	coord1 := domain.Run{
		ID: "run-sl-1", Role: domain.RunCoordinator, Runtime: "claude", Model: ptr("model-strong"),
		NodeID: node1.ID, LeaseEpoch: 1, LeaseExpiresAt: ptr(testTime.Add(2 * time.Minute)),
		ShardKey: "KR:kr-1", RouterStateVer: "phase1-static", PolicyPackVer: "phase1-v1",
		IntentRev: 0, ReservedCost: 0.3, QueuedAt: testTime,
	}
	coord2 := coord1
	coord2.ID = "run-sl-2"
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.InsertRun(ctx, coord1, event("ev-sl-r1", domain.EventRunLeased, domain.EntityRun, coord1.ID)))
		return tx.InsertRun(ctx, coord2, event("ev-sl-r2", domain.EventRunLeased, domain.EntityRun, coord2.ID))
	}))

	// Initial insert at epoch 0 (bucket tracking without holder) -> defaults Buckets 0 to 1.
	tExp := testTime.Add(2 * time.Minute)
	initLock := domain.ShardLock{ShardKey: "KR:kr-1", Epoch: 0, UpdatedAt: testTime}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertShardLock(ctx, 0, initLock, event("ev-sl-0", domain.EventShardLocked, domain.EntityShardLock, "KR:kr-1"))
	}))
	got0 := readValue(t, db, func(r Reader) (domain.ShardLock, error) { return r.ShardLock(ctx, "KR:kr-1") })
	equal(t, got0.Buckets, 1)

	// Upgrade epoch 0 -> 1 acquiring holder lease.
	held := domain.ShardLock{
		ShardKey: "KR:kr-1", Epoch: 1, HolderRunID: &coord1.ID, LeaseExpiresAt: &tExp,
		Buckets: 2, UpdatedAt: testTime.Add(time.Second),
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertShardLock(ctx, 0, held, event("ev-sl-1", domain.EventShardLocked, domain.EntityShardLock, "KR:kr-1"))
	}))
	equal(t, readValue(t, db, func(r Reader) (domain.ShardLock, error) { return r.ShardLock(ctx, "KR:kr-1") }), held)

	// Concurrent epoch CAS race at expectedEpoch 1 -> 2 across two handles: exactly 1 succeeds.
	beforeRace := readEvents(t, db)
	assertOneCASWinner(t, ctx, db, other, func(i int, tx Tx) error {
		holder := []domain.ID{coord1.ID, coord2.ID}[i]
		next := held
		next.Epoch = 2
		next.HolderRunID = &holder
		next.LeaseExpiresAt = ptr(tExp.Add(time.Duration(i+1) * time.Minute))
		next.UpdatedAt = testTime.Add(5 * time.Second)
		ev := event(domain.ID(fmt.Sprintf("ev-sl-race-%d", i)), domain.EventShardLocked, domain.EntityShardLock, "KR:kr-1")
		return tx.UpsertShardLock(ctx, 1, next, ev)
	})
	equal(t, len(readEvents(t, db)), len(beforeRace)+1)

	// Release lock at epoch 2 -> 3.
	mergeSince := testTime.Add(10 * time.Second)
	released := domain.ShardLock{
		ShardKey: "KR:kr-1", Epoch: 3, Buckets: 2, UnderMergeSince: &mergeSince, UpdatedAt: mergeSince,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertShardLock(ctx, 2, released, event("ev-sl-rel", domain.EventShardReleased, domain.EntityShardLock, "KR:kr-1"))
	}))
	equal(t, readValue(t, db, func(r Reader) (domain.ShardLock, error) { return r.ShardLock(ctx, "KR:kr-1") }), released)
	afterRelease := readEvents(t, db)

	// Table-driven stale / invalid epoch rejections.
	for _, tc := range []struct {
		name     string
		expected int64
		lock     domain.ShardLock
	}{
		{"stale initial insert on held/existing shard", 0, held},
		{"stale expected epoch", 2, released},
		{"negative expected epoch", -1, released},
		{"decreasing epoch", 3, held},
		{"non-zero expected on missing shard", 1, domain.ShardLock{ShardKey: "KR:missing", Epoch: 2, Buckets: 1, UpdatedAt: testTime}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.UpsertShardLock(ctx, tc.expected, tc.lock,
					event("ev-sl-bad-"+domain.ID(tc.name), domain.EventShardLocked, domain.EntityShardLock, domain.ID(tc.lock.ShardKey)))
			})
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("got %v, want ErrConflict", err)
			}
			equal(t, readEvents(t, db), afterRelease)
		})
	}

	// CHECK violation: holder without lease_expires_at rolls back.
	badHolder := released
	badHolder.Epoch = 4
	badHolder.HolderRunID = &coord1.ID
	badHolder.LeaseExpiresAt = nil
	err := db.Update(ctx, func(tx Tx) error {
		return tx.UpsertShardLock(ctx, 3, badHolder, event("ev-sl-bad-check", domain.EventShardLocked, domain.EntityShardLock, "KR:kr-1"))
	})
	if err == nil {
		t.Fatal("accepted holder_run_id without lease_expires_at")
	}
	equal(t, readEvents(t, db), afterRelease)
}

func TestFleetBudgetPolicyUpsertAndHumanOnlyGuard(t *testing.T) {
	onBothStores(t, testFleetBudgetPolicyUpsertAndHumanOnlyGuard)
}

func testFleetBudgetPolicyUpsertAndHumanOnlyGuard(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()

	initial := domain.BudgetPolicy{
		Scope: "team", DailyCapUSD: 50.0, DefaultRunCap: ptr(2.5), DefaultDossierCap: ptr(10.0),
		UpdatedBy: testActor, UpdatedAt: testTime,
	}
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertBudgetPolicy(ctx, initial, event("ev-b1", domain.EventBudgetSet, domain.EntityBudget, "team"))
	}))
	equal(t, readValue(t, db, func(r Reader) (domain.BudgetPolicy, error) { return r.BudgetPolicy(ctx, "team") }), initial)

	// Upsert updates existing policy in place with a new audit/outbox row.
	updated := initial
	updated.DailyCapUSD = 75.0
	updated.DefaultRunCap = nil
	updated.UpdatedAt = testTime.Add(time.Hour)
	beforeUpdate := readEvents(t, db)
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertBudgetPolicy(ctx, updated, event("ev-b2", domain.EventBudgetSet, domain.EntityBudget, "team"))
	}))
	equal(t, len(readEvents(t, db)), len(beforeUpdate)+1)
	equal(t, readValue(t, db, func(r Reader) (domain.BudgetPolicy, error) { return r.BudgetPolicy(ctx, "team") }), updated)
	afterUpdate := readEvents(t, db)

	// Identical replay is a no-op.
	must(t, db.Update(ctx, func(tx Tx) error {
		return tx.UpsertBudgetPolicy(ctx, updated, event("ev-b2-replay", domain.EventBudgetSet, domain.EntityBudget, "team"))
	}))
	equal(t, readEvents(t, db), afterUpdate)

	// Forbidden zone (SPEC §6.10): non-human principals and invalid caps must fail.
	for _, tc := range []struct {
		name   string
		policy domain.BudgetPolicy
	}{
		{"l3 principal rejected", domain.BudgetPolicy{Scope: "team", DailyCapUSD: 99, UpdatedBy: domain.Principal{ID: "l3-1", Kind: domain.PrincipalL3}, UpdatedAt: testTime}},
		{"kernel principal rejected", domain.BudgetPolicy{Scope: "team", DailyCapUSD: 99, UpdatedBy: domain.Principal{ID: "kernel", Kind: domain.PrincipalKernel}, UpdatedAt: testTime}},
		{"run principal rejected", domain.BudgetPolicy{Scope: "team", DailyCapUSD: 99, UpdatedBy: domain.Principal{ID: "run-1", Kind: domain.PrincipalRun}, UpdatedAt: testTime}},
		{"node principal rejected", domain.BudgetPolicy{Scope: "team", DailyCapUSD: 99, UpdatedBy: domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}, UpdatedAt: testTime}},
		{"zero daily cap rejected", domain.BudgetPolicy{Scope: "team", DailyCapUSD: 0, UpdatedBy: testActor, UpdatedAt: testTime}},
		{"negative daily cap rejected", domain.BudgetPolicy{Scope: "team", DailyCapUSD: -10, UpdatedBy: testActor, UpdatedAt: testTime}},
		{"negative default run cap rejected", domain.BudgetPolicy{Scope: "team", DailyCapUSD: 50, DefaultRunCap: ptr(-1.0), UpdatedBy: testActor, UpdatedAt: testTime}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.Update(ctx, func(tx Tx) error {
				return tx.UpsertBudgetPolicy(ctx, tc.policy, event("ev-bad-"+domain.ID(tc.name), domain.EventBudgetSet, domain.EntityBudget, domain.ID(tc.policy.Scope)))
			})
			if err == nil {
				t.Fatal("accepted invalid budget policy")
			}
			equal(t, readEvents(t, db), afterUpdate)
			equal(t, readValue(t, db, func(r Reader) (domain.BudgetPolicy, error) { return r.BudgetPolicy(ctx, "team") }), updated)
		})
	}
}

// A hosted L3 heartbeat with no restart scheduled stores its zero times as NULL; reading
// it back must not fail (it once broke the whole Team view).
func TestHostedL3HeartbeatWithZeroTimesReadsBack(t *testing.T) {
	onBothStores(t, testHostedL3HeartbeatWithZeroTimesReadsBack)
}

func testHostedL3HeartbeatWithZeroTimesReadsBack(t *testing.T, open func() *ledgerDB) {
	usage := []domain.HostedUsageReading{{HostedTokenUsage: domain.HostedTokenUsage{Session: "example", Tokens: new(int64(7))}, At: testTime}}
	db := open()
	ctx := t.Context()
	must(t, db.Update(ctx, func(tx Tx) error {
		writer, ok := tx.(interface {
			RecordHostedL3Heartbeat(context.Context, domain.HostedL3Heartbeat) error
		})
		if !ok {
			t.Fatal("hosted liveness must be writable inside the ledger transaction")
		}
		return writer.RecordHostedL3Heartbeat(ctx, domain.HostedL3Heartbeat{MemberID: "m1", NodeID: "n1", Epoch: 1, LastSeenAt: testTime, Usage: usage, Problem: "no session"})
	}))
	must(t, db.View(ctx, func(r Reader) error {
		hbs, err := r.HostedL3Heartbeats(ctx)
		must(t, err)
		equal(t, len(hbs), 1)
		equal(t, hbs[0].NextRestartAt.IsZero(), true)
		equal(t, reflect.DeepEqual(hbs[0].Usage, usage), true)
		equal(t, hbs[0].Problem, "no session")
		return nil
	}))
}
