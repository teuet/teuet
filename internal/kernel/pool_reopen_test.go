package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestMovedRunsChooseAgainWhenPoolOpens(t *testing.T) {
	ctx := t.Context()
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

	// Register one node serving two vendor pools: pool-alice (codex, cheaper) and pool-bob (claude).
	node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID:           "node-alice",
		Owner:        owner.ID,
		TokenHash:    domain.SHA256Hex([]byte("alice-token")),
		AcceptFrom:   []domain.ID{owner.ID},
		Repos:        []domain.ID{"*"},
		Runtimes:     []string{"codex", "claude"},
		QuotaSharing: domain.QuotaOwnOnly,
	}))(t)
	nodeAct := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(ff.svc.Heartbeat(ctx, nodeAct, HeartbeatRequest{NodeID: node.ID, Runtimes: []string{"codex", "claude"}}))(t)

	aliceProbe := ReportProbeRequest{
		PoolID:            "pool-alice",
		NodeID:            node.ID,
		Runtime:           "codex",
		Models:            []string{"codex-mid"},
		ModelCapabilities: []domain.ModelCapability{{Name: "codex-mid", Tier: domain.TierMid, Cost: ptr(1.0)}},
		AllowedRepos:      []domain.ID{"*"},
		OK:                true,
		RemainingUnits:    ptr(10),
		CapacityUnits:     ptr(10),
	}
	bobProbe := ReportProbeRequest{
		PoolID:            "pool-bob",
		NodeID:            node.ID,
		Runtime:           "claude",
		Models:            []string{"claude-mid"},
		ModelCapabilities: []domain.ModelCapability{{Name: "claude-mid", Tier: domain.TierMid, Cost: ptr(5.0)}},
		AllowedRepos:      []domain.ID{"*"},
		OK:                true,
		RemainingUnits:    ptr(10),
		CapacityUnits:     ptr(10),
	}
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, aliceProbe))(t)
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, bobProbe))(t)

	dMoved := ff.create()
	dLeased := ff.create()
	check(t, ff.svc.Sweep(ctx))

	movedRun := unwrap(ff.db.tx.Runs(ctx, &dMoved.ID))(t)[0]
	leasedRun := unwrap(ff.db.tx.Runs(ctx, &dLeased.ID))(t)[0]
	equal(t, "dMoved initially queued on pool-alice", movedRun.PoolID, domain.ID("pool-alice"))
	equal(t, "dLeased initially queued on pool-alice", leasedRun.PoolID, domain.ID("pool-alice"))

	// Close pool-alice for quota with a long reset (2h > 30m wait window), so Sweep moves queued runs to pool-bob.
	ff.clock.at = ff.clock.at.Add(time.Minute)
	closedAlice := aliceProbe
	closedAlice.OK = false
	closedAlice.ErrorClass = "quota"
	closedAlice.RemainingUnits = ptr(0)
	closedAlice.RetryAt = ptr(ff.clock.at.Add(2 * time.Hour))
	closedAlice.QuotaWindow = domain.QuotaWindow{Window: "5h", ResetsAt: closedAlice.RetryAt}
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, closedAlice))(t)

	check(t, ff.svc.Sweep(ctx))
	movedRun = unwrap(ff.db.tx.Run(ctx, movedRun.ID))(t)
	leasedRun = unwrap(ff.db.tx.Run(ctx, leasedRun.ID))(t)
	equal(t, "dMoved moved to pool-bob", movedRun.PoolID, domain.ID("pool-bob"))
	equal(t, "dLeased moved to pool-bob", leasedRun.PoolID, domain.ID("pool-bob"))

	// A new item queued while pool-alice is closed starts on pool-bob and was never moved.
	dNew := ff.create()
	check(t, ff.svc.Sweep(ctx))
	newRun := unwrap(ff.db.tx.Runs(ctx, &dNew.ID))(t)[0]
	equal(t, "dNew queued on pool-bob", newRun.PoolID, domain.ID("pool-bob"))

	// Lease one of the moved runs on pool-bob; the other stays queued.
	pull := unwrap(ff.svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: node.ID}))(t)
	if !pull.Leased || pull.Run == nil {
		t.Fatalf("expected a lease on pool-bob")
	}
	leasedID := pull.Run.ID
	queuedID := movedRun.ID
	if leasedID == movedRun.ID {
		queuedID = leasedRun.ID
	}

	// Opening 1: pool-alice recovers with positive quota.
	ff.clock.at = ff.clock.at.Add(time.Minute)
	openAlice := aliceProbe
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, openAlice))(t)

	// In the opening transaction, the moved queued run chose pool-alice again; leased and newly queued runs stay untouched.
	gotQueued := unwrap(ff.db.tx.Run(ctx, queuedID))(t)
	gotLeased := unwrap(ff.db.tx.Run(ctx, leasedID))(t)
	gotNew := unwrap(ff.db.tx.Run(ctx, newRun.ID))(t)
	equal(t, "moved queued run returned to pool-alice", gotQueued.PoolID, domain.ID("pool-alice"))
	equal(t, "moved queued run still queued", gotQueued.LeaseEpoch, int64(0))
	equal(t, "leased run untouched", gotLeased.PoolID, domain.ID("pool-bob"))
	equal(t, "leased run still leased", gotLeased.LeaseEpoch, int64(1))
	equal(t, "newly queued run stays on pool-bob", gotNew.PoolID, domain.ID("pool-bob"))

	// Opening 2: close pool-alice again, move queuedID to pool-bob, then make pool-bob cheaper
	// so queuedID's choice does not change when pool-alice opens.
	ff.clock.at = ff.clock.at.Add(time.Minute)
	unwrap(ff.svc.Heartbeat(ctx, nodeAct, HeartbeatRequest{NodeID: node.ID, Runtimes: []string{"codex", "claude"}}))(t)
	closedAlice.RetryAt = ptr(ff.clock.at.Add(2 * time.Hour))
	closedAlice.QuotaWindow = domain.QuotaWindow{Window: "5h", ResetsAt: closedAlice.RetryAt}
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, closedAlice))(t)
	check(t, ff.svc.Sweep(ctx))
	equal(t, "queued run moved to pool-bob before second opening", unwrap(ff.db.tx.Run(ctx, queuedID))(t).PoolID, domain.ID("pool-bob"))

	cheapBob := bobProbe
	cheapBob.ModelCapabilities = []domain.ModelCapability{{Name: "claude-mid", Tier: domain.TierMid, Cost: ptr(0.5)}}
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, cheapBob))(t)

	failoversBefore := len(unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunFailover}}))(t))
	ff.clock.at = ff.clock.at.Add(time.Minute)
	unwrap(ff.svc.Heartbeat(ctx, nodeAct, HeartbeatRequest{NodeID: node.ID, Runtimes: []string{"codex", "claude"}}))(t)
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, openAlice))(t)
	equal(t, "unchanged choice stays on pool-bob", unwrap(ff.db.tx.Run(ctx, queuedID))(t).PoolID, domain.ID("pool-bob"))
	failoversAfter := len(unwrap(ff.db.tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRunFailover}}))(t))
	equal(t, "unchanged choice emits no failover event", failoversAfter, failoversBefore)

	// Opening 3 (another opening after a closure where queuedID was NOT moved away from pool-alice):
	// even if pool-alice becomes cheaper again, queuedID is not re-chosen because it was already on pool-bob.
	ff.clock.at = ff.clock.at.Add(time.Minute)
	unwrap(ff.svc.Heartbeat(ctx, nodeAct, HeartbeatRequest{NodeID: node.ID, Runtimes: []string{"codex", "claude"}}))(t)
	closedAlice.RetryAt = ptr(ff.clock.at.Add(2 * time.Hour))
	closedAlice.QuotaWindow = domain.QuotaWindow{Window: "5h", ResetsAt: closedAlice.RetryAt}
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, closedAlice))(t)

	ff.clock.at = ff.clock.at.Add(time.Minute)
	unwrap(ff.svc.Heartbeat(ctx, nodeAct, HeartbeatRequest{NodeID: node.ID, Runtimes: []string{"codex", "claude"}}))(t)
	cheapestAlice := openAlice
	cheapestAlice.ModelCapabilities = []domain.ModelCapability{{Name: "codex-mid", Tier: domain.TierMid, Cost: ptr(0.1)}}
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, cheapestAlice))(t)
	equal(t, "run not moved during later closure stays on pool-bob", unwrap(ff.db.tx.Run(ctx, queuedID))(t).PoolID, domain.ID("pool-bob"))
}
