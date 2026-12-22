package audit_test

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestLoopAlertOnRepeatedDeliveries: the fourth delivery under one goal revision or the sixth of
// the item raises one loop alert each; ordinary goal changes with one delivery each raise none.
func TestLoopAlertOnRepeatedDeliveries(t *testing.T) {
	const (
		delivery = "d" // a delivery by a run receipt
		revision = "r" // a goal revision
		rebase   = "b" // a merge-conflict rework of an approved delivery
	)
	for _, tc := range []struct {
		name   string
		events string
		alerts int
	}{
		{name: "three deliveries of a revision", events: "ddd"},
		{name: "fourth delivery of a revision", events: "dddd", alerts: 1},
		{name: "fifth delivery adds no alert", events: "ddddd", alerts: 1},
		{name: "sixth delivery of the item over two revisions", events: "dddrddd", alerts: 1},
		{name: "sixth delivery of the item over three revisions", events: "ddrddrdd", alerts: 1},
		{name: "fourth of a revision and sixth of the item", events: "dddrdddddd", alerts: 2},
		{name: "three goal changes with one delivery each", events: "drdrdr"},
		{name: "a rebase of an approved delivery is no delivery", events: "dddbd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuditFixture(t)
			item := domain.ID("d-loop")
			f.insertDossier(domain.Dossier{ID: item, State: domain.DossierRunning})
			at := baseTime
			for _, c := range tc.events {
				at = at.Add(time.Minute)
				ev := f.ev(domain.EventDossierStateChanged, domain.EntityDossier, item, &item, at)
				switch string(c) {
				case revision:
					ev.Kind = domain.EventIntentRevised
				case rebase:
					ev.Kind = domain.EventReworkDecided
					ev.Detail = domain.EventDetail{ReasonCode: "merge_conflict", ArtifactHashes: []domain.Hash{"h"}}
				default:
					ev.Detail = domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{"h"}}
				}
				f.update(func(tx store.Tx) error { return tx.AppendEvent(t.Context(), ev) })
			}
			now := at.Add(time.Minute)
			opened := 0
			for _, a := range longBuildAlerts(f, nil, now) {
				if a.Kind == domain.AlertLoop {
					opened++
				}
			}
			if opened != tc.alerts {
				t.Fatalf("loop alerts = %d, want %d", opened, tc.alerts)
			}
			for _, a := range longBuildAlerts(f, nil, now.Add(time.Minute)) {
				if a.Kind == domain.AlertLoop {
					t.Fatalf("a second pass opened %s again", a.RootCauseKey)
				}
			}
		})
	}
}
