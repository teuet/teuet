package testutil

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// AdvanceWithSweeps keeps the server sweeping up to the next observation.
// The caller controls what happens at the target time.
func AdvanceWithSweeps(t testing.TB, clock *time.Time, sweep func(context.Context) error, at time.Time) {
	t.Helper()
	for clock.Add(dispatch.LeaseTTL / 2).Before(at) {
		*clock = clock.Add(dispatch.LeaseTTL / 2)
		if err := sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	*clock = at
}

var runSeq atomic.Uint64

// SeedRun inserts a leased run for d directly through the store for test fixtures,
// transitioning an open dossier to running so downstream receipt and lifecycle calls see
// the same state as a production PullLease.
func SeedRun(t testing.TB, db store.Store, d domain.Dossier, role domain.RunRole, nodeID domain.ID, at time.Time) domain.Run {
	t.Helper()
	ctx := t.Context()
	at = domain.UTC(at)
	if nodeID == "" {
		nodeID = "node"
	}
	n := runSeq.Add(1)
	actor := domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}
	var run domain.Run
	err := db.Update(ctx, func(tx store.Tx) error {
		cur, err := tx.Dossier(ctx, d.ID)
		if err != nil {
			return err
		}
		if cur.State == domain.DossierOpen {
			baseRev := cur.Rev
			cur.State = domain.DossierRunning
			cur.Rev++
			cur.LastEventAt = at
			ev := domain.AuditRow{
				EventID:    domain.ID(fmt.Sprintf("fixture-ev-state-%06d", n)),
				Kind:       domain.EventDossierStateChanged,
				EntityKind: domain.EntityDossier,
				EntityID:   cur.ID,
				DossierID:  &cur.ID,
				DossierRev: &cur.Rev,
				Actor:      actor,
				At:         at,
				Detail:     domain.EventDetail{ReasonCode: "dispatch"},
			}
			if err := tx.UpdateDossier(ctx, baseRev, cur, ev); err != nil {
				return err
			}
		}
		provenance := domain.RunFromScheduled
		run = domain.Run{
			ID:             domain.ID(fmt.Sprintf("fixture-run-%06d", n)),
			DossierID:      &cur.ID,
			Role:           role,
			Kind:           domain.KindItem,
			Runtime:        "local",
			NodeID:         nodeID,
			LeaseEpoch:     1,
			RouterStateVer: "router-v1",
			PolicyPackVer:  cur.PolicyPackVer,
			IntentRev:      cur.Intent.Rev,
			ReservedCost:   1,
			QueuedAt:       at,
			LeasedAt:       &at,
			Provenance:     &provenance,
		}
		ev := domain.AuditRow{
			EventID:    domain.ID(fmt.Sprintf("fixture-ev-run-%06d", n)),
			Kind:       domain.EventRunLeased,
			EntityKind: domain.EntityRun,
			EntityID:   run.ID,
			DossierID:  &cur.ID,
			Actor:      actor,
			At:         at,
		}
		// A real lease pins the delivery that the run judges.
		if cur.Delivery != nil && role != domain.RunWorker {
			ev.Detail.ArtifactHashes = []domain.Hash{cur.Delivery.ArtifactSHA256}
		}
		if err := tx.InsertRun(ctx, run, ev); err != nil {
			return err
		}
		if at.After(cur.LastEventAt) {
			touch := domain.AuditRow{
				EventID:    domain.ID(fmt.Sprintf("fixture-ev-touch-%06d", n)),
				Kind:       domain.EventDossierTouched,
				EntityKind: domain.EntityDossier,
				EntityID:   cur.ID,
				DossierID:  &cur.ID,
				Actor:      actor,
				At:         at,
			}
			return tx.TouchDossier(ctx, cur.ID, touch)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed run: %v", err)
	}
	return run
}
