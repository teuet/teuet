package kernel

import (
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestL0AdvertisesTargetVersion covers requirement 1: L0 advertises a target version in the
// heartbeat response every node already reads, defaulting to its own BuildVersion and
// overridable by the TargetVersion operator setting, and never pushes anything else.
func TestL0AdvertisesTargetVersion(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	svc := ff.svc.(*service)
	svc.cfg.BuildVersion = "v0.2.0"

	res := unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	equal(t, "target version defaults to L0's own build version", res.TargetVersion, "v0.2.0")

	svc.cfg.TargetVersion = "v0.1.5"
	res = unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	equal(t, "an operator TargetVersion override wins over BuildVersion", res.TargetVersion, "v0.1.5")
}

// TestFleetShowsNodeVersionAndTarget covers requirement 3: the Now view (Fleet's data source)
// carries each node's self-reported running version and policy alongside the fleet-wide target
// version, so Fleet can show "pinned"/"update available" without a second request.
func TestFleetShowsNodeVersionAndTarget(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	svc := ff.svc.(*service)
	svc.cfg.BuildVersion = "v0.2.0"

	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
		NodeID: ff.node.ID,
		Upgrade: &domain.NodeUpgradeReport{
			Version: "v0.1.0",
			Policy:  "pinned v0.1.0",
		},
	}))(t)

	view := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	equal(t, "fleet-wide target version", view.TargetVersion, "v0.2.0")
	nodes := *view.Nodes.Value
	if len(nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(nodes))
	}
	equal(t, "node's own running version", nodes[0].Version, "v0.1.0")
	equal(t, "node's self-upgrade policy", nodes[0].UpgradePolicy, "pinned v0.1.0")
}

// What a node reports about itself is told to its owner once and ends by itself (SPEC §8.3). A node
// reports a failed upgrade once, so only the target version or another policy ends that notice.
func TestNodeNoticesFollowTheReports(t *testing.T) {
	for _, tc := range []struct {
		topic            string
		told, kept, over HeartbeatRequest
		words            string
	}{
		{noticeUpgrade,
			HeartbeatRequest{Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "notify", Available: "v0.2.0"}},
			HeartbeatRequest{Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "notify", Available: "v0.2.0"}},
			HeartbeatRequest{Upgrade: &domain.NodeUpgradeReport{Version: "v0.2.0", Policy: "notify"}},
			"teuet node upgrade --to v0.2.0"},
		{noticeUpgradeRollback,
			HeartbeatRequest{Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "auto", RollbackReason: "doctor failed: missing runtime adapter"}},
			HeartbeatRequest{Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "auto"}},
			HeartbeatRequest{Upgrade: &domain.NodeUpgradeReport{Version: "v0.2.0", Policy: "auto"}},
			"doctor failed: missing runtime adapter"},
		{noticeNodeConfig,
			HeartbeatRequest{ConfigError: "unknown_knob"}, HeartbeatRequest{ConfigError: "unknown_knob"}, HeartbeatRequest{}, "unknown_knob"},
	} {
		t.Run(tc.topic, func(t *testing.T) {
			ff := newFleetFixture(t)
			ff.svc.(*service).cfg.BuildVersion = "v0.2.0"
			report := func(req HeartbeatRequest) []domain.Alert {
				req.NodeID = ff.node.ID
				unwrap(ff.svc.Heartbeat(t.Context(), ff.nodeAct, req))(t)
				return openNotices(t, ff.fixture, tc.topic)
			}
			told := report(tc.told)
			equal(t, "told", len(told), 1)
			equal(t, "addressee", told[0].Addressee, ff.node.Owner)
			equal(t, "message names the cause", strings.Contains(told[0].Message, tc.words), true)
			events := len(ff.db.tx.events)
			kept := report(tc.kept)
			equal(t, "kept", len(kept) == 1 && kept[0].ID == told[0].ID, true)
			equal(t, "events of a repeated report", len(ff.db.tx.events), events)
			equal(t, "questions", len(unwrap(ff.db.tx.Asks(t.Context(), nil))(t)), 0)
			equal(t, "told when it is over", len(report(tc.over)), 0)
		})
	}
}
