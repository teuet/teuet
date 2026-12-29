package audit_test

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// A delivered dossier with waiting_on=none, no active or queued run, and no open ask must
// never idle silently: once it has sat that way for IdleDeliveredAfter, the idle_wait
// detector pages its owner even though none of SPEC's three named waits (l2, l3, human) name
// it (dossier goal: a delivered dossier with no queued work and no hold must always be
// requeued or alerted; this is the alert half of that guard, covering whatever slips past the
// merge-requeue and reconcileDelivery paths).
func TestIdleDeliveredDossierRaisesAlert(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(24 * time.Hour)

	// Stuck: delivered, waiting on nothing, no run, no ask, idle well past the threshold.
	f.insertDossier(domain.Dossier{
		ID: "d-stuck", State: domain.DossierDelivered, WaitingOn: domain.WaitNone,
		CreatedAt: baseTime, LastEventAt: now.Add(-domain.IdleWaitLimit).Add(-time.Minute),
	})
	// Not yet idle long enough: must not alert.
	f.insertDossier(domain.Dossier{
		ID: "d-fresh", State: domain.DossierDelivered, WaitingOn: domain.WaitNone,
		CreatedAt: baseTime, LastEventAt: now.Add(-time.Minute),
	})
	// Idle just as long, but a merge run is still queued for it: must not alert.
	f.insertDossier(domain.Dossier{
		ID: "d-has-run", State: domain.DossierDelivered, WaitingOn: domain.WaitNone,
		CreatedAt: baseTime, LastEventAt: now.Add(-domain.IdleWaitLimit).Add(-time.Minute),
	})
	f.insertRun(domain.Run{
		ID: "r-merge", DossierID: ptr(domain.ID("d-has-run")), Role: domain.RunMerge,
		NodeID: "node-1", LeaseEpoch: 1, QueuedAt: now.Add(-5 * time.Minute),
	})

	var res audit.DetectorResult
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, liveWaits(t, tx), nil, nil, now)
		return err
	})

	var stuckAlert *domain.Alert
	for i := range res.Opened {
		a := res.Opened[i]
		if a.Kind != domain.AlertIdleWait {
			continue
		}
		for _, id := range a.DossierIDs {
			switch id {
			case "d-stuck":
				stuckAlert = &a
			case "d-fresh":
				t.Fatalf("a freshly delivered dossier must not raise idle_wait: %+v", a)
			case "d-has-run":
				t.Fatalf("a delivered dossier with a queued run must not raise idle_wait: %+v", a)
			}
		}
	}
	if stuckAlert == nil {
		t.Fatalf("expected an idle_wait alert for the stuck delivered dossier; opened=%+v", res.Opened)
	}
	if stuckAlert.Addressee != human.ID {
		t.Fatalf("idle_wait alert addressee = %q, want the dossier owner %q", stuckAlert.Addressee, human.ID)
	}

	// Once a run is queued, the alert resolves.
	f.insertRun(domain.Run{
		ID: "r-recovery", DossierID: ptr(domain.ID("d-stuck")), Role: domain.RunMerge,
		NodeID: "node-1", LeaseEpoch: 1, QueuedAt: now,
	})
	f.update(func(tx store.Tx) error {
		var err error
		res, err = f.eng.RunDetectors(t.Context(), tx, liveWaits(t, tx), nil, nil, now.Add(time.Minute))
		return err
	})
	for _, a := range res.Opened {
		if a.Kind == domain.AlertIdleWait {
			for _, id := range a.DossierIDs {
				if id == "d-stuck" {
					t.Fatalf("idle_wait must clear once a run is queued for the dossier: %+v", a)
				}
			}
		}
	}
}

// The record of an item can lag behind the ledger. The detector goes by the answer the views show:
// people outside decide about a submitted change, so nothing is stuck.
func TestIdleWaitGoesByTheSharedAnswer(t *testing.T) {
	f := newAuditFixture(t)
	now := baseTime.Add(24 * time.Hour)
	f.insertDossier(domain.Dossier{ID: "d-submitted", State: domain.DossierDelivered, WaitingOn: domain.WaitNone, CreatedAt: baseTime})
	for want, submitted := range []string{"change-1", ""} {
		f.update(func(tx store.Tx) error {
			d, err := tx.Dossier(t.Context(), "d-submitted")
			if err != nil {
				return err
			}
			waits := map[domain.ID]domain.DossierWait{d.ID: d.Wait(domain.WaitFacts{Submitted: submitted})}
			res, err := f.eng.RunDetectors(t.Context(), tx, waits, nil, nil, now)
			got := 0
			for _, a := range res.Opened {
				if a.Kind == domain.AlertIdleWait {
					got++
				}
			}
			if got != want {
				t.Errorf("submitted %q: %d idle_wait alerts, want %d", submitted, got, want)
			}
			return err
		})
	}
}

// The engine receives the kernel's projected waits. A leased round has no idle deadline.
func liveWaits(t *testing.T, tx store.Tx) map[domain.ID]domain.DossierWait {
	t.Helper()
	waits := waitsOf(tx)
	runs, err := tx.Runs(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.DossierID != nil && run.EndedAt == nil && run.LeaseEpoch > 0 {
			delete(waits, *run.DossierID)
		}
	}
	return waits
}
