package audit_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// TestLoopAlertOnRepeatedDeliveries: only deliveries after a rejection or a failed check of the one
// before count. The third under one goal revision and the fifth of the item raise one alert each,
// which names the reasons.
func TestLoopAlertOnRepeatedDeliveries(t *testing.T) {
	const (
		reject   = 'x' // a rejection
		failed   = 'f' // a check that failed twice
		denied   = 'n' // the rejection was denied and the delivery stands again
		revision = 'r' // a goal revision
		landed   = 'p' // the goal revision after a check that failed on the merged delivery
		reopen   = 'o' // a reopening
		conflict = 'c' // a merge conflict
		stopped  = 's' // an interrupted worker whose commit is taken back
	) // and 'd', a delivery by a run receipt
	under := func(n, rejections, checks int) string {
		return fmt.Sprintf("Dossier d-loop was sent back and delivered again %d times under its goal revision (rejections: %d, failed checks: %d)", n, rejections, checks)
	}
	inAll := func(n, rejections, checks int) string {
		return fmt.Sprintf("Dossier d-loop was sent back and delivered again %d times in all (rejections: %d, failed checks: %d)", n, rejections, checks)
	}
	for _, tc := range []struct {
		name   string
		events string
		alerts []string
	}{
		{name: "three deliveries through rejections", events: "dxdxd"},
		{name: "four deliveries through rejections", events: "dxdxdxd", alerts: []string{under(3, 3, 0)}},
		{name: "four deliveries through failed checks and a rejection", events: "dfdxdfd", alerts: []string{under(3, 1, 2)}},
		{name: "a further one adds no alert", events: "dxdxdxdxd", alerts: []string{under(4, 4, 0)}},
		{name: "four deliveries through conflicts", events: "dcdcdcd"},
		{name: "four deliveries through interruptions", events: "dsdsdsd"},
		{name: "four deliveries through reopenings", events: "dododod"},
		{name: "conflicts between rejections do not count", events: "dxdcdxdcd"},
		{name: "an interruption after a rejection keeps it", events: "dxsdxdxd", alerts: []string{under(3, 3, 0)}},
		{name: "a denied rejection does not count", events: "dxdxdxncd"},
		{name: "a rejection before a goal revision counts for the item only", events: "dxdxdxrdxdxd", alerts: []string{inAll(5, 5, 0)}},
		{name: "every goal revision after a rejection", events: "dxrdxrdxrdxrdxrd", alerts: []string{inAll(5, 5, 0)}},
		{name: "checks that fail after each merge", events: "dpdpdpdpdpd", alerts: []string{inAll(5, 0, 5)}},
		{name: "both limits", events: "dxdxrdxdxdxd", alerts: []string{under(3, 3, 0), inAll(5, 5, 0)}},
		{name: "goal changes with one delivery each", events: "drdrdrdrdrd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuditFixture(t)
			item := domain.ID("d-loop")
			f.insertDossier(domain.Dossier{ID: item, State: domain.DossierRunning})
			at := baseTime
			for _, c := range tc.events {
				at = at.Add(time.Minute)
				ev := f.ev(domain.EventDossierStateChanged, domain.EntityDossier, item, &item, at)
				switch c {
				case revision:
					ev.Kind = domain.EventIntentRevised
				case landed:
					ev.Kind, ev.Detail.ReasonCode = domain.EventIntentRevised, domain.PostMergeReworkCode
				case reopen:
					ev.Kind = domain.EventDossierReopened
				case reject:
					ev.Detail = domain.EventDetail{ReasonCode: "acceptance_failed", ArtifactHashes: []domain.Hash{"h"}}
				case failed:
					ev.Detail = domain.EventDetail{ReasonCode: "acceptance_failed", ArtifactHashes: []domain.Hash{"h", "log"}}
				case denied:
					ev.Detail = domain.EventDetail{ReasonCode: "verdict_denied", Changes: []domain.FieldChange{
						{Field: "state", Before: []byte(`"running"`), After: []byte(`"delivered"`)}}}
				case conflict:
					ev.Detail.ReasonCode = "merge_conflict"
				case stopped:
					ev.Detail.ReasonCode = string(domain.WakeWorkerStopped)
				default:
					ev.Detail = domain.EventDetail{ReasonCode: "run_receipt", ArtifactHashes: []domain.Hash{"h"}}
				}
				f.update(func(tx store.Tx) error { return tx.AppendEvent(t.Context(), ev) })
			}
			now := at.Add(time.Minute)
			var opened []string
			for _, a := range longBuildAlerts(f, nil, now) {
				if a.Kind == domain.AlertLoop {
					opened = append(opened, a.Message)
				}
			}
			slices.Sort(opened)
			slices.Sort(tc.alerts)
			if !slices.Equal(opened, tc.alerts) {
				t.Fatalf("loop alerts = %q, want %q", opened, tc.alerts)
			}
			for _, a := range longBuildAlerts(f, nil, now.Add(time.Minute)) {
				if a.Kind == domain.AlertLoop {
					t.Fatalf("a second pass opened %s again", a.RootCauseKey)
				}
			}
		})
	}
}
