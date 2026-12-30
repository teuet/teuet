package kernel

import (
	"reflect"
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

// Fleet and Team read the same running version and manual command, even for a pinned node.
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
	team := unwrap(ff.svc.TeamView(ctx, TeamFilter{}))(t)
	equal(t, "team version", team.Nodes[0].Version, nodes[0].Version)
	equal(t, "fleet command", nodes[0].UpgradeCommand, "teuet node upgrade --to v0.2.0")
	equal(t, "team command", team.Nodes[0].UpgradeCommand, nodes[0].UpgradeCommand)
	equal(t, "no new notice", len(openNotices(t, ff.fixture, noticeUpgrade)), 0)
}

func TestNodeUpgradeHintFollowsHeartbeat(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	svc := ff.svc.(*service)
	svc.cfg.BuildVersion = "v0.2.0"
	report := func(version, available string) domain.NodeStatus {
		unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{
			NodeID: ff.node.ID, Build: "abc123",
			Upgrade: &domain.NodeUpgradeReport{Version: version, Policy: "notify", Available: available},
		}))(t)
		return unwrap(ff.svc.TeamView(ctx, TeamFilter{}))(t).Nodes[0]
	}
	node := report("v0.1.0", "")
	equal(t, "hint before notify check", node.UpgradeCommand, "teuet node upgrade --to v0.2.0")
	equal(t, "no notice yet", len(openNotices(t, ff.fixture, noticeUpgrade)), 0)
	report("v0.1.0", "v0.2.0")
	notice := openNotices(t, ff.fixture, noticeUpgrade)[0]
	equal(t, "same command in notice", strings.Contains(notice.Message, node.UpgradeCommand), true)
	equal(t, "after restart", report("v0.2.0", "").UpgradeCommand, "")
	equal(t, "unversioned node", report("", "").UpgradeCommand, "")
	equal(t, "unstamped node", report("dev", "").Version, "")
	svc.cfg.BuildVersion = ""
	equal(t, "unversioned server", report("v0.1.0", "").UpgradeCommand, "")
	svc.cfg.TargetVersion = "v0.3.0"
	equal(t, "advertised release", report("v0.1.0", "").UpgradeCommand, "teuet node upgrade --to v0.3.0")
}

func TestNowProjectsConfiguredRuntimeRoles(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	node := ff.node
	node.Runtimes = []string{"claude", "codex", "grok", "agy"}
	put(&ff.db.tx.nodes, node.ID, node)
	for _, pool := range []domain.PoolSnapshot{
		{ID: "claude", Runtime: "claude", Models: []string{"balanced"}},
		{ID: "claude-second", Runtime: "claude", Models: []string{"balanced"}},
		{ID: "codex", Runtime: "codex", ModelCapabilities: []domain.ModelCapability{{Name: "light", Tier: domain.TierLow}}},
		{ID: "grok", Runtime: "grok", Models: []string{"balanced"}, ReservePercent: new(100.0)},
		{ID: "agy", Runtime: "agy"},
		{ID: "obsolete", Runtime: "obsolete", Models: []string{"balanced"}},
	} {
		pool.NodeID = node.ID
		put(&ff.db.tx.pools, pool.ID, pool)
	}
	view := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	roles := (*view.Nodes.Value)[0].RuntimeRoles
	want := map[domain.RunRole][]string{
		domain.RunWorker: {"claude", "codex"}, domain.RunReviewer: {"claude"}, domain.RunCoordinator: {"claude"},
	}
	if !reflect.DeepEqual(roles, want) {
		t.Errorf("runtime roles = %v, want %v", roles, want)
	}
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

func TestHostedUpgradeNoticeNamesWorkingSteps(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.BuildVersion = "v0.2.0"
	report := HeartbeatRequest{
		NodeID: ff.node.ID, Instance: "host", Hosting: true,
		Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "notify", Available: "v0.2.0"},
	}
	unwrap(ff.svc.Heartbeat(t.Context(), ff.nodeAct, report))(t)
	notices := openNotices(t, ff.fixture, noticeUpgrade)
	if len(notices) != 1 {
		t.Fatalf("host upgrade notices = %v, want one", notices)
	}
	message := notices[0].Message
	if !strings.Contains(message, "`teuet node upgrade --to v0.2.0`") ||
		!strings.Contains(message, "restart the hosted supervisor") || strings.Contains(message, "set upgrade_policy") {
		t.Fatalf("host upgrade advice = %q", message)
	}
}

func TestHostedUpgradeNoticeBesideWorker(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.BuildVersion = "v0.2.0"
	report := func(req HeartbeatRequest) {
		req.NodeID = ff.node.ID
		unwrap(ff.svc.Heartbeat(t.Context(), ff.nodeAct, req))(t)
	}
	report(HeartbeatRequest{Instance: "worker", Upgrade: &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "notify", Available: "v0.2.0"}})
	rt := "codex"
	hb := HeartbeatRequest{Instance: "host", Hosting: true, HostRuntime: &rt}
	report(hb)
	hb.Hosting = false
	hb.Upgrade = &domain.NodeUpgradeReport{Version: "v0.1.0", Policy: "auto", Available: "v0.2.0", HostWithoutTmux: true}
	report(hb)
	hostNotices := openNotices(t, ff.fixture, noticeHostUpgrade)
	if len(hostNotices) != 1 || !strings.Contains(hostNotices[0].Message, "require a tmux session") {
		t.Fatalf("host upgrade notices = %+v", hostNotices)
	}
	hb.Upgrade.Available = ""
	hb.Upgrade.RollbackReason = "new process failed to start"
	report(hb)
	equal(t, "host availability resolved", len(openNotices(t, ff.fixture, noticeHostUpgrade)), 0)
	equal(t, "host failure shown", len(openNotices(t, ff.fixture, noticeHostUpgradeRollback)), 1)
	equal(t, "worker notice stays", len(openNotices(t, ff.fixture, noticeUpgrade)), 1)
}
