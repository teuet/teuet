package audit_test

import (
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
			{ID: "r-wait", Role: domain.RunCoordinator, Runtime: "codex", StartedAt: now.Add(-20 * time.Minute)},
			{ID: "r-stuck", Role: domain.RunCoordinator, Runtime: "claude", StartedAt: now.Add(-20 * time.Minute)},
		} {
			if err := tx.InsertRun(t.Context(), r, f.ev(domain.EventRunQueued, domain.EntityRun, r.ID, nil, r.StartedAt)); err != nil {
				return err
			}
		}
		return nil
	})
	pools := []domain.PoolSnapshot{
		{ID: "p-codex", Runtime: "codex", Circuit: domain.CircuitOpen, RetryAt: &retry},
		{ID: "p-claude", Runtime: "claude", Circuit: domain.CircuitClosed},
	}
	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, pools, now)
		return err
	})
	var roots []string
	for _, a := range res.Opened {
		if a.Kind == domain.AlertDispatchStall {
			roots = append(roots, a.RootCauseKey)
		}
	}
	if len(roots) != 1 || roots[0] != "dispatch_stall:claude" {
		t.Fatalf("dispatch_stall roots = %v, want only the genuinely stalled claude run", roots)
	}
}
