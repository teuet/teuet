package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// TestHeartbeatRecordsRuntimeSessionBeforeReceipt covers the first half of SPEC §8.7 (SPEC §8.3): the node agent reports the runtime session id on the first lease
// heartbeat after the adapter emits it, and L0 records it on the run outside the audit log,
// the same way it already records last_event_at. The session must stay readable once the run
// ends, even without a receipt, so a later resume hint can still copy it forward.
func TestHeartbeatRecordsRuntimeSessionBeforeReceipt(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
	}))(t)

	ff.create()
	check(t, ff.svc.Sweep(ctx))

	lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if !lease.Leased {
		t.Fatalf("expected a lease, got %+v", lease)
	}
	run := *lease.Run
	if run.SessionID != "" {
		t.Fatalf("fresh lease must not already carry a session id: %+v", run)
	}

	// The first heartbeat that carries the adapter's session id stores it on the run,
	// unaudited, before any receipt arrives.
	before := len(ff.db.tx.events)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
		NodeID: ff.node.ID,
		Leases: []domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, SessionID: "sess-123"}},
	}))(t)
	equal(t, "heartbeat writes zero audit rows", len(ff.db.tx.events), before)
	equal(t, "session id recorded on the run", ff.db.tx.runs[run.ID].SessionID, "sess-123")

	// A later heartbeat without a session id (or a different one) never overwrites the
	// recorded value: it is set once, the first time the adapter reports it.
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
		NodeID: ff.node.ID,
		Leases: []domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, SessionID: "sess-456"}},
	}))(t)
	equal(t, "session id is set once, not overwritten", ff.db.tx.runs[run.ID].SessionID, "sess-123")

	// The run is now revoked by lease expiry (no receipt ever arrives): the session id
	// recorded before the loss is still readable afterward.
	ff.clock.advanceWithSweeps(t, ff.svc, ff.clock.at.Add(dispatch.LeaseTTL+time.Second))
	check(t, ff.svc.Sweep(ctx))
	revoked := ff.db.tx.runs[run.ID]
	if revoked.EndedAt == nil || revoked.Outcome == nil || *revoked.Outcome != domain.RunLeaseLost {
		t.Fatalf("expected the run to be revoked for lease loss, got %+v", revoked)
	}
	equal(t, "session id survives the revoke", revoked.SessionID, "sess-123")
}
