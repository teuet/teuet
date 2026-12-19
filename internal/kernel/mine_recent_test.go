package kernel

import (
	"fmt"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestRecentlyDeliveredWindowOrderAndCap(t *testing.T) {
	at := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	confirmed := func(id string, ago time.Duration) domain.Dossier {
		w := at.Add(-ago)
		return domain.Dossier{ID: domain.ID(id), Owner: "me", State: domain.DossierConfirmed, ConfirmedAt: &w}
	}
	delivered := func(id string, ago time.Duration) domain.Dossier {
		return domain.Dossier{ID: domain.ID(id), Owner: "other", State: domain.DossierDelivered, Delivery: &domain.Delivery{DeliveredAt: at.Add(-ago)}}
	}
	ids := func(rows []domain.MineRow) (out []string) {
		for _, r := range rows {
			out = append(out, string(r.DossierID))
		}
		return
	}
	v := buildMineView([]domain.Dossier{
		confirmed("c-old", 71*time.Hour),
		delivered("d-new", time.Hour),
		confirmed("c-stale", 73*time.Hour),
		{ID: "running", State: domain.DossierRunning},
		confirmed("c-mid", 5*time.Hour),
	}, nil, "me", at)
	if got, want := fmt.Sprint(ids(v.RecentlyDelivered)), "[d-new c-mid c-old]"; got != want {
		t.Errorf("recent = %s, want %s", got, want)
	}
	if r := v.RecentlyDelivered[0]; r.Owner != "other" || !r.Since.Equal(at.Add(-time.Hour)) {
		t.Errorf("row = %+v", r)
	}
	var many []domain.Dossier
	for i := range 20 {
		many = append(many, confirmed(fmt.Sprintf("c%02d", i), time.Duration(i+1)*time.Minute))
	}
	got := buildMineView(many, nil, "me", at).RecentlyDelivered
	if len(got) != 15 || got[0].DossierID != "c00" || got[14].DossierID != "c14" {
		t.Errorf("cap: %v", ids(got))
	}
	if e := buildMineView(nil, nil, "me", at); e.RecentlyDelivered == nil {
		t.Error("empty list must be [] not null")
	}
}
