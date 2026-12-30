package metrics_test

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
)

func TestEfficiencyLandingToConfirmation(t *testing.T) {
	at := func(minutes int) time.Time { return now.Add(time.Duration(minutes-60) * time.Minute) }
	rd := &reader{}
	const target = "refs/heads/main"
	item := domain.ID("item")
	other := domain.ID("other-item")
	land := func(id domain.ID, op, ref, oid string, minute int, state domain.SideEffectState, reason string) {
		rd.effects = append(rd.effects, domain.SideEffect{
			OpID: domain.Hash(op), DossierID: id, Action: domain.ActionMerge,
			Target: ref, State: state, ResultRef: strings.Repeat(oid, 40), Reason: reason,
			RequestedAt: at(minute - 2), UpdatedAt: at(minute + 1),
		})
		if state == domain.SideEffectCommitted {
			rd.events = append(rd.events, domain.AuditRow{
				EventID: domain.ID(op + "-committed"), EntityKind: domain.EntitySideEffect,
				EntityID: domain.ID(op), Kind: domain.EventSideEffectCommitted, DossierID: &id,
				At: at(minute), Detail: domain.EventDetail{ReasonCode: reason},
			})
		}
	}
	confirm := func(id domain.ID, op string, minute int) {
		rd.events = append(rd.events, transition(domain.ID(op), id, domain.DossierConfirmed, at(minute)))
	}
	land(item, "before-window", target, "a", 5, domain.SideEffectCommitted, "")
	confirm(item, "prior-confirmation", 8)
	land(item, "same-tip", target+"@"+strings.Repeat("b", 64), "a", 10, domain.SideEffectCommitted, "")
	land(item, "first-in-window", target, "b", 11, domain.SideEffectCommitted, "")
	land(item, "no-op", target, "c", 12, domain.SideEffectCommitted, domain.SideEffectAlreadyPresent)
	land(item, "other-branch", "refs/heads/stable", "b", 13, domain.SideEffectCommitted, "")
	confirm(other, "unrelated-confirmation", 14)
	confirm(item, "first-confirmation", 16)
	rd.events = append(rd.events, domain.AuditRow{Kind: domain.EventDossierReopened, DossierID: &item, At: at(17)})
	land(item, "new-tip", target+"@"+strings.Repeat("d", 64), "d", 18, domain.SideEffectCommitted, "")
	land(other, "unconfirmed", target, "e", 19, domain.SideEffectCommitted, "")
	land(other, "not-committed", target, "f", 19, domain.SideEffectOutcomeUnknown, "")
	land(item, "outside-window", target, "f", 20, domain.SideEffectCommitted, "")
	confirm(item, "later-confirmation", 26)
	land(item, "instant", target, "a", 45, domain.SideEffectCommitted, "")
	confirm(item, "instant-confirmation", 45)
	manual := domain.ID("manual")
	land(manual, "unnamed", "refs/heads/next", "", 51, domain.SideEffectCommitted, "")
	land(manual, "unnamed-repeat", "refs/heads/next", "", 52, domain.SideEffectCommitted, "")
	confirm(manual, "unnamed-confirmation", 53)
	rd.dossiers = []domain.Dossier{confirmed(item, at(45), domain.ConfirmHuman), {ID: other}, confirmed(manual, at(53), domain.ConfirmHuman)}

	reporter := metrics.New(&snapshot{reader: rd}, &fixedClock{at: now}, 0)
	read := func(from, to int) domain.LandingToConfirmation {
		t.Helper()
		view, err := reporter.Efficiency(t.Context(), domain.TimeRange{From: at(from), To: at(to)})
		if err != nil {
			t.Fatal(err)
		}
		if view.LandingToConfirmation == nil {
			t.Fatal("efficiency report is missing landing_to_confirmation")
		}
		return *view.LandingToConfirmation
	}
	check := func(got domain.LandingToConfirmation, confirmed, pending int, seconds *float64) {
		t.Helper()
		if got.Confirmed != confirmed || got.Pending != pending {
			t.Errorf("coverage = %d confirmed, %d pending, want %d and %d", got.Confirmed, got.Pending, confirmed, pending)
		}
		if seconds == nil {
			if got.MedianSeconds.Value != nil || got.MedianSeconds.Unavailable == "" {
				t.Errorf("median = %+v, want an unavailable reason", got.MedianSeconds)
			}
		} else if got.MedianSeconds.Value == nil || *got.MedianSeconds.Value != *seconds {
			t.Errorf("median = %+v, want %g seconds", got.MedianSeconds, *seconds)
		}
	}
	check(read(10, 20), 3, 1, new(300.0))
	check(read(19, 20), 0, 1, nil)
	check(read(30, 40), 0, 0, nil)
	check(read(40, 50), 1, 0, new(0.0))
	check(read(50, 60), 1, 0, new(120.0))
}

func TestEfficiencyLandingToConfirmationExcludesCancelledAndEarlierLandings(t *testing.T) {
	at := func(minutes int) time.Time { return now.Add(time.Duration(minutes-60) * time.Minute) }
	rd := &reader{}
	const target = "refs/heads/main"
	land := func(id domain.ID, op, oid string, minute int) {
		rd.effects = append(rd.effects, domain.SideEffect{
			OpID: domain.Hash(op), DossierID: id, Action: domain.ActionMerge,
			Target: target, State: domain.SideEffectCommitted, ResultRef: strings.Repeat(oid, 40),
			RequestedAt: at(minute - 2), UpdatedAt: at(minute + 1),
		})
		rd.events = append(rd.events, domain.AuditRow{
			EventID: domain.ID(op + "-committed"), EntityKind: domain.EntitySideEffect,
			EntityID: domain.ID(op), Kind: domain.EventSideEffectCommitted, DossierID: &id,
			At: at(minute),
		})
	}

	// Cancelled item: landed in window, then cancelled; nobody will confirm it.
	cancelled := domain.ID("cancelled-item")
	land(cancelled, "cancel-land", "a", 12)
	rd.events = append(rd.events, transition("cancel-ev", cancelled, domain.DossierCancelled, at(13)))

	// Item with two unconfirmed landings in the same window: only the latest awaits confirmation.
	reworked := domain.ID("reworked-item")
	land(reworked, "rework-1", "b", 14)
	land(reworked, "rework-2", "c", 16)

	// Item landed in [10,20) then superseded by a later landing in [20,30): [10,20) has 0 pending, [20,30) has 1.
	moved := domain.ID("moved-item")
	land(moved, "moved-1", "d", 15)
	land(moved, "moved-2", "e", 25)

	rd.dossiers = []domain.Dossier{
		{ID: cancelled, State: domain.DossierCancelled},
		{ID: reworked, State: domain.DossierDelivered},
		{ID: moved, State: domain.DossierDelivered},
	}

	reporter := metrics.New(&snapshot{reader: rd}, &fixedClock{at: now}, 0)
	read := func(from, to int) domain.LandingToConfirmation {
		t.Helper()
		view, err := reporter.Efficiency(t.Context(), domain.TimeRange{From: at(from), To: at(to)})
		if err != nil {
			t.Fatal(err)
		}
		if view.LandingToConfirmation == nil {
			t.Fatal("efficiency report is missing landing_to_confirmation")
		}
		return *view.LandingToConfirmation
	}
	if got := read(10, 20); got.Pending != 1 {
		t.Errorf("window [10,20) pending = %d, want 1 (only reworked-item's latest landing; exclude cancelled and superseded landings)", got.Pending)
	}
	if got := read(20, 30); got.Pending != 1 {
		t.Errorf("window [20,30) pending = %d, want 1 (moved-item's latest landing)", got.Pending)
	}
}
