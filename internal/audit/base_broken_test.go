package audit_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// reportBrokenBase records a verifier run of the item whose receipt reported packages.
func (f *auditFixture) reportBrokenBase(item domain.ID, packages []string, at time.Time) {
	f.t.Helper()
	run := domain.Run{ID: domain.ID("r-" + string(item) + at.Format("150405")), DossierID: &item, Role: domain.RunVerifier, Runtime: "fake", NodeID: "node-1", LeaseEpoch: 1, IntentRev: 1, StartedAt: at}
	f.insertRun(run)
	run.EndedAt, run.Outcome = &at, ptr(domain.RunSucceeded)
	raw, _ := json.Marshal(packages)
	ev := f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, &item, at)
	ev.Detail.Changes = []domain.FieldChange{{Field: domain.PackagesBrokenOnBaseField, After: raw}}
	f.update(func(tx store.Tx) error { return tx.UpdateRun(f.t.Context(), run.LeaseEpoch, run, ev) })
}

func (f *auditFixture) openBaseBroken(now time.Time) map[string]domain.Alert {
	f.t.Helper()
	f.update(func(tx store.Tx) error {
		_, err := f.eng.RunDetectors(f.t.Context(), tx, nil, now, nil)
		return err
	})
	open := domain.AlertOpen
	var alerts []domain.Alert
	f.update(func(tx store.Tx) (err error) { alerts, err = tx.Alerts(f.t.Context(), &open); return })
	byRoot := map[string]domain.Alert{}
	for _, a := range alerts {
		if a.Kind == domain.AlertBaseBroken {
			byRoot[a.RootCauseKey] = a
		}
	}
	return byRoot
}

func TestBaseBrokenAlertOpensOncePerRepository(t *testing.T) {
	f := newAuditFixture(t)
	target := func(repo domain.ID) []domain.RepoTarget { return []domain.RepoTarget{{RepoID: repo}} }
	f.insertDossier(domain.Dossier{ID: "d-1", Owner: "alice", State: domain.DossierDelivered, RepoTargets: target("repo-1")})
	f.insertDossier(domain.Dossier{ID: "d-2", Owner: "bob", State: domain.DossierDelivered, RepoTargets: target("repo-1")})
	f.insertDossier(domain.Dossier{ID: "d-3", Owner: "alice", State: domain.DossierDelivered, RepoTargets: target("repo-2")})
	first := baseTime.Add(time.Hour)
	second := first.Add(time.Hour)
	f.reportBrokenBase("d-1", []string{"example.invalid/alice/ui"}, first)
	f.reportBrokenBase("d-2", []string{"example.invalid/bob/db"}, second)
	f.reportBrokenBase("d-3", []string{"example.invalid/alice/web"}, second)

	// Detection repeats without opening a second alert.
	f.openBaseBroken(second)
	alerts := f.openBaseBroken(second.Add(time.Minute))
	if len(alerts) != 2 {
		t.Fatalf("alerts = %+v, want one per repository", alerts)
	}
	one := alerts["base_broken:repo-1"]
	if one.Addressee != "bob" || one.Tier != domain.InboxFYI ||
		!strings.Contains(one.Message, "example.invalid/alice/ui") || !strings.Contains(one.Message, "example.invalid/bob/db") ||
		strings.Contains(one.Message, "example.invalid/alice/web") {
		t.Fatalf("repo-1 alert = %+v", one)
	}
	two := alerts["base_broken:repo-2"]
	if two.Addressee != "alice" || !strings.Contains(two.Message, "example.invalid/alice/web") {
		t.Fatalf("repo-2 alert = %+v", two)
	}

	// The first report ages out of the window; the alert keeps the later one.
	alerts = f.openBaseBroken(first.Add(audit.BaseBrokenWindow))
	if strings.Contains(alerts["base_broken:repo-1"].Message, "example.invalid/alice/ui") || len(alerts) != 2 {
		t.Fatalf("after the first report aged out: %+v", alerts)
	}
	if alerts = f.openBaseBroken(second.Add(audit.BaseBrokenWindow)); len(alerts) != 0 {
		t.Fatalf("alerts after the window = %+v, want none", alerts)
	}
}
