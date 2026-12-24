package kernel

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestIdleAttentionNamesTheLastLandedItem(t *testing.T) {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	confirmed := func(id domain.ID, ago time.Duration) domain.Dossier {
		when := at.Add(-ago)
		return domain.Dossier{ID: id, Owner: "me", State: domain.DossierConfirmed, ConfirmedAt: &when}
	}
	delivered := domain.Dossier{ID: "d-new", Owner: "other", State: domain.DossierDelivered, Delivery: &domain.Delivery{DeliveredAt: at.Add(-time.Hour)}}
	last := func(dossiers ...domain.Dossier) *domain.LandedRow {
		return buildAttentionView(workFacts{asOf: at, dossiers: dossiers}, "me").Idle.LastLanded
	}

	got := last(confirmed("c-mid", 5*time.Hour), delivered, confirmed("c-old", 71*time.Hour), confirmed("c-future", -time.Hour),
		domain.Dossier{ID: "running", State: domain.DossierRunning})
	if got == nil || got.DossierID != "d-new" || got.Owner != "other" || !got.Since.Equal(at.Add(-time.Hour)) {
		t.Errorf("last landed = %+v, want d-new", got)
	}
	if got := last(confirmed("b", time.Hour), confirmed("a", time.Hour)); got == nil || got.DossierID != "a" {
		t.Errorf("tie = %+v, want the lower id", got)
	}
	if got := last(confirmed("c-stale", 73*time.Hour)); got != nil {
		t.Errorf("last landed = %+v, want none outside the window", got)
	}
}
