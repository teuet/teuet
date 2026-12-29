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
			{ID: "r-busy", Role: domain.RunCoordinator, QueuedAt: now.Add(-20 * time.Minute)},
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
	runWaits := map[domain.ID]domain.DossierWait{"r-busy": {BehindLiveRun: true}}
	stalled := func() (alerts []domain.Alert) {
		var res audit.DetectorResult
		f.update(func(tx store.Tx) error {
			var err error
			res, err = f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), runWaits, pools, now)
			return err
		})
		for _, a := range res.Opened {
			if a.Kind == domain.AlertDispatchStall {
				alerts = append(alerts, a)
			}
		}
		return alerts
	}
	// The merge run needs no pool, so no quota explains its wait.
	if alerts := stalled(); len(alerts) != 1 || alerts[0].RootCauseKey != "dispatch_stall:merge" {
		t.Fatalf("dispatch stalls = %v, want only the merge run", alerts)
	}
	pools = append(pools, domain.PoolSnapshot{
		ID: "p-claude", NodeID: "node-alice", Runtime: "claude", Models: []string{"claude-mid"}, Circuit: domain.CircuitClosed,
	})
	if alerts := stalled(); len(alerts) != 1 || alerts[0].RootCauseKey != "dispatch_stall:coordinator" ||
		!strings.HasSuffix(alerts[0].Message, "(1 run(s))") {
		t.Fatalf("new dispatch stalls = %v, want only the coordinator with no known wait", alerts)
	}
}
