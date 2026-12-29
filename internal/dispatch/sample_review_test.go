package dispatch_test

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// At most one sample review of the ledger holds a live lease (SPEC §5.6). The others wait
// without a stall alert, and ordinary reviews are not held back.
func TestOneSampleReviewAtATime(t *testing.T) {
	ctx := t.Context()
	db, ids, now, base, node, _, pool := dispatch.SQLiteFleet(t)
	update := func(fn func(store.Tx) error) {
		t.Helper()
		if err := db.Update(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	event := func(kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
		return domain.AuditRow{EventID: ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, Actor: base.CreatedBy, At: now}
	}
	queue := func(id domain.ID, state domain.DossierState, trigger string) {
		t.Helper()
		update(func(tx store.Tx) error {
			a := domain.Artifact{SHA256: domain.SHA256Hex([]byte(id)), Type: domain.ArtifactCommit, SchemaVer: 1,
				CASRef: "cas://" + string(id), Size: 1, RetentionClass: "standard", SecretScan: domain.ScanClean}
			if err := tx.InsertArtifact(ctx, a, event(domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(a.SHA256))); err != nil {
				return err
			}
			d := base
			d.ID, d.State = id, state
			d.Intent.Acceptance = nil
			d.Delivery = &domain.Delivery{ArtifactSHA256: a.SHA256, IntentRev: d.Intent.Rev, DeliveredAt: now}
			if state == domain.DossierConfirmed {
				d.ConfirmedAt, d.ConfirmBasis = &now, new(domain.ConfirmHuman)
			}
			created := event(domain.EventDossierCreated, domain.EntityDossier, id)
			created.DossierID, created.DossierRev = &d.ID, &d.Rev
			if err := tx.InsertDossier(ctx, d, created); err != nil {
				return err
			}
			run := domain.Run{ID: "review-" + id, DossierID: &d.ID, Role: domain.RunReviewer, TriggerKind: trigger,
				IntentRev: d.Intent.Rev, QueuedAt: now, RouterStateVer: dispatch.RouterStateVer, PolicyPackVer: d.PolicyPackVer}
			return tx.InsertRun(ctx, run, event(domain.EventRunQueued, domain.EntityRun, run.ID))
		})
	}
	s := dispatch.New(ids)
	pull := func(at time.Time, want domain.ID) (leased domain.Run) {
		t.Helper()
		update(func(tx store.Tx) error {
			res, err := s.Pull(ctx, tx, dispatch.PullRequest{NodeID: node.ID, Now: at, Pools: []domain.PoolSnapshot{pool}})
			if res.Run != nil {
				leased = *res.Run
			}
			return err
		})
		if leased.ID != want {
			t.Fatalf("leased %q, want %q", leased.ID, want)
		}
		return leased
	}

	for _, id := range []domain.ID{"alice-1", "alice-2", "alice-3"} {
		queue(id, domain.DossierConfirmed, string(domain.TriggerRandomSample))
	}
	// The first sample goes to the other node. This node cannot jump to the second.
	update(func(tx store.Tx) error {
		res, err := s.Pull(ctx, tx, dispatch.PullRequest{NodeID: node.ID, Now: now})
		if res.Leased {
			t.Fatalf("later sample leased out of order: %s", res.Run.ID)
		}
		return err
	})
	first := pull(now, "review-alice-1")
	pull(now, "")

	// Only the ordinary review counts as stalled.
	queue("bob-1", domain.DossierDelivered, "")
	update(func(tx store.Tx) error {
		res, err := audit.New(ids).RunDetectors(ctx, tx, nil, nil, []domain.PoolSnapshot{pool}, now.Add(audit.DispatchStallAfter))
		var stalled []domain.ID
		for _, a := range res.Opened {
			if a.Kind == domain.AlertDispatchStall {
				stalled = append(stalled, a.DossierIDs...)
			}
		}
		if !slices.Equal(stalled, []domain.ID{"bob-1"}) {
			t.Errorf("stalled items = %v, want only bob-1", stalled)
		}
		return err
	})
	pull(now, "review-bob-1")
	pull(now, "")

	first.EndedAt, first.Outcome = &now, new(domain.RunSucceeded)
	update(func(tx store.Tx) error {
		return tx.UpdateRun(ctx, first.LeaseEpoch, first, event(domain.EventRunCompleted, domain.EntityRun, first.ID))
	})
	second := pull(now, "review-alice-2")
	pull(now, "")
	pull(*second.LeaseExpiresAt, "review-alice-3")
}
