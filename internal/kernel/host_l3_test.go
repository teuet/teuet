package kernel

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// hostL3Fixture is a minimal fixture for the hosted-L3 lease, restart/backoff,
// and repeated-failure P0 behaviors (SPEC §7.8).
type hostL3Fixture struct {
	*fixture
}

func newHostL3Fixture(t *testing.T) *hostL3Fixture {
	t.Helper()
	return &hostL3Fixture{newNodeFixture(t)}
}

// Use the node wire format so the same probes run against the previous server.
type HostPullForTest struct {
	NodeID, MemberID  domain.ID
	Runtime, Instance string
	Acquire           bool
	Epoch             int64
	ProofHash         domain.Hash
}

func (r HostPullForTest) Request(t *testing.T) HostL3Request {
	t.Helper()
	var req HostL3Request
	check(t, json.Unmarshal(unwrap(json.Marshal(r))(t), &req))
	return req
}

func HostingForTest(t *testing.T, instance string) HeartbeatRequest {
	t.Helper()
	req := HeartbeatRequest{Instance: instance}
	check(t, json.Unmarshal([]byte(`{"Hosting":true}`), &req))
	return req
}

func RegistrationEpochForTest(t *testing.T, res HeartbeatResult) int64 {
	t.Helper()
	var reply struct{ L3Epoch int64 }
	check(t, json.Unmarshal(unwrap(json.Marshal(res))(t), &reply))
	return reply.L3Epoch
}

func (f *hostL3Fixture) requestHostL3(nodeID, memberID domain.ID) (domain.HostedL3Lease, error) {
	f.t.Helper()
	actor := domain.Principal{ID: nodeID, Kind: domain.PrincipalNode}
	reg := HostingForTest(f.t, string(nodeID))
	reg.NodeID = nodeID
	hb := unwrap(f.svc.Heartbeat(f.t.Context(), actor, reg))(f.t)
	req := HostPullForTest{NodeID: nodeID, MemberID: memberID, Runtime: "alpha", Instance: reg.Instance,
		Epoch: RegistrationEpochForTest(f.t, hb), Acquire: f.db.tx.hostedL3Leases[memberID].NodeID != nodeID, ProofHash: domain.SHA256Hex([]byte(nodeID))}
	lease, err := f.svc.RequestHostL3(f.t.Context(), actor, req.Request(f.t))
	if err == nil {
		view := wire(f.t, lease)
		sameOnWire(f.t, view, "mode", "hosted")
		sameOnWire(f.t, view, "runtime", req.Runtime)
	}
	return lease, err
}

func (f *hostL3Fixture) heartbeatHostL3(nodeID domain.ID, report domain.HostedL3Report) error {
	f.t.Helper()
	// Simulate the ordinary renewals between sparse process reports.
	lease := f.db.tx.hostedL3Leases[report.MemberID]
	for !f.clock.at.Before(lease.ExpiresAt) {
		at := f.clock.at
		f.clock.at = lease.ExpiresAt.Add(-time.Minute)
		lease = unwrap(f.requestHostL3(nodeID, report.MemberID))(f.t)
		f.clock.at = at
	}
	_, err := f.svc.Heartbeat(f.t.Context(), domain.Principal{ID: nodeID, Kind: domain.PrincipalNode},
		HeartbeatRequest{NodeID: nodeID, Instance: string(nodeID), HostedL3: &report})
	return err
}

// TestHostL3LeaseIsExclusivePerMember covers requirement 2: the hosting lease is
// epoch-fenced per member, like a run lease or a ShardLock (K6). A second node's request to
// host the same member's L3 is refused while the first lease is still live; once it expires,
// a different node can take it over on the next epoch.
func TestHostL3LeaseIsExclusivePerMember(t *testing.T) {
	f := newHostL3Fixture(t)
	nodeA := f.registerNode("node-a")
	nodeB := f.registerNode("node-b")
	member := owner.ID

	lease := unwrap(f.requestHostL3(nodeA.ID, member))(t)
	equal(t, "lease.NodeID", lease.NodeID, nodeA.ID)
	equal(t, "lease.Epoch", lease.Epoch, int64(1))

	// A second node asking for the same member while the first lease is still live is refused.
	if _, err := f.requestHostL3(nodeB.ID, member); err != ErrHostL3LeaseHeld {
		t.Fatalf("second node's host request = %v, want ErrHostL3LeaseHeld", err)
	}

	// The current holder renews in place: same epoch, extended expiry.
	renewed := unwrap(f.requestHostL3(nodeA.ID, member))(t)
	equal(t, "renewed.NodeID", renewed.NodeID, nodeA.ID)
	equal(t, "renewed.Epoch", renewed.Epoch, int64(1))

	// Once the lease has expired, a different node can take over on the next epoch.
	f.clock.at = f.clock.at.Add(dispatch.LeaseTTL + time.Second)
	takenOver := unwrap(f.requestHostL3(nodeB.ID, member))(t)
	equal(t, "takenOver.NodeID", takenOver.NodeID, nodeB.ID)
	equal(t, "takenOver.Epoch", takenOver.Epoch, int64(2))
}

// TestHostedL3RestartsWithResumeAndBackoff covers requirement 3: once the node reports a
// failed resume attempt on a hosted L3 session that went silent/exited, L0 records the
// restart against a counter and computes the next backoff deadline (5 min, doubling, capped
// at 60 min), all while preserving the recorded session id so the next resume still knows
// what to reattach to.
func TestHostedL3RestartsWithResumeAndBackoff(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	member := owner.ID
	_ = unwrap(f.requestHostL3(node.ID, member))(t)

	// The session comes up clean first.
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{MemberID: member, Epoch: 1, SessionID: "sess-1"}))
	hb := unwrap(f.db.tx.HostedL3Heartbeat(f.t.Context(), member))(f.t)
	equal(t, "hb.SessionID", hb.SessionID, "sess-1")
	equal(t, "hb.RestartCount", hb.RestartCount, 0)

	// It goes silent/exits, and the node's first resume attempt (resuming the recorded
	// session id) fails.
	t1 := f.clock.at.Add(2 * time.Hour)
	f.clock.at = t1
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", Exited: true, RestartAttempted: true, RestartOK: false,
	}))
	hb = unwrap(f.db.tx.HostedL3Heartbeat(f.t.Context(), member))(f.t)
	equal(t, "hb.RestartCount after 1st failure", hb.RestartCount, 1)
	equal(t, "hb.SessionID resumed", hb.SessionID, "sess-1")
	equal(t, "hb.NextRestartAt after 1st failure", hb.NextRestartAt, t1.Add(5*time.Minute))

	// A second consecutive failed resume doubles the backoff.
	t2 := t1.Add(10 * time.Minute)
	f.clock.at = t2
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", RestartAttempted: true, RestartOK: false,
	}))
	hb = unwrap(f.db.tx.HostedL3Heartbeat(f.t.Context(), member))(f.t)
	equal(t, "hb.RestartCount after 2nd failure", hb.RestartCount, 2)
	equal(t, "hb.NextRestartAt after 2nd failure", hb.NextRestartAt, t2.Add(10*time.Minute))

	// A successful resume clears the streak.
	t3 := t2.Add(20 * time.Minute)
	f.clock.at = t3
	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
		MemberID: member, Epoch: 1, SessionID: "sess-1", RestartAttempted: true, RestartOK: true,
	}))
	hb = unwrap(f.db.tx.HostedL3Heartbeat(f.t.Context(), member))(f.t)
	equal(t, "hb.RestartCount after recovery", hb.RestartCount, 0)
	equal(t, "hb.NextRestartAt after recovery", hb.NextRestartAt, time.Time{})

	// The backoff schedule itself is exponential from 5 min, capped at 60 min.
	equal(t, "HostL3Backoff(1)", HostL3Backoff(1), 5*time.Minute)
	equal(t, "HostL3Backoff(2)", HostL3Backoff(2), 10*time.Minute)
	equal(t, "HostL3Backoff(3)", HostL3Backoff(3), 20*time.Minute)
	equal(t, "HostL3Backoff(4)", HostL3Backoff(4), 40*time.Minute)
	equal(t, "HostL3Backoff(5)", HostL3Backoff(5), 60*time.Minute)
	equal(t, "HostL3Backoff(9)", HostL3Backoff(9), 60*time.Minute)
}

// TestHostedL3RepeatedFailureRaisesP0 covers requirement 3's tail: three consecutive failed
// restarts raise a P0 alert to the human owning the hosted member, naming the reason, and a
// fourth does not duplicate it (same open alert, keyed by root cause).
func TestHostedL3RepeatedFailureRaisesP0(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	member := owner.ID
	_ = unwrap(f.requestHostL3(node.ID, member))(t)

	fail := func() {
		f.t.Helper()
		f.clock.at = f.clock.at.Add(time.Hour)
		check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
			MemberID: member, Epoch: 1, SessionID: "sess-1", RestartAttempted: true, RestartOK: false,
		}))
	}

	fail()
	if _, ok := f.openAlert(domain.AlertHostedL3Failed, "hosted_l3_failed:"+string(member)); ok {
		t.Fatal("P0 raised after only 1 consecutive failed restart")
	}
	fail()
	if _, ok := f.openAlert(domain.AlertHostedL3Failed, "hosted_l3_failed:"+string(member)); ok {
		t.Fatal("P0 raised after only 2 consecutive failed restarts")
	}
	fail()
	alert, ok := f.openAlert(domain.AlertHostedL3Failed, "hosted_l3_failed:"+string(member))
	if !ok {
		t.Fatal("no P0 raised after 3 consecutive failed restarts")
	}
	equal(t, "alert.Tier", alert.Tier, domain.InboxP0)
	equal(t, "alert.Addressee", alert.Addressee, member)
	if alert.Message == "" {
		t.Fatal("P0 alert carries no reason")
	}

	// A fourth consecutive failure does not open a second, duplicate alert.
	fail()
	count := 0
	for _, a := range f.db.tx.alerts {
		if a.Kind == domain.AlertHostedL3Failed && a.RootCauseKey == "hosted_l3_failed:"+string(member) {
			count++
		}
	}
	equal(t, "open hosted_l3_failed alert count", count, 1)
}

// TestRotationNotCountedAsFailure covers context rotation's interaction with requirement 3's
// failure backoff: a rotation is an orderly hosting-lease event under the same epoch, not a
// crash, so three of them in a row neither advance the restart counter nor raise the
// repeated-failure P0 that three consecutive failed *restarts* would.
func TestRotationNotCountedAsFailure(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	member := owner.ID
	_ = unwrap(f.requestHostL3(node.ID, member))(t)

	check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{MemberID: member, Epoch: 1, SessionID: "sess-1"}))

	rotate := func() {
		f.t.Helper()
		f.clock.at = f.clock.at.Add(time.Hour)
		check(t, f.heartbeatHostL3(node.ID, domain.HostedL3Report{
			MemberID: member, Epoch: 1, SessionID: "sess-1", Rotated: true,
		}))
	}

	rotate()
	rotate()
	rotate()

	if _, ok := f.openAlert(domain.AlertHostedL3Failed, "hosted_l3_failed:"+string(member)); ok {
		t.Fatal("P0 raised after three rotations; a rotation must not be counted as a failure")
	}
	hb := unwrap(f.db.tx.HostedL3Heartbeat(f.t.Context(), member))(f.t)
	equal(t, "hb.RestartCount after three rotations", hb.RestartCount, 0)
	equal(t, "hb.NextRestartAt after three rotations", hb.NextRestartAt, time.Time{})
}

func TestHostedReportRollsBackWithAlert(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	lease := unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	report := domain.HostedL3Report{MemberID: owner.ID, Epoch: lease.Epoch, RestartAttempted: true}
	for range 2 {
		check(t, f.heartbeatHostL3(node.ID, report))
	}
	prior := f.db.tx.hostedL3Heartbeats[owner.ID]
	before := len(f.db.tx.events)
	f.db.failOn = domain.EventAlertOpened
	if err := f.heartbeatHostL3(node.ID, report); err == nil {
		t.Fatal("expected alert failure")
	}
	equal(t, "heartbeat unchanged after rollback", reflect.DeepEqual(f.db.tx.hostedL3Heartbeats[owner.ID], prior), true)
	equal(t, "audit after rollback", len(f.db.tx.events), before)
	equal(t, "alerts after rollback", len(f.db.tx.alerts), 0)
}

// TestStatusSaysWhatIsWrongWithTheSupervisor: the words of the host stand in both statuses until
// it reports the repair or loses the lease.
func TestStatusSaysWhatIsWrongWithTheSupervisor(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	lease := unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	shown := func(want string) {
		t.Helper()
		equal(t, "l3 status", unwrap(f.svc.L3Status(t.Context(), owner))(t).Problem, want)
		warnings := unwrap(f.svc.Now(t.Context(), owner.ID))(t).Warnings
		if want == "" {
			equal(t, "warnings", len(warnings), 0)
		} else if len(warnings) != 1 || warnings[0] != "supervisor of "+string(owner.ID)+" on node node-a: "+want {
			t.Fatalf("warnings = %q", warnings)
		}
	}
	report := domain.HostedL3Report{MemberID: owner.ID, Epoch: lease.Epoch, Problem: "the session has no brief: exit status 64"}
	shown("")
	check(t, f.heartbeatHostL3(node.ID, report))
	shown(report.Problem)
	repaired := report
	repaired.Problem = ""
	check(t, f.heartbeatHostL3(node.ID, repaired))
	shown("")
	check(t, f.heartbeatHostL3(node.ID, report))
	f.clock.at = f.clock.at.Add(time.Hour)
	shown("")
}

func TestHostedL3RestartAlertClearsOnRecovery(t *testing.T) {
	f := newHostL3Fixture(t)
	node := f.registerNode("node-a")
	lease := unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	report := domain.HostedL3Report{
		MemberID: owner.ID, Epoch: lease.Epoch, RestartAttempted: true,
	}
	for i := range HostL3RestartP0Threshold {
		f.clock.at = f.clock.at.Add(HostL3Backoff(i))
		check(t, f.heartbeatHostL3(node.ID, report))
	}
	key := "hosted_l3_failed:" + string(owner.ID)
	alert, ok := f.openAlert(domain.AlertHostedL3Failed, key)
	equal(t, "restart alert open", ok, true)

	f.clock.at = f.clock.at.Add(time.Minute)
	report.RestartAttempted, report.Exited = false, true
	check(t, f.heartbeatHostL3(node.ID, report))
	_, ok = f.openAlert(domain.AlertHostedL3Failed, key)
	equal(t, "exited session leaves alert open", ok, true)

	report.Exited = false
	stale := report
	stale.Epoch++
	check(t, f.heartbeatHostL3(node.ID, stale))
	_, ok = f.openAlert(domain.AlertHostedL3Failed, key)
	equal(t, "wrong epoch leaves alert open", ok, true)

	check(t, f.heartbeatHostL3(node.ID, report))
	hb := unwrap(f.db.tx.HostedL3Heartbeat(t.Context(), owner.ID))(t)
	equal(t, "recovered restart count", hb.RestartCount, 0)
	resolved := unwrap(f.db.tx.Alert(t.Context(), alert.ID))(t)
	equal(t, "restart alert state", resolved.State, domain.AlertResolved)
}

// The process that replaces a host proves the grant without knowing the instance.
func TestHostL3RenewalNamesTheInstanceToTheProvenHolder(t *testing.T) {
	f := newHostL3Fixture(t)
	node, foreign := f.registerNode("node-a"), f.registerNode("node-b")
	ctx := t.Context()
	granted := unwrap(f.requestHostL3(node.ID, owner.ID))(t)
	req := HostPullForTest{NodeID: node.ID, MemberID: owner.ID, Runtime: "alpha", Epoch: granted.Epoch,
		ProofHash: domain.SHA256Hex([]byte(node.ID))}
	actor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	f.clock.at = f.clock.at.Add(time.Minute)
	lease := unwrap(f.svc.RequestHostL3(ctx, actor, req.Request(t)))(t)
	equal(t, "instance", lease.Holder, string(node.ID))
	equal(t, "epoch", lease.Epoch, granted.Epoch)
	equal(t, "expiry", lease.ExpiresAt, f.clock.at.Add(dispatch.LeaseTTL))

	for name, change := range map[string]func(*HostPullForTest){
		"proof": func(r *HostPullForTest) { r.ProofHash = domain.SHA256Hex([]byte("other")) },
		"epoch": func(r *HostPullForTest) { r.Epoch-- },
		"node":  func(r *HostPullForTest) { r.NodeID = foreign.ID },
	} {
		wrong := req
		change(&wrong)
		lease, err := f.svc.RequestHostL3(ctx, domain.Principal{ID: wrong.NodeID, Kind: domain.PrincipalNode}, wrong.Request(t))
		if err == nil || lease.Holder != "" {
			t.Errorf("wrong %s was answered with instance %q, %v", name, lease.Holder, err)
		}
	}
}
