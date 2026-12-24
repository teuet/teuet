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

// TestUpgradeRollbackOpensAsk covers requirement 4: a node reporting that its auto-upgrade
// attempt just rolled back makes L0 open an owner-facing Ask carrying the doctor or heartbeat
// failure reason verbatim, deduped so repeating the same still-open fact never piles up a
// second one.
func TestUpgradeRollbackOpensAsk(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	reason := "doctor failed on candidate v0.2.0: missing runtime adapter"

	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
		NodeID:  ff.node.ID,
		Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "auto", RollbackReason: reason},
	}))(t)

	asks := unwrap(ff.db.tx.Asks(ctx, nil))(t)
	var found *domain.Ask
	for i := range asks {
		if asks[i].RootCauseKey == nodeUpgradeRollbackRootCause(ff.node.ID) {
			found = &asks[i]
		}
	}
	if found == nil {
		t.Fatal("expected a rollback Ask to open")
	}
	equal(t, "ask addressed to the node owner", found.Addressee, ff.node.Owner)
	equal(t, "ask state open", found.State, domain.AskOpen)
	if !strings.Contains(found.Question, reason) {
		t.Fatalf("ask question %q does not carry the rollback reason %q", found.Question, reason)
	}

	// Reporting the same still-open rollback again must not open a second Ask.
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
		NodeID:  ff.node.ID,
		Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "auto", RollbackReason: reason},
	}))(t)
	asks = unwrap(ff.db.tx.Asks(ctx, nil))(t)
	count := 0
	for _, a := range asks {
		if a.RootCauseKey == nodeUpgradeRollbackRootCause(ff.node.ID) {
			count++
		}
	}
	equal(t, "rollback ask dedupes on root cause", count, 1)
}
