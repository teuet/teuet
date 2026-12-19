package dispatch

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// A node's declared Runtimes (SPEC §9.3) is static and can lag a restart or
// reconfiguration. Once the node's live heartbeat says it no longer serves a
// pool's runtime, routing must never select that pool, even though the node's
// own declaration still lists the runtime and would otherwise pass filter 2
// (node acceptance declarations).
func TestRoutingSkipsPoolNodeNoLongerServes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tx, d, n, p := seedBasicFixture(now)
	p.Unavailable = domain.PoolUnavailableRuntimeNotServed
	tx.dossiers[d.ID] = d
	tx.nodes[n.ID] = n
	tx.pools[p.ID] = p

	s := New(&seqIDs{prefix: "t"})
	res, err := s.Enqueue(ctx, tx, EnqueueRequest{
		DossierID: d.ID, Role: domain.RunWorker, Pools: []domain.PoolSnapshot{p}, Now: now,
	})
	if err != nil {
		t.Fatalf("Enqueue error: %v", err)
	}
	if res.Queued {
		t.Fatalf("queued a run on a pool the node no longer serves: %+v", res)
	}
	if res.WaitReason != domain.WaitNode {
		t.Fatalf("WaitReason = %q, want %q", res.WaitReason, domain.WaitNode)
	}

	// A node's Pull must never grant a lease on it either, even if an already
	// queued run was pinned to it before the pool went unavailable.
	nodePool := p
	queued := domain.Run{
		ID: "run-queued", DossierID: &d.ID, Role: domain.RunWorker, PoolID: p.ID,
		IntentRev: d.Intent.Rev, StartedAt: now,
	}
	tx.runs[queued.ID] = queued
	pull, err := s.Pull(ctx, tx, PullRequest{NodeID: n.ID, Pools: []domain.PoolSnapshot{nodePool}, Now: now})
	if err != nil {
		t.Fatalf("Pull error: %v", err)
	}
	if pull.Leased {
		t.Fatalf("node leased a run on a pool it no longer serves: %+v", pull.Run)
	}
}
