package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// nodeAlertsFixture is a minimal fleet-mode fixture (Broker set so fleetMode() is true, Audit set
// so Sweep runs the detector catalog) for the node heartbeat instance/draining and node_lost/
// node_flapping/node_duplicate behaviors (dossier id-RQEXXBEOJ45EZJ3NTX2OD34RLK).
type nodeAlertsFixture struct {
	*fixture
	ids *sequentialIDs
}

func newNodeAlertsFixture(t *testing.T) *nodeAlertsFixture {
	t.Helper()
	clock := &manualClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	db := &testStore{}
	svc := New(db, clock, ids, Config{
		Broker: broker.New(ids),
		Audit:  audit.New(ids),
	}, testSteer{ids: ids}, nil)
	return &nodeAlertsFixture{fixture: &fixture{t: t, db: db, clock: clock, svc: svc}, ids: ids}
}

func (f *nodeAlertsFixture) registerNode(id string) domain.Node {
	f.t.Helper()
	return unwrap(f.svc.RegisterNode(f.t.Context(), owner, RegisterNodeRequest{
		ID:        domain.ID(id),
		Owner:     owner.ID,
		TokenHash: domain.SHA256Hex([]byte("secret-token-" + id)),
	}))(f.t)
}

func (f *nodeAlertsFixture) heartbeat(nodeID domain.ID, instance string, draining bool) error {
	f.t.Helper()
	_, err := f.svc.Heartbeat(f.t.Context(), domain.Principal{ID: nodeID, Kind: domain.PrincipalNode},
		HeartbeatRequest{NodeID: nodeID, Instance: instance, Draining: draining})
	return err
}

func (f *nodeAlertsFixture) openAlert(kind domain.AlertKind, rootCauseKey string) (domain.Alert, bool) {
	for _, a := range f.db.tx.alerts {
		if a.Kind == kind && a.RootCauseKey == rootCauseKey && a.State == domain.AlertOpen {
			return a, true
		}
	}
	return domain.Alert{}, false
}

// TestDrainedNodeGoingQuietRaisesNoAlert: a node's final heartbeat sets draining=true; once it
// then goes quiet, L0 records node.lost with reason "drained" and raises nothing, even well past
// the node_lost grace period (SPEC §5.1, §8.3, §9.3).
func TestDrainedNodeGoingQuietRaisesNoAlert(t *testing.T) {
	f := newNodeAlertsFixture(t)
	ctx := f.t.Context()
	node := f.registerNode("node-drained")

	check(t, f.heartbeat(node.ID, "inst-1", true))
	check(t, f.svc.Sweep(ctx))

	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL + time.Second)
	check(t, f.svc.Sweep(ctx))

	gotNode := f.db.tx.nodes[node.ID]
	if gotNode.LostAt == nil {
		t.Fatal("node did not go node.lost after its heartbeat stopped")
	}
	var reason string
	for _, ev := range f.db.tx.events {
		if ev.Kind == domain.EventNodeLost && ev.EntityID == node.ID {
			reason = ev.Detail.ReasonCode
		}
	}
	equal(t, "node.lost reason", reason, "drained")

	// Well past the grace period, still nothing: a drained node's node.lost never pages.
	f.clock.at = f.clock.at.Add(audit.NodeLostGrace + time.Minute)
	check(t, f.svc.Sweep(ctx))
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
		t.Fatal("drained node's node.lost raised node_lost")
	}
}

// TestCrashedNodeAlertsOwnerAfterGrace: silence without a draining final heartbeat raises one
// node_lost P1 to the owner once the grace period passes, and recovery resolves it (SPEC §5.1,
// §8.3).
func TestCrashedNodeAlertsOwnerAfterGrace(t *testing.T) {
	f := newNodeAlertsFixture(t)
	ctx := f.t.Context()
	node := f.registerNode("node-crashed")

	check(t, f.heartbeat(node.ID, "inst-1", false))
	check(t, f.svc.Sweep(ctx))

	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL + time.Second)
	check(t, f.svc.Sweep(ctx))
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
		t.Fatal("node_lost raised before its grace period elapsed")
	}

	f.clock.at = f.clock.at.Add(audit.NodeLostGrace)
	check(t, f.svc.Sweep(ctx))
	alert, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID))
	if !ok {
		t.Fatal("no node_lost alert after the grace period elapsed")
	}
	equal(t, "node_lost addressee", alert.Addressee, owner.ID)
	equal(t, "node_lost tier", alert.Tier, domain.InboxP1)

	// Recovery resolves it.
	check(t, f.heartbeat(node.ID, "inst-1", false))
	check(t, f.svc.Sweep(ctx))
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
		t.Fatal("node_lost stayed open after node.recovered")
	}
}

// TestRestartWithoutDrainRaisesNoDuplicate: a node ID's heartbeat replacing one non-draining
// instance with another, with no drain in between (a crash, `kill`, or `systemd restart`),
// raises nothing: the first sighting of a new instance can't tell a dead old process from a
// live one (SPEC §5.1 node_duplicate, requirement 1).
func TestRestartWithoutDrainRaisesNoDuplicate(t *testing.T) {
	f := newNodeAlertsFixture(t)
	node := f.registerNode("node-restart")

	check(t, f.heartbeat(node.ID, "inst-A", false))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-B", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); ok {
		t.Fatal("a plain restart without drain raised node_duplicate")
	}
}

// TestAlternatingInstancesRaiseDuplicate: A's heartbeat replaced by B's raises nothing (same as
// an ordinary restart), but A heartbeating again while B is still live confirms two processes
// are genuinely alternating and raises node_duplicate P0 (SPEC §5.1 node_duplicate,
// requirement 2).
func TestAlternatingInstancesRaiseDuplicate(t *testing.T) {
	f := newNodeAlertsFixture(t)
	node := f.registerNode("node-alternating")

	check(t, f.heartbeat(node.ID, "inst-A", false))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-B", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); ok {
		t.Fatal("A replaced by B alone raised node_duplicate")
	}

	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-A", false))
	alert, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID))
	if !ok {
		t.Fatal("A heartbeating again while B was still live did not raise node_duplicate")
	}
	equal(t, "node_duplicate tier", alert.Tier, domain.InboxP0)
}

// TestTwoLiveInstancesRaiseDuplicateButDrainOverlapDoesNot: a draining old instance next to a
// fresh one is the normal upgrade overlap and stays silent, never reaching the alternation that
// raises node_duplicate (SPEC §5.1, §8.3, §9.3).
func TestTwoLiveInstancesRaiseDuplicateButDrainOverlapDoesNot(t *testing.T) {
	f := newNodeAlertsFixture(t)
	overlap := f.registerNode("node-overlap")

	// A draining old instance alongside a fresh one: the normal upgrade overlap, silent.
	check(t, f.heartbeat(overlap.ID, "inst-C", true))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(overlap.ID, "inst-D", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(overlap.ID)); ok {
		t.Fatal("a draining old instance next to a new one raised node_duplicate")
	}

	// inst-C drained, so it is forgotten; inst-C reappearing now is just another plain
	// restart-without-drain suspicion, not a confirmed duplicate.
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(overlap.ID, "inst-C", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(overlap.ID)); ok {
		t.Fatal("a drained instance's reappearance alone raised node_duplicate")
	}
}

// TestDuplicateResolvesAfterSingleInstanceForLeaseTTL: once node_duplicate has fired, the same
// instance heartbeating alone for a full lease TTL resolves it on its own, reason
// "single_instance" (SPEC §5.1 node_duplicate, requirement 3).
func TestDuplicateResolvesAfterSingleInstanceForLeaseTTL(t *testing.T) {
	f := newNodeAlertsFixture(t)
	node := f.registerNode("node-resolves")

	check(t, f.heartbeat(node.ID, "inst-A", false))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-B", false))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-A", false))
	alert, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID))
	if !ok {
		t.Fatal("alternating instances did not raise node_duplicate")
	}

	// Short of a full lease TTL since inst-A became sole again: still open.
	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL - time.Second)
	check(t, f.heartbeat(node.ID, "inst-A", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); !ok {
		t.Fatal("node_duplicate resolved before a full lease TTL of a single instance")
	}

	// A full lease TTL of inst-A alone: resolves.
	f.clock.at = f.clock.at.Add(2 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-A", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); ok {
		t.Fatal("node_duplicate stayed open after a full lease TTL of a single instance")
	}
	for _, ev := range f.db.tx.events {
		if ev.Kind == domain.EventAlertResolved && ev.EntityID == alert.ID {
			equal(t, "node_duplicate resolve reason", ev.Detail.ReasonCode, "single_instance")
			return
		}
	}
	t.Fatal("no alert_resolved event recorded for node_duplicate")
}

func TestLegacyNodeDuplicateResolvesWhenSingle(t *testing.T) {
	f := newNodeAlertsFixture(t)
	node := f.registerNode("node-legacy")
	check(t, f.heartbeat(node.ID, "inst-a", false))
	_, err := write(t.Context(), f.svc.(*service), owner, func(c command) (struct{}, error) {
		_, err := c.upsertOperationalAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID), node.Owner, domain.InboxP0, "duplicate", nil, nil)
		return struct{}{}, err
	})
	check(t, err)
	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL)
	check(t, f.heartbeat(node.ID, "inst-a", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); ok {
		t.Fatal("legacy duplicate remains open")
	}
}
func TestRetiredNodeNodeLostResolves(t *testing.T) {
	f := newNodeAlertsFixture(t)
	node := f.registerNode("node-retired")
	check(t, f.heartbeat(node.ID, "inst-a", false))
	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL + time.Second)
	check(t, f.svc.Sweep(t.Context()))
	f.clock.at = f.clock.at.Add(audit.NodeLostGrace)
	check(t, f.svc.Sweep(t.Context()))
	alert, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID))
	if !ok {
		t.Fatal("missing lost alert")
	}
	check(t, f.svc.RetireNode(t.Context(), owner, RetireNodeRequest{NodeID: node.ID}))
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
		t.Fatal("lost alert remains open")
	}
	for _, ev := range f.db.tx.events {
		if ev.Kind == domain.EventAlertResolved && ev.EntityID == alert.ID && ev.Detail.ReasonCode == "retired" {
			check(t, f.svc.Sweep(t.Context()))
			if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
				t.Fatal("retired node alerted again")
			}
			return
		}
	}
	t.Fatal("missing retirement resolution")
}

// TestRetiredNodeStaleLostAlertResolvesOnSweep: a node retired before this fix added
// RetireNode's inline resolve -- its node_lost alert left open on record -- is swept clean by
// the next detector run and never raised again (SPEC §5.1, §8.3, §9.3, requirement 3). The
// retirement event is appended directly, bypassing RetireNode, to reproduce that live case.
func TestRetiredNodeStaleLostAlertResolvesOnSweep(t *testing.T) {
	f := newNodeAlertsFixture(t)
	node := f.registerNode("node-legacy-retired")
	check(t, f.heartbeat(node.ID, "inst-a", false))
	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL + time.Second)
	check(t, f.svc.Sweep(t.Context()))
	f.clock.at = f.clock.at.Add(audit.NodeLostGrace)
	check(t, f.svc.Sweep(t.Context()))
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); !ok {
		t.Fatal("missing lost alert")
	}

	_, err := write(t.Context(), f.svc.(*service), owner, func(c command) (struct{}, error) {
		ev := c.event(domain.EventNodeRetired, domain.EntityNode, node.ID, nil)
		ev.Detail.ReasonCode = "retired"
		return struct{}{}, c.tx.AppendEvent(t.Context(), ev)
	})
	check(t, err)
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); !ok {
		t.Fatal("alert unexpectedly already resolved before any sweep")
	}

	check(t, f.svc.Sweep(t.Context()))
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
		t.Fatal("stale node_lost for a retired node survived a sweep")
	}

	f.clock.at = f.clock.at.Add(audit.NodeLostGrace + time.Hour)
	check(t, f.svc.Sweep(t.Context()))
	if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
		t.Fatal("retired node raised node_lost again")
	}
}

func TestQuotaProbeErrorIsFailoverNotCredential(t *testing.T) {
	f := newNodeAlertsFixture(t)
	node := f.registerNode("node-quota")
	_, err := f.svc.ReportProbe(t.Context(), domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, ReportProbeRequest{PoolID: "pool-quota", NodeID: node.ID, Runtime: "fake", ErrorClass: "quota"})
	check(t, err)
	check(t, f.svc.Sweep(t.Context()))
	if _, ok := f.openAlert(domain.AlertFailover, "quota_exhausted:pool-quota"); !ok {
		t.Fatal("missing quota failover")
	}
	if _, ok := f.openAlert(domain.AlertCredentialInvalid, "credential_invalid:pool-quota"); ok {
		t.Fatal("quota raised credential alert")
	}
}
