package audit_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// reportBrokenBase records a verifier run of the item whose receipt reported packages: a list, or
// a list for each repository.
func (f *auditFixture) reportBrokenBase(item domain.ID, packages any, at time.Time) {
	f.t.Helper()
	run := domain.Run{ID: domain.ID("r-" + string(item) + at.Format("150405")), DossierID: &item, Role: domain.RunVerifier, Runtime: "fake", NodeID: "node-1", LeaseEpoch: 1, IntentRev: 1, QueuedAt: at}
	f.insertRun(run)
	run.EndedAt, run.Outcome = &at, ptr(domain.RunSucceeded)
	raw, _ := json.Marshal(packages)
	field := domain.PackagesBrokenOnBaseField
	if _, several := packages.(map[domain.ID][]string); several {
		field = domain.RepoPackagesBrokenOnBaseField
	}
	ev := f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, &item, at)
	ev.Detail.Changes = []domain.FieldChange{{Field: field, After: raw}}
	f.update(func(tx store.Tx) error { return tx.UpdateRun(f.t.Context(), run.LeaseEpoch, run, ev) })
}

func (f *auditFixture) openBaseBroken(now time.Time) map[string]domain.Alert {
	f.t.Helper()
	f.update(func(tx store.Tx) error {
		_, err := f.eng.RunDetectors(f.t.Context(), tx, waitsOf(tx), nil, now)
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
	if len(alerts) != 3 {
		t.Fatalf("alerts = %+v, want one per repository and owner", alerts)
	}
	if bob := alerts["base_broken:repo-1:bob"]; bob.Addressee != "bob" || !slices.Equal(bob.DossierIDs, []domain.ID{"d-2"}) {
		t.Fatalf("repo-1 alert of bob = %+v", bob)
	}
	one := alerts["base_broken:repo-1"]
	if one.Addressee != "alice" || one.Tier != domain.InboxFYI ||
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
	if bob := alerts["base_broken:repo-1:bob"]; bob.Message == "" || strings.Contains(bob.Message, "example.invalid/alice/ui") || len(alerts) != 2 {
		t.Fatalf("after the first report aged out: %+v", alerts)
	}
	if alerts = f.openBaseBroken(second.Add(audit.BaseBrokenWindow)); len(alerts) != 0 {
		t.Fatalf("alerts after the window = %+v, want none", alerts)
	}
}

func TestBaseBrokenLooksAtEachRepositoryOfAnItem(t *testing.T) {
	f := newAuditFixture(t)
	f.insertDossier(domain.Dossier{ID: "d-1", Owner: "alice", State: domain.DossierDelivered, RepoTargets: []domain.RepoTarget{{RepoID: "repo-1"}, {RepoID: "repo-2"}}})
	at := baseTime.Add(time.Hour)
	f.reportBrokenBase("d-1", []string{"example.invalid/unknown"}, at)
	if alerts := f.openBaseBroken(at); len(alerts) != 0 {
		t.Fatalf("alerts for packages without a repository = %+v", alerts)
	}
	f.reportBrokenBase("d-1", map[domain.ID][]string{"repo-2": {"example.invalid/bob/db"}}, at.Add(time.Minute))
	alerts := f.openBaseBroken(at.Add(time.Minute))
	if got := alerts["base_broken:repo-2"]; len(alerts) != 1 || !strings.HasSuffix(got.Message, ": example.invalid/bob/db") {
		t.Fatalf("alerts = %+v, want one for repo-2", alerts)
	}
}

// TestAlertsReachEveryoneConcerned stalls runs of two owners, then only one without an item.
func TestAlertsReachEveryoneConcerned(t *testing.T) {
	f := newAuditFixture(t)
	queue := func(id domain.ID, item *domain.ID) domain.Run {
		run := domain.Run{ID: id, DossierID: item, Role: domain.RunMerge, QueuedAt: baseTime}
		if item != nil {
			run.IntentRev = 1
		}
		f.update(func(tx store.Tx) error {
			return tx.InsertRun(t.Context(), run, f.ev(domain.EventRunQueued, domain.EntityRun, id, item, baseTime))
		})
		return run
	}
	stalls := func(at time.Time) map[string]domain.Alert {
		f.update(func(tx store.Tx) error {
			_, err := f.eng.RunDetectors(t.Context(), tx, waitsOf(tx), nil, at)
			return err
		})
		var alerts []domain.Alert
		f.update(func(tx store.Tx) (err error) { alerts, err = tx.Alerts(t.Context(), new(domain.AlertOpen)); return })
		out := map[string]domain.Alert{}
		for _, a := range alerts {
			if a.Kind == domain.AlertDispatchStall {
				out[a.RootCauseKey] = a
			}
		}
		return out
	}
	var runs []domain.Run
	for item, owner := range map[domain.ID]domain.ID{"d-1": "alice", "d-2": "bob"} {
		f.insertDossier(domain.Dossier{ID: item, Owner: owner, State: domain.DossierDelivered})
		runs = append(runs, queue("r-"+item, &item))
	}
	now := baseTime.Add(time.Hour)
	first := stalls(now)
	alice, bob := first["dispatch_stall:merge"], first["dispatch_stall:merge:bob"]
	if len(first) != 2 || alice.Addressee != "alice" || !slices.Equal(alice.DossierIDs, []domain.ID{"d-1"}) ||
		bob.Addressee != "bob" || !slices.Equal(bob.DossierIDs, []domain.ID{"d-2"}) {
		t.Fatalf("alerts = %+v, want one for each owner", first)
	}
	for _, run := range runs {
		run.EndedAt, run.Outcome = &now, new(domain.RunCancelled)
		f.update(func(tx store.Tx) error {
			return tx.UpdateRun(t.Context(), 0, run, f.ev(domain.EventRunCompleted, domain.EntityRun, run.ID, run.DossierID, now))
		})
	}
	queue("r-none", nil)
	second := stalls(now.Add(time.Minute))
	if len(second) != 2 || second["dispatch_stall:merge"].ID != alice.ID || second["dispatch_stall:merge:bob"].ID != bob.ID {
		t.Fatalf("alerts without an owner = %+v, want the same two for the people of the space", second)
	}
}

func TestFailoverAlertOpensForEachOwner(t *testing.T) {
	f := newAuditFixture(t)
	seen := map[domain.ID]domain.ID{}
	for _, owner := range []domain.ID{"alice", "bob", "alice", "bob"} {
		item := "d-" + owner
		if seen[owner] == "" {
			f.insertDossier(domain.Dossier{ID: item, Owner: owner, State: domain.DossierRunning})
		}
		var got domain.Alert
		f.update(func(tx store.Tx) (err error) {
			got, _, err = audit.ObserveAlert(t.Context(), tx, f.ids, l0Actor, domain.Alert{Kind: domain.AlertFailover, RootCauseKey: "quota_exhausted:pool-1",
				Addressee: owner, Tier: domain.InboxP1, Message: "quota exhausted", DossierIDs: []domain.ID{item}}, baseTime)
			return err
		})
		if got.Addressee != owner || !slices.Equal(got.DossierIDs, []domain.ID{item}) || seen[owner] != "" && seen[owner] != got.ID {
			t.Fatalf("alert for %s = %+v, first %s", owner, got, seen[owner])
		}
		seen[owner] = got.ID
	}
	if seen["alice"] == seen["bob"] {
		t.Fatal("two owners share one alert")
	}
}
