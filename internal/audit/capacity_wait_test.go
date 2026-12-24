package audit_test

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestDispatchStallSkipsProviderCapacityWait(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(time.Hour)
	retry := now.Add(10 * time.Minute)
	f.update(func(tx store.Tx) error {
		for _, r := range []domain.Run{
			{ID: "r-wait", Role: domain.RunCoordinator, QueuedAt: now.Add(-20 * time.Minute)},
			{ID: "r-stuck", Role: domain.RunMerge, QueuedAt: now.Add(-20 * time.Minute)},
		} {
			if err := tx.InsertRun(t.Context(), r, f.ev(domain.EventRunQueued, domain.EntityRun, r.ID, nil, r.QueuedAt)); err != nil {
				return err
			}
		}
		return tx.InsertNode(t.Context(), domain.Node{ID: "node-alice", Rev: 1, Owner: "alice", TokenHash: domain.Hash(strings.Repeat("a", 64)), Runtimes: []string{"codex", "claude"}, RegisteredAt: baseTime},
			f.ev(domain.EventNodeRegistered, domain.EntityNode, "node-alice", nil, baseTime))
	})
	pools := []domain.PoolSnapshot{
		{ID: "p-codex", NodeID: "node-alice", Runtime: "codex", Models: []string{"codex-mid"}, Circuit: domain.CircuitOpen, RetryAt: &retry},
	}
	stalled := func() (roots []string) {
		var res audit.DetectorResult
		f.update(func(tx store.Tx) error {
			var err error
			res, err = f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), pools, now)
			return err
		})
		for _, a := range res.Opened {
			if a.Kind == domain.AlertDispatchStall {
				roots = append(roots, a.RootCauseKey)
			}
		}
		return roots
	}
	// The merge run needs no pool, so no quota explains its wait.
	if roots := stalled(); len(roots) != 1 || roots[0] != "dispatch_stall:merge" {
		t.Fatalf("dispatch_stall roots = %v, want only the merge run", roots)
	}
	pools = append(pools, domain.PoolSnapshot{
		ID: "p-claude", NodeID: "node-alice", Runtime: "claude", Models: []string{"claude-mid"}, Circuit: domain.CircuitClosed,
	})
	if roots := stalled(); len(roots) != 1 || roots[0] != "dispatch_stall:coordinator" {
		t.Fatalf("new dispatch_stall roots = %v, want the coordinator once another pool could serve it", roots)
	}
}
