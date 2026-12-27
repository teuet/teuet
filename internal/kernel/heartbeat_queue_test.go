package kernel

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type heartbeatWriteKey struct{}

// Gate writers at the ledger boundary, with the sweep first in line.
type heartbeatWriteGate struct {
	store.Store
	wait   chan struct{}
	writes int
}

func (g *heartbeatWriteGate) Update(ctx context.Context, fn func(store.Tx) error) error {
	if ctx.Value(heartbeatWriteKey{}) != nil {
		<-g.wait
		g.writes++
	}
	return g.Store.Update(ctx, fn)
}

func (g *heartbeatWriteGate) RecordHeartbeat(ctx context.Context, hb domain.NodeHeartbeat, expires time.Time, leases []domain.LeaseHeartbeat) error {
	if ctx.Value(heartbeatWriteKey{}) != nil {
		<-g.wait
		g.writes++
	}
	return g.Store.RecordHeartbeat(ctx, hb, expires, leases)
}

func TestHeartbeatRenewsThroughWriterStall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		db := unwrap(store.OpenSQLite(ctx, path))(t)
		defer func() { check(t, db.Close()) }()
		clock := &manualClock{at: time.Date(2030, 6, 1, 10, 0, 0, 0, time.UTC)}
		ids := &sequentialIDs{}
		gate := &heartbeatWriteGate{Store: db, wait: make(chan struct{})}
		unblockHeartbeats := sync.OnceFunc(func() { close(gate.wait) })
		defer unblockHeartbeats()
		svc := New(gate, clock, ids, Config{}, nil, nil)
		item := createKnownFixtureItem(t, svc)
		node := unwrap(svc.RegisterNode(ctx, owner, RegisterNodeRequest{
			ID: "worker", TokenHash: domain.SHA256Hex([]byte("example")), Runtimes: []string{"fake"},
		}))(t)
		actor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
		req := HeartbeatRequest{NodeID: node.ID, Instance: "worker", Runtimes: []string{"fake"}}
		unwrap(svc.Heartbeat(ctx, actor, req))(t)
		run := domain.Run{ID: "active-run", DossierID: &item, Role: domain.RunWorker, Runtime: "fake",
			NodeID: node.ID, LeaseEpoch: 1, LeaseExpiresAt: ptr(clock.at.Add(dispatch.LeaseTTL)),
			QueuedAt: clock.at, IntentRev: 1, PolicyPackVer: "example", RouterStateVer: "example"}
		check(t, db.Update(ctx, func(tx store.Tx) error {
			return tx.InsertRun(ctx, run, processorEvent(ids, domain.EventRunLeased, domain.EntityRun, run.ID, &item, clock.at))
		}))
		req.Leases = []domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: run.LeaseEpoch}}
		readRun := func() domain.Run {
			return unwrap(read(ctx, db, func(r store.Reader) (domain.Run, error) { return r.Run(ctx, run.ID) }))(t)
		}
		readNode := func() domain.Node {
			return unwrap(read(ctx, db, func(r store.Reader) (domain.Node, error) { return r.Node(ctx, node.ID) }))(t)
		}

		writerStarted, release := make(chan struct{}), make(chan struct{})
		unblockWriter := sync.OnceFunc(func() { close(release) })
		defer unblockWriter()
		writer := make(chan error, 1)
		go func() {
			writer <- db.Update(ctx, func(store.Tx) error {
				close(writerStarted)
				<-release
				return nil
			})
		}()
		<-writerStarted

		results := make(chan error, 6)
		for range 6 {
			clock.at = clock.at.Add(30 * time.Second)
			hbCtx, cancel := context.WithCancel(context.WithValue(ctx, heartbeatWriteKey{}, true))
			go func() {
				_, err := svc.Heartbeat(hbCtx, actor, req)
				results <- err
			}()
			synctest.Wait()
			cancel() // the node has given up waiting for this response
		}
		swept := make(chan error, 1)
		go func() { swept <- svc.Sweep(ctx) }()
		unblockWriter()
		check(t, <-writer)
		check(t, <-swept)
		if got := readRun(); got.EndedAt != nil || readNode().LostAt != nil {
			t.Fatalf("sweep expired a queued heartbeat's lease or node (run ended %t, node lost %t)", got.EndedAt != nil, readNode().LostAt != nil)
		}
		check(t, svc.(*service).update(ctx, actor, func(c command) error {
			active, err := c.tx.Run(ctx, run.ID)
			if err != nil {
				return err
			}
			return c.requireLiveSubmission(active, run.LeaseEpoch, "worker")
		}))

		unblockHeartbeats()
		for range 6 {
			// The response can be cancelled, but the liveness write must commit.
			<-results
		}
		equal(t, "one writer turn per heartbeat", gate.writes, 6)
		hb := unwrap(read(ctx, db, func(r store.Reader) (domain.NodeHeartbeat, error) { return r.NodeHeartbeat(ctx, node.ID) }))(t)
		equal(t, "last reported arrival", hb.LastSeenAt, clock.at)
		expectedExpiry := clock.at.Add(dispatch.LeaseTTL)
		equal(t, "renewed expiry", *readRun().LeaseExpiresAt, expectedExpiry)
		clock.at = expectedExpiry.Add(-time.Microsecond)
		check(t, svc.Sweep(ctx))
		equal(t, "still live before expiry", readNode().LostAt == nil, true)
		clock.at = expectedExpiry
		check(t, svc.Sweep(ctx))
		lost := readNode().LostAt
		if lost == nil {
			t.Fatal("node stayed live at expiry without another heartbeat")
		}
		equal(t, "lost at expiry without another heartbeat", *lost, expectedExpiry)
		equal(t, "lease reclaimed at expiry", *readRun().Outcome, domain.RunLeaseLost)
	})
}
