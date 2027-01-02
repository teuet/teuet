package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/store"
)

func newNodeFixture(t *testing.T) *fixture {
	t.Helper()
	clock := &manualClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	db := &testStore{}
	svc := New(db, clock, ids, Config{}, testSteer{ids: ids}, nil)
	return &fixture{t: t, db: db, clock: clock, svc: svc, ids: ids}
}

func (f *fixture) registerNode(id string) domain.Node {
	f.t.Helper()
	return unwrap(f.svc.RegisterNode(f.t.Context(), owner, RegisterNodeRequest{
		ID:        domain.ID(id),
		Owner:     owner.ID,
		TokenHash: domain.SHA256Hex([]byte("secret-token-" + id)),
	}))(f.t)
}

func (f *fixture) heartbeat(nodeID domain.ID, instance string, draining bool) error {
	f.t.Helper()
	_, err := f.svc.Heartbeat(f.t.Context(), domain.Principal{ID: nodeID, Kind: domain.PrincipalNode},
		HeartbeatRequest{NodeID: nodeID, Instance: instance, Draining: draining})
	return err
}

func (f *fixture) openAlert(kind domain.AlertKind, rootCauseKey string) (domain.Alert, bool) {
	for _, a := range f.db.tx.alerts {
		if a.Kind == kind && a.RootCauseKey == rootCauseKey && a.State == domain.AlertOpen {
			return a, true
		}
	}
	return domain.Alert{}, false
}

func TestSweepLedgerSpace(t *testing.T) {
	f := newNodeFixture(t)
	s := f.svc.(*service)
	s.cfg.LocalOwner = "alice"
	space := LedgerSpace{Directory: "ledger-home", Size: 500_000_000, Free: 1_700_000_000}
	var readErr error
	reads := 0
	s.cfg.ReadLedgerSpace = func() (LedgerSpace, error) {
		reads++
		return space, readErr
	}
	sweep := func(elapsed time.Duration) {
		t.Helper()
		f.clock.at = f.clock.at.Add(elapsed)
		check(t, f.svc.Sweep(t.Context()))
	}
	f.clock.at = f.clock.at.Add(59 * time.Minute)
	sweep(0)
	first, ok := f.openAlert(domain.AlertNotice, noticeLedgerSpace)
	if !ok || first.Addressee != "alice" || !strings.Contains(first.Message, "1.70 GB") ||
		!strings.Contains(first.Message, space.Directory) || !strings.Contains(first.Message, "Writes and upgrades fail") {
		t.Fatalf("ledger notice = %+v", first)
	}
	space.Free = 1_500_000_000
	sweep(2 * time.Minute)
	equal(t, "reads across the hour boundary", reads, 1)
	sweep(58 * time.Minute)
	equal(t, "hourly reads", reads, 2)
	space.Free = 2_000_000_000
	readErr = errors.New("unavailable")
	sweep(time.Hour)
	sweep(time.Minute)
	equal(t, "reads after failure", reads, 3)
	equal(t, "notices during shortage", len(f.db.tx.alerts), 1)
	equal(t, "unchanged opening message", f.db.tx.alerts[first.ID].Message, first.Message)
	equal(t, "state after failed reading", f.db.tx.alerts[first.ID].State, domain.AlertOpen)

	readErr = nil
	sweep(59 * time.Minute)
	equal(t, "at four times the file size", f.db.tx.alerts[first.ID].State, domain.AlertResolved)
	space.Size, space.Free = 100_000_000, 999_999_999
	sweep(time.Hour)
	second, ok := f.openAlert(domain.AlertNotice, noticeLedgerSpace)
	if !ok || second.ID == first.ID {
		t.Fatal("expected a new notice below 1 GB")
	}
	space.Free = 1_000_000_000
	sweep(time.Hour)
	equal(t, "at 1 GB", f.db.tx.alerts[second.ID].State, domain.AlertResolved)
}

// TestDrainedNodeGoingQuietRaisesNoAlert: a node's final heartbeat sets draining=true; once it
// then goes quiet, L0 records node.lost with reason "drained" and raises nothing, even well past
// the node_lost grace period (SPEC §5.1, §8.3, §9.3).
func TestDrainedNodeGoingQuietRaisesNoAlert(t *testing.T) {
	f := newNodeFixture(t)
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
	f := newNodeFixture(t)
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

func TestSupervisorOutlivesWorker(t *testing.T) {
	for _, heldWork := range []bool{false, true} {
		name := "idle worker"
		if heldWork {
			name = "worker with a lease"
		}
		t.Run(name, func(t *testing.T) {
			f := newFleetFixture(t)
			svc := f.svc.(*service)
			svc.cfg.Dispatch = dispatch.New(f.ids)
			ctx := t.Context()
			req := HeartbeatRequest{NodeID: f.node.ID, Instance: "worker"}
			worker := func() { unwrap(svc.Heartbeat(ctx, f.nodeAct, req))(t) }
			supervisor := func() {
				unwrap(svc.Heartbeat(ctx, f.nodeAct, HeartbeatRequest{
					NodeID: f.node.ID, Instance: "supervisor", Hosting: true, HostRuntime: new("fake"),
				}))(t)
			}
			pull := func() PullLeaseResult {
				return unwrap(svc.PullLease(ctx, f.nodeAct, PullLeaseRequest{
					NodeID: f.node.ID, Instance: req.Instance,
				}))(t)
			}
			status := func() domain.NodeStatus {
				now := unwrap(svc.Now(ctx, owner.ID))(t)
				return (*now.Nodes.Value)[0]
			}
			alert := func() (domain.Alert, bool) {
				return f.openAlert(domain.AlertNodeLost, "node_lost:"+string(f.node.ID))
			}

			unwrap(svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)
			unwrap(svc.ReportProbe(ctx, f.nodeAct, ReportProbeRequest{
				PoolID: "pool-1", NodeID: f.node.ID, Runtime: "fake", OK: true, Models: []string{"fake-model"},
			}))(t)
			worker()
			supervisor()
			d := f.create()
			check(t, svc.Sweep(ctx))
			if heldWork {
				started := pull()
				if !started.Leased || started.Run.Role != domain.RunWorker {
					t.Fatal("worker did not lease the item before stopping")
				}
			}

			f.clock.advanceWithSweeps(t, svc, f.clock.at.Add(dispatch.LeaseTTL+time.Second))
			supervisor()
			check(t, svc.Sweep(ctx))
			if heldWork {
				runs := unwrap(f.db.tx.Runs(ctx, &d.ID))(t)
				if !slices.ContainsFunc(runs, func(r domain.Run) bool {
					return r.Outcome != nil && *r.Outcome == domain.RunLeaseLost
				}) {
					t.Fatal("the worker's run should have lost its lease")
				}
			}

			f.clock.at = f.clock.at.Add(audit.NodeLostGrace)
			supervisor()
			check(t, svc.Sweep(ctx))
			a, open := alert()
			if open != heldWork {
				t.Errorf("open node_lost = %v, want %v: %s", open, heldWork, a.Message)
			}
			if heldWork && (!strings.Contains(a.Message, "worker stopped") || !strings.Contains(a.Message, "supervisor still runs")) {
				t.Errorf("node_lost did not describe the worker and supervisor: %q", a.Message)
			}
			node := status()
			equal(t, "worker unavailable", node.Healthy, false)
			equal(t, "supervisor-only status", node.SupervisorOnly, true)
			equal(t, "online node count", *unwrap(svc.Now(ctx, owner.ID))(t).NodeHealth.Value, 1)
			team := unwrap(svc.TeamView(ctx, TeamFilter{}))(t)
			equal(t, "team shows supervisor-only node", team.Nodes[0].SupervisorOnly, true)
			if node.LostAt != nil {
				t.Error("node shown as lost while the supervisor is running")
			}
			equal(t, "offline worker gets no lease", pull().Leased, false)

			if heldWork {
				replacement := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
					ID: "spare", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("spare")),
					AcceptFrom: f.node.AcceptFrom, Repos: f.node.Repos, Runtimes: f.node.Runtimes, Capabilities: f.node.Capabilities,
				}))(t)
				actor := domain.Principal{Kind: domain.PrincipalNode, ID: replacement.ID}
				unwrap(svc.ReportProbe(ctx, actor, ReportProbeRequest{
					PoolID: "pool-2", NodeID: replacement.ID, Runtime: "fake", OK: true, Models: []string{"fake-model"},
				}))(t)
				unwrap(svc.Heartbeat(ctx, actor, HeartbeatRequest{NodeID: replacement.ID, Instance: "spare-worker"}))(t)
				taken := unwrap(svc.PullLease(ctx, actor, PullLeaseRequest{NodeID: replacement.ID, Instance: "spare-worker"}))(t)
				if !taken.Leased || taken.Run.DossierID == nil || *taken.Run.DossierID != d.ID {
					t.Fatal("replacement worker did not take the interrupted work")
				}
				check(t, svc.Sweep(ctx))
				if a, open := alert(); open {
					t.Errorf("node_lost remained open after a replacement worker took the interrupted work: %s", a.Message)
				}
			} else {
				f.clock.at = f.clock.at.Add(dispatch.LeaseTTL)
				check(t, svc.Sweep(ctx))
				if _, open := alert(); !open || status().LostAt == nil {
					t.Error("node should be lost after both heartbeats expire")
				}
			}

			req.Instance = "restarted-worker"
			worker()
			check(t, svc.Sweep(ctx))
			if _, open := alert(); open {
				t.Error("node_lost remained open after the worker returned")
			}
			equal(t, "worker healthy after restart", status().Healthy, true)
			if !heldWork {
				equal(t, "worker can lease after restart", pull().Leased, true)
			}
		})
	}
}

// TestRestartWithoutDrainRaisesNoDuplicate: a node ID's heartbeat replacing one non-draining
// instance with another, with no drain in between (a crash, `kill`, or `systemd restart`),
// raises nothing: the first sighting of a new instance can't tell a dead old process from a
// live one (SPEC §5.1 node_duplicate, requirement 1).
func TestRestartWithoutDrainRaisesNoDuplicate(t *testing.T) {
	f := newNodeFixture(t)
	node := f.registerNode("node-restart")

	check(t, f.heartbeat(node.ID, "inst-A", false))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-B", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); ok {
		t.Fatal("a plain restart without drain raised node_duplicate")
	}
}

// TestAlternatingInstancesRaiseDuplicate: A's heartbeat replaced by B's raises nothing (same as
// an ordinary restart), and alternating past NodeDuplicateGrace while the other instance is live
// confirms two processes are genuinely alternating and raises node_duplicate P0 (SPEC §5.1).
func TestAlternatingInstancesRaiseDuplicate(t *testing.T) {
	f := newNodeFixture(t)
	node := f.registerNode("node-alternating")

	check(t, f.heartbeat(node.ID, "inst-A", false))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-B", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); ok {
		t.Fatal("A replaced by B alone raised node_duplicate")
	}

	for range 6 {
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "inst-A", false))
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "inst-B", false))
	}
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-A", false))
	alert, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID))
	if !ok {
		t.Fatal("A heartbeating again while B was still live did not raise node_duplicate")
	}
	equal(t, "node_duplicate tier", alert.Tier, domain.InboxP0)
}

// TestRollingRestartRaisesNoDuplicate: a rolling swap starts the new instance before stopping
// the old one (SPEC §8.1). Two minutes of alternating heartbeats followed by the old instance
// draining never raises node_duplicate (SPEC §5.1).
func TestRollingRestartRaisesNoDuplicate(t *testing.T) {
	f := newNodeFixture(t)
	node := f.registerNode("node-alice-rolling")

	check(t, f.heartbeat(node.ID, "alice-old", false))
	f.clock.at = f.clock.at.Add(30 * time.Second)
	check(t, f.heartbeat(node.ID, "alice-new", false))

	// Two minutes of alternating non-draining heartbeats during the rolling swap.
	for range 2 {
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "alice-old", false))
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "alice-new", false))
	}
	// The old instance drains and stops; the new instance continues alone.
	f.clock.at = f.clock.at.Add(30 * time.Second)
	check(t, f.heartbeat(node.ID, "alice-old", true))
	f.clock.at = f.clock.at.Add(30 * time.Second)
	check(t, f.heartbeat(node.ID, "alice-new", false))

	if _, ok := f.openAlert(domain.AlertNodeDuplicate, "node_duplicate:"+string(node.ID)); ok {
		t.Fatal("two-minute rolling restart raised node_duplicate")
	}
}

// TestLastingDuplicateIsReported: alternating non-draining heartbeats beyond five minutes
// raise one P0 node_duplicate alert, which stays silent within the five-minute grace and
// resolves once one instance heartbeats alone for a full lease TTL (SPEC §5.1).
func TestLastingDuplicateIsReported(t *testing.T) {
	f := newNodeFixture(t)
	node := f.registerNode("node-bob-dup")
	key := "node_duplicate:" + string(node.ID)

	check(t, f.heartbeat(node.ID, "bob-a", false))
	f.clock.at = f.clock.at.Add(30 * time.Second)
	check(t, f.heartbeat(node.ID, "bob-b", false))

	// Alternate up to exactly NodeDuplicateGrace (5 minutes after first change): still silent.
	for range 5 {
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "bob-a", false))
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "bob-b", false))
	}
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, key); ok {
		t.Fatal("node_duplicate raised before overlap exceeded five minutes")
	}

	// One more non-draining heartbeat from the superseded instance beyond five minutes: one P0 alert.
	f.clock.at = f.clock.at.Add(30 * time.Second)
	check(t, f.heartbeat(node.ID, "bob-a", false))
	// Further alternation does not duplicate the open alert.
	f.clock.at = f.clock.at.Add(30 * time.Second)
	check(t, f.heartbeat(node.ID, "bob-b", false))

	var openCount int
	var alert domain.Alert
	for _, a := range f.db.tx.alerts {
		if a.Kind == domain.AlertNodeDuplicate && a.RootCauseKey == key && a.State == domain.AlertOpen {
			openCount++
			alert = a
		}
	}
	equal(t, "open node_duplicate count", openCount, 1)
	equal(t, "node_duplicate tier", alert.Tier, domain.InboxP0)

	// Short of a full lease TTL with bob-b alone: still open.
	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL - time.Second)
	check(t, f.heartbeat(node.ID, "bob-b", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, key); !ok {
		t.Fatal("node_duplicate resolved before a full lease TTL of a single instance")
	}

	// A full lease TTL with bob-b alone: resolves on its own.
	f.clock.at = f.clock.at.Add(time.Second)
	check(t, f.heartbeat(node.ID, "bob-b", false))
	if _, ok := f.openAlert(domain.AlertNodeDuplicate, key); ok {
		t.Fatal("node_duplicate stayed open after a full lease TTL of a single instance")
	}
}

// TestTwoLiveInstancesRaiseDuplicateButDrainOverlapDoesNot: a draining old instance next to a
// fresh one is the normal upgrade overlap and stays silent, never reaching the alternation that
// raises node_duplicate (SPEC §5.1, §8.3, §9.3).
func TestTwoLiveInstancesRaiseDuplicateButDrainOverlapDoesNot(t *testing.T) {
	f := newNodeFixture(t)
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
	f := newNodeFixture(t)
	node := f.registerNode("node-resolves")

	check(t, f.heartbeat(node.ID, "inst-A", false))
	f.clock.at = f.clock.at.Add(5 * time.Second)
	check(t, f.heartbeat(node.ID, "inst-B", false))
	for range 6 {
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "inst-A", false))
		f.clock.at = f.clock.at.Add(30 * time.Second)
		check(t, f.heartbeat(node.ID, "inst-B", false))
	}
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
	f := newNodeFixture(t)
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
	f := newNodeFixture(t)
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
	f := newNodeFixture(t)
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
	f := newNodeFixture(t)
	node := f.registerNode("node-quota")
	_, err := f.svc.ReportProbe(t.Context(), domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, ReportProbeRequest{PoolID: "pool-quota", NodeID: node.ID, Runtime: "fake", ErrorClass: "quota"})
	check(t, err)
	if _, ok := f.openAlert(domain.AlertFailover, "quota_exhausted:pool-quota"); !ok {
		t.Fatal("missing quota failover")
	}
	// No item waits for a run, so the failover is done at the next sweep.
	check(t, f.svc.Sweep(t.Context()))
	if _, ok := f.openAlert(domain.AlertFailover, "quota_exhausted:pool-quota"); ok {
		t.Fatal("finished failover stays open")
	}
	if _, ok := f.openAlert(domain.AlertCredentialInvalid, "credential_invalid:pool-quota"); ok {
		t.Fatal("quota raised credential alert")
	}
}

func TestCompleteReserveRaisesNoAlert(t *testing.T) {
	f := newNodeFixture(t)
	node := f.registerNode("node-alice")
	report := func(remaining, reserve float64, circuit domain.CircuitState, alerted bool) {
		t.Helper()
		f.clock.at = f.clock.at.Add(time.Minute)
		pool := unwrap(f.svc.ReportProbe(t.Context(), domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, ReportProbeRequest{
			PoolID: "pool-bob", NodeID: node.ID, Runtime: "fake", OK: true, RemainingPercent: &remaining,
			QuotaWindow: domain.QuotaWindow{ReservePercent: &reserve},
		}))(t)
		equal(t, "circuit", pool.Circuit, circuit)
		_, open := f.openAlert(domain.AlertFailover, "quota_exhausted:pool-bob")
		equal(t, "failover alert", open, alerted)
		check(t, f.svc.Sweep(t.Context()))
		// The sweep must still see a quota closure, not a dead credential.
		_, open = f.openAlert(domain.AlertCredentialInvalid, "credential_invalid:pool-bob")
		equal(t, "credential alert", open, false)
	}
	report(0, 100, domain.CircuitOpen, false)
	report(50, 10, domain.CircuitClosed, false)
	report(0, 10, domain.CircuitOpen, true)
	report(0, 100, domain.CircuitOpen, false)
	report(0, 10, domain.CircuitOpen, true)
}

func TestSilentRunsAcrossNodeReplacement(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		drainingFirst, drainingGone bool
	}{
		{"draining_first_gone", true, true},
		{"current_first_gone", false, true},
		{"draining_first_alive", true, false},
		{"current_first_alive", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ff := newFleetFixture(t)
			ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
			ctx := t.Context()
			node := ff.node.ID
			unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
				PoolID: "pool", NodeID: node, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
			}))(t)
			ff.create()
			ff.create()
			check(t, ff.svc.Sweep(ctx))
			heartbeat := func(req HeartbeatRequest) {
				unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, req))(t)
			}
			start := func(instance string) domain.Run {
				heartbeat(HeartbeatRequest{NodeID: node, Instance: instance})
				pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: node, Instance: instance}))(t)
				if !pull.Leased {
					t.Fatalf("%s did not get a lease", instance)
				}
				return *pull.Run
			}
			old, fresh := start("old"), start("new")
			report := func(instance string, run domain.Run, gone bool) HeartbeatRequest {
				return HeartbeatRequest{
					NodeID: node, Instance: instance, Draining: instance == "old",
					Leases: []domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: run.LeaseEpoch, ProcessGone: gone}},
				}
			}
			// Renew both leases without a single progress event.
			for elapsed := time.Minute; elapsed <= audit.RunSilentAfter; elapsed += time.Minute {
				ff.clock.at = ff.clock.at.Add(time.Minute)
				first := report("old", old, elapsed == audit.RunSilentAfter && tc.drainingGone)
				second := report("new", fresh, elapsed == audit.RunSilentAfter && !tc.drainingGone)
				if !tc.drainingFirst {
					first, second = second, first
				}
				heartbeat(first)
				heartbeat(second)
			}
			check(t, ff.svc.Sweep(ctx))
			gone, alive := old, fresh
			if !tc.drainingGone {
				gone, alive = alive, gone
			}
			equal(t, "gone run ended", ff.run(gone.ID).EndedAt != nil, true)
			equal(t, "living run ended", ff.run(alive.ID).EndedAt != nil, false)
			wakes := unwrap(ff.db.tx.WakeTriggers(ctx, "", false))(t)
			if !slices.ContainsFunc(wakes, func(w domain.WakeTrigger) bool {
				return w.DossierID == *alive.DossierID && w.Cause == domain.WakeRunSilent
			}) {
				t.Fatal("missing coordinator wake for living process")
			}
			retry := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: node, Instance: "new"}))(t)
			if !retry.Leased || retry.Run.Role != domain.RunWorker || *retry.Run.DossierID != *gone.DossierID {
				t.Fatalf("expected replacement worker for %s, got %+v", gone.ID, retry.Run)
			}
			check(t, ff.svc.Sweep(ctx))
			equal(t, "answers retained for active leases", len(ff.svc.(*service).processGone), 1)
		})
	}
}

// TestDrainingInstanceOnlyRenewsItsLeases covers SPEC §8.1 and §8.3: once a new instance
// becomes current for a node, a draining heartbeat from the superseded instance renews only
// its own leases and changes nothing else about the node (not instance, draining, last_seen_at,
// build, version, upgrade_policy, runtimes, pools, or alerts/asks). The node counts as
// available only as long as its current instance keeps heartbeating.
func TestDrainingInstanceOnlyRenewsItsLeases(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	check(t, err)
	t.Cleanup(func() { _ = db.Close() })

	clock := &manualClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, nil, nil)

	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	nodeActor := domain.Principal{ID: "node-alice", Kind: domain.PrincipalNode}

	_, err = svc.RegisterNode(ctx, alice, RegisterNodeRequest{
		ID: nodeActor.ID, Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("alice-token")),
		Runtimes: []string{"rt-a", "rt-b"},
	})
	check(t, err)

	_, err = svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		PoolID: "pool-a", NodeID: nodeActor.ID, Runtime: "rt-a", OK: true, Models: []string{"m-a"},
	})
	check(t, err)
	_, err = svc.ReportProbe(ctx, nodeActor, ReportProbeRequest{
		PoolID: "pool-b", NodeID: nodeActor.ID, Runtime: "rt-b", OK: true, Models: []string{"m-b"},
	})
	check(t, err)

	obj, err := svc.CreateObjective(ctx, alice, "Rolling restart", 1)
	check(t, err)
	kr, err := svc.CreateKeyResult(ctx, alice, obj.ID, "Zero idle gap")
	check(t, err)
	_, err = svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "Long run for alice"},
	})
	check(t, err)
	_, err = svc.CreateDossier(ctx, alice, domain.DossierDraft{
		KRID: kr.ID, Owner: alice.ID, Intent: domain.IntentDraft{Goal: "New run for bob"},
	})
	check(t, err)
	check(t, svc.Sweep(ctx))

	// Old instance starts and pulls runA.
	_, err = svc.Heartbeat(ctx, nodeActor, HeartbeatRequest{
		NodeID: nodeActor.ID, Instance: "inst-alice", Build: "v1",
		Runtimes: []string{"rt-a", "rt-b"}, PoolIDs: []domain.ID{"pool-a", "pool-b"},
		Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "auto"},
	})
	check(t, err)
	pullA, err := svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: nodeActor.ID})
	check(t, err)
	if !pullA.Leased || pullA.Run == nil {
		t.Fatalf("expected first lease, got %+v", pullA)
	}
	runA := *pullA.Run

	// New instance starts first, becomes current, and pulls runB.
	clock.at = clock.at.Add(10 * time.Second)
	resB, err := svc.Heartbeat(ctx, nodeActor, HeartbeatRequest{
		NodeID: nodeActor.ID, Instance: "inst-bob", Build: "v2",
		Runtimes: []string{"rt-a", "rt-b"}, PoolIDs: []domain.ID{"pool-a", "pool-b"},
		Upgrade: &domain.NodeUpgradeReport{Version: "v0.2.0", Policy: "auto"},
	})
	check(t, err)
	equal(t, "current instance after B heartbeat", resB.Instance, "inst-bob")

	pullB, err := svc.PullLease(ctx, nodeActor, PullLeaseRequest{NodeID: nodeActor.ID})
	check(t, err)
	if !pullB.Leased || pullB.Run == nil {
		t.Fatalf("expected second lease, got %+v", pullB)
	}
	runB := *pullB.Run

	var hbBefore domain.NodeHeartbeat
	var runBBefore domain.Run
	check(t, db.View(ctx, func(r store.Reader) error {
		var err error
		hbBefore, err = r.NodeHeartbeat(ctx, nodeActor.ID)
		if err != nil {
			return err
		}
		runBBefore, err = r.Run(ctx, runB.ID)
		return err
	}))

	// Old instance now drains and sends a heartbeat with stale metadata, fewer runtimes/pools,
	// a config error, an upgrade notice, and its own lease runA.
	clock.at = clock.at.Add(30 * time.Second)
	resA, err := svc.Heartbeat(ctx, nodeActor, HeartbeatRequest{
		NodeID: nodeActor.ID, Instance: "inst-alice", Draining: true, Build: "v1-stale",
		Runtimes:    []string{"rt-a"},
		PoolIDs:     []domain.ID{"pool-a"},
		ConfigError: "stale config error",
		Upgrade:     &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "notify", Available: "v0.2.0"},
		Leases:      []domain.LeaseHeartbeat{{RunID: runA.ID, LeaseEpoch: runA.LeaseEpoch, SessionID: "sess-alice"}},
	})
	check(t, err)
	equal(t, "draining heartbeat reports current instance", resA.Instance, "inst-bob")

	check(t, db.View(ctx, func(r store.Reader) error {
		hbAfter, err := r.NodeHeartbeat(ctx, nodeActor.ID)
		if err != nil {
			return err
		}
		equal(t, "instance unchanged", hbAfter.Instance, "inst-bob")
		equal(t, "draining unchanged", hbAfter.Draining, false)
		equal(t, "last_seen_at unchanged", hbAfter.LastSeenAt, hbBefore.LastSeenAt)
		equal(t, "build unchanged", hbAfter.Build, "v2")
		equal(t, "version unchanged", hbAfter.Version, "v0.2.0")
		equal(t, "upgrade_policy unchanged", hbAfter.UpgradePolicy, "auto")

		gotRunA, err := r.Run(ctx, runA.ID)
		if err != nil {
			return err
		}
		wantExpA := clock.at.Add(dispatch.LeaseTTL)
		if gotRunA.LeaseExpiresAt == nil || !gotRunA.LeaseExpiresAt.Equal(wantExpA) {
			t.Fatalf("runA lease_expires_at = %v, want %v", gotRunA.LeaseExpiresAt, wantExpA)
		}
		equal(t, "runA session recorded", gotRunA.SessionID, "sess-alice")

		gotRunB, err := r.Run(ctx, runB.ID)
		if err != nil {
			return err
		}
		if gotRunB.LeaseExpiresAt == nil || !gotRunB.LeaseExpiresAt.Equal(*runBBefore.LeaseExpiresAt) {
			t.Fatalf("runB lease_expires_at changed from %v to %v", runBBefore.LeaseExpiresAt, gotRunB.LeaseExpiresAt)
		}

		poolB, err := r.Pool(ctx, "pool-b")
		if err != nil {
			return err
		}
		equal(t, "pool-b remains available", poolB.Unavailable, "")

		open := domain.AlertOpen
		alerts, err := r.Alerts(ctx, &open)
		if err != nil {
			return err
		}
		if len(alerts) != 0 {
			t.Fatalf("unexpected alerts after draining heartbeat: %+v", alerts)
		}
		asks, err := r.Asks(ctx, nil)
		if err != nil {
			return err
		}
		if len(asks) != 0 {
			t.Fatalf("unexpected asks after draining heartbeat: %+v", asks)
		}
		return nil
	}))

	// If the current instance (inst-bob) stops heartbeating while inst-alice keeps sending
	// draining heartbeats, the node becomes lost once inst-bob's lease TTL elapses.
	clock.at = clock.at.Add(dispatch.LeaseTTL)
	_, err = svc.Heartbeat(ctx, nodeActor, HeartbeatRequest{
		NodeID: nodeActor.ID, Instance: "inst-alice", Draining: true,
		Leases: []domain.LeaseHeartbeat{{RunID: runA.ID, LeaseEpoch: runA.LeaseEpoch}},
	})
	check(t, err)
	check(t, svc.Sweep(ctx))

	check(t, db.View(ctx, func(r store.Reader) error {
		node, err := r.Node(ctx, nodeActor.ID)
		if err != nil {
			return err
		}
		if node.LostAt == nil {
			t.Fatal("node stayed available after current instance went silent")
		}
		return nil
	}))
}

func TestNodeOrHostLossReachesOwner(t *testing.T) {
	for _, workerAlive := range []bool{false, true} {
		t.Run(map[bool]string{false: "node lost", true: "host lost while worker lives"}[workerAlive], func(t *testing.T) {
			f := newNodeFixture(t)
			ctx := t.Context()
			node := f.registerNode("team-node")
			message := "Node team-node lost"
			if workerAlive {
				message = "Hosted supervisor for " + string(owner.ID) + " on node team-node lost"
			}
			var recipients []domain.ID
			f.svc.(*service).cfg.LocalOwner = owner.ID
			f.svc.(*service).cfg.Notifier = func(ctx context.Context, tier domain.InboxTier, text string) (bool, string, error) {
				if tier == domain.InboxP1 && strings.HasPrefix(text, message) {
					recipients = append(recipients, inbox.Recipient(ctx))
				}
				return true, "", nil
			}
			check(t, f.heartbeat(node.ID, "worker", false))
			actor := domain.Principal{Kind: domain.PrincipalNode, ID: node.ID}
			reg := HeartbeatRequest{NodeID: node.ID, Instance: "host", Hosting: true, HostRuntime: new("alpha")}
			unwrap(f.svc.Heartbeat(ctx, actor, reg))(t)
			pull := HostL3Request{NodeID: node.ID, MemberID: node.Owner, Instance: reg.Instance, Runtime: *reg.HostRuntime,
				Acquire: true, ProofHash: domain.SHA256Hex([]byte("first"))}
			lease := unwrap(f.svc.RequestHostL3(ctx, actor, pull))(t)

			f.clock.at = lease.ExpiresAt
			if workerAlive {
				check(t, f.heartbeat(node.ID, "worker", false))
			}
			check(t, f.svc.Sweep(ctx))
			f.clock.at = f.clock.at.Add(audit.NodeLostGrace)
			if workerAlive {
				check(t, f.heartbeat(node.ID, "worker", false))
			}
			check(t, f.svc.Sweep(ctx))
			check(t, f.svc.Sweep(ctx))
			alert, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID))
			if !ok || alert.Addressee != owner.ID || !strings.HasPrefix(alert.Message, message) {
				t.Fatalf("owner alert: %+v", alert)
			}
			me := unwrap(f.svc.Now(ctx, owner.ID))(t)
			other := unwrap(f.svc.Now(ctx, "bob"))(t)
			hasAlert := func(line domain.StatusLine) bool { return line.Ref == alert.ID }
			if !slices.ContainsFunc(me.Status, hasAlert) || slices.ContainsFunc(other.Status, hasAlert) {
				t.Fatal("alert did not appear in the owner's status only")
			}
			if !slices.Equal(recipients, []domain.ID{owner.ID}) {
				t.Fatalf("P1 push recipients = %v, want [%s]", recipients, owner.ID)
			}

			check(t, f.heartbeat(node.ID, "worker", false))
			reg.Instance = "replacement"
			reply := unwrap(f.svc.Heartbeat(ctx, actor, reg))(t)
			pull.Instance, pull.Epoch, pull.ProofHash = reg.Instance, reply.L3Epoch, domain.SHA256Hex([]byte("replacement"))
			unwrap(f.svc.RequestHostL3(ctx, actor, pull))(t)
			check(t, f.svc.Sweep(ctx))
			if _, ok := f.openAlert(domain.AlertNodeLost, "node_lost:"+string(node.ID)); ok {
				t.Fatal("loss alert stayed open after recovery")
			}
		})
	}
}
