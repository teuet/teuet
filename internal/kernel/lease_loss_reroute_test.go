package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// Lease loss re-dispatches without consuming rework budget (SPEC §8.4), so nothing
// else bounds a dossier that keeps losing its lease on the same broken arm; left
// alone, the kernel re-queues the same doomed pool forever (the overnight incident
// this fixes: 272 worker runs ending lease_lost, no progress for nine hours, while
// another eligible arm sat idle). Once consecutive lease_lost attempts reach the
// circuit-breaker threshold, L0 must try a different eligible arm before holding.
func TestRepeatedLeaseLossReroutes(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
	}))(t)
	node2 := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-2", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-2-token")),
		AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"fake"}, Capabilities: []string{"git"},
	}))(t)
	node2Act := domain.Principal{ID: node2.ID, Kind: domain.PrincipalNode}
	unwrap(ff.svc.ReportProbe(ctx, node2Act, ReportProbeRequest{
		PoolID: "pool-b", NodeID: node2.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
	}))(t)

	d := ff.create()
	check(t, ff.svc.Sweep(ctx))

	// Round 1 and 2: below the circuit-breaker threshold, the lost lease simply
	// re-queues (static tie-break keeps picking pool-a, the only pool node-1 owns).
	for round := 0; round < 2; round++ {
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !lease.Leased || lease.Run.PoolID != domain.ID("pool-a") {
			t.Fatalf("round %d: expected a lease on pool-a, got %+v", round, lease)
		}
		ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
		check(t, ff.svc.Sweep(ctx))
		got := ff.dossier(d.ID)
		if got.State == domain.DossierParked {
			t.Fatalf("round %d: parked before the circuit-breaker threshold: %+v", round, got.ParkReason)
		}
	}

	// Round 3 hits the threshold (3 consecutive lease_lost attempts): node-2's
	// pool-b is still eligible, so the kernel re-routes to it instead of leasing
	// pool-a a fourth time.
	lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if !lease.Leased || lease.Run.PoolID != domain.ID("pool-a") {
		t.Fatalf("round 3: expected a lease on pool-a, got %+v", lease)
	}
	ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	check(t, ff.svc.Sweep(ctx))

	got := ff.dossier(d.ID)
	if got.State == domain.DossierParked {
		t.Fatalf("parked even though an alternate arm (pool-b) was eligible: %+v", got.ParkReason)
	}
	if len(got.Attempts) != 3 {
		t.Fatalf("attempts = %d, want 3 consecutive environment attempts", len(got.Attempts))
	}
	for _, a := range got.Attempts {
		if a.FailureClass == nil || *a.FailureClass != domain.FailureEnvironment || a.CountsAgainstBudget {
			t.Fatalf("attempt = %+v, want an uncounted environment attempt", a)
		}
	}

	if lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t); lease.Leased {
		t.Fatalf("node-1 (pool-a) must not lease the rerouted run: %+v", lease.Run)
	}
	rerouted := unwrap(ff.svc.PullLease(ctx, node2Act, PullLeaseRequest{NodeID: node2.ID}))(t)
	if !rerouted.Leased || rerouted.Run.PoolID != domain.ID("pool-b") {
		t.Fatalf("expected the rerouted run to lease on pool-b, got %+v", rerouted)
	}
}

// With no other eligible arm, the kernel holds instead of leasing the same
// doomed pool forever: the dossier parks with a backoff reactivation and a loop
// alert, exactly like the existing environment circuit breaker (SPEC §4.5).
func TestRepeatedLeaseLossHoldsWithoutAnAlternateArm(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-a", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
	}))(t)

	d := ff.create()
	check(t, ff.svc.Sweep(ctx))

	for round := 0; round < 3; round++ {
		lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
		if !lease.Leased {
			t.Fatalf("round %d: expected a lease", round)
		}
		ff.clock.at = ff.clock.at.Add(dispatch.LeaseTTL + time.Second)
		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
		check(t, ff.svc.Sweep(ctx))
	}

	got := ff.dossier(d.ID)
	if got.State != domain.DossierParked {
		t.Fatalf("state = %s, want parked once no alternate arm exists", got.State)
	}
	if got.ParkReason == nil || got.ParkReason.Kind != domain.ParkEnvironment {
		t.Fatalf("park reason = %+v, want environment", got.ParkReason)
	}
	alerts := unwrap(ff.db.tx.Alerts(ctx, ptr(domain.AlertOpen)))(t)
	found := false
	for _, a := range alerts {
		if a.Kind == domain.AlertLoop && a.RootCauseKey == "loop:environment:"+string(d.ID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected an open loop alert, got %+v", alerts)
	}
	if lease := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t); lease.Leased {
		t.Fatalf("a parked dossier must not keep leasing: %+v", lease.Run)
	}
}
