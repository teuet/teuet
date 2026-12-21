package kernel_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestStandaloneHostUpgrade(t *testing.T) {
	t.Run("after_expiry", func(t *testing.T) { standaloneHostUpgrade(t, dispatch.LeaseTTL+time.Second) })
	t.Run("overlap", func(t *testing.T) { standaloneHostUpgrade(t, 15*time.Second) })
}

func standaloneHostUpgrade(t *testing.T, start time.Duration) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger.db")
	db := require(sql.Open("sqlite", path))(t)
	defer db.Close()
	for _, name := range []string{"0001_baseline.sql", "0002_node_upgrade.sql", "0003_l3_journal.sql", "0004_instruction_drift.sql"} {
		script := require(os.ReadFile(filepath.Join("..", "store", "migrations", name)))(t)
		require(db.ExecContext(ctx, string(script)))(t)
	}
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	require(db.ExecContext(ctx, `
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY) STRICT;
		INSERT INTO schema_migrations VALUES (1),(2),(3),(4);
		INSERT INTO nodes (id,rev,owner,token_hash,accept_from_json,repos_json,runtimes_json,capabilities_json,registered_at)
			VALUES ('node',1,'bob',?1,'[]','[]','[]','[]',?2);
		INSERT INTO node_heartbeats (node_id,last_seen_at,instance,build) VALUES ('node',?2,'legacy','old');
		INSERT INTO hosted_l3_leases VALUES ('bob','node',7,?3,?2);
		INSERT INTO hosted_l3_heartbeats (member_id,node_id,epoch,last_seen_at) VALUES ('bob','node',7,?2)`,
		api.TokenHash("node"), at.UnixMicro(), at.Add(dispatch.LeaseTTL).UnixMicro()))(t)

	f := &plannerFixture{t: t, path: path, at: at.Add(start)}
	f.restart()
	defer f.Close()
	// Alice authored the first human event and can retire Bob's node only if lost.
	require(f.svc.CreateObjective(ctx, alice, "Plan", 1))(t)
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	reg := kernel.HostingForTest(t, "new")
	reg.NodeID = node.ID
	if err := json.Unmarshal([]byte(`{"HostRuntime":"alpha"}`), &reg); err != nil {
		t.Fatal(err)
	}
	epoch := kernel.RegistrationEpochForTest(t, require(f.svc.Heartbeat(ctx, node, reg))(t))
	pull := kernel.HostPullForTest{NodeID: node.ID, MemberID: "bob", Runtime: "alpha", Instance: reg.Instance, Epoch: epoch, Acquire: true, ProofHash: api.TokenHash("fresh")}
	// A refused pull leaves the service with no report and no new registration.
	pending := reg
	if err := json.Unmarshal([]byte(`{"Hosting":false}`), &pending); err != nil {
		t.Fatal(err)
	}
	for ; f.at.Before(at.Add(dispatch.LeaseTTL)); f.at = f.at.Add(30 * time.Second) {
		f.pull(pull, kernel.ErrHostL3LeaseHeld)
		if f.at == at.Add(start) {
			continue // The first pull immediately follows registration.
		}
		reply := require(f.svc.Heartbeat(ctx, node, pending))(t)
		if kernel.RegistrationEpochForTest(t, reply) != 0 {
			t.Fatal("pending heartbeat returned a selection epoch")
		}
	}
	pull.Epoch, pull.Acquire = f.pull(pull, nil), false
	if epoch != 7 || pull.Epoch != 8 {
		t.Fatalf("legacy epoch %d, grant %d", epoch, pull.Epoch)
	}
	report := kernel.HeartbeatRequest{NodeID: node.ID, Instance: reg.Instance, HostedL3: &domain.HostedL3Report{MemberID: "bob", Epoch: pull.Epoch}}
	tick := func() {
		f.at = f.at.Add(30 * time.Second)
		f.pull(pull, nil)
		require(f.svc.Heartbeat(ctx, node, report))(t)
	}
	for range 5 {
		tick()
	}
	fleet := kernel.New(f, f, f, kernel.NewFleetConfig(f, f, f, nil, 0), nil, nil)
	if err := fleet.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.View(ctx, func(r store.Reader) error {
		hb := require(r.NodeHeartbeat(ctx, node.ID))(t)
		host := require(r.HostedL3Heartbeat(ctx, "bob"))(t)
		if hb.Instance != "legacy" || hb.Build != "old" || hb.LastSeenAt != f.at || host.LastSeenAt != f.at || require(r.Node(ctx, node.ID))(t).LostAt != nil {
			t.Error("live standalone host lost after upgrade")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RetireNode(ctx, alice, kernel.RetireNodeRequest{NodeID: node.ID}); err != kernel.ErrForbidden {
		t.Fatalf("team owner retiring a live member node: %v", err)
	}

	// A worker can arrive between the host's snapshot and its update.
	workerAt := f.at.Add(30 * time.Second)
	f.beforeWrite = func() {
		require(f.svc.Heartbeat(ctx, node, kernel.HeartbeatRequest{NodeID: node.ID, Instance: "worker", Build: "worker-build"}))(t)
	}
	f.at = workerAt
	require(f.svc.Heartbeat(ctx, node, report))(t)
	tick()
	if err := f.View(ctx, func(r store.Reader) error {
		hb := require(r.NodeHeartbeat(ctx, node.ID))(t)
		if hb.Instance != "worker" || hb.Build != "worker-build" || hb.LastSeenAt != workerAt {
			t.Fatal("host changed the worker's heartbeat")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
