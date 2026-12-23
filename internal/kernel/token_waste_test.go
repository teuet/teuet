package kernel

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestTokenWasteAlertLifecycle(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite")))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	var pushes []string
	notify := func(_ context.Context, _ domain.InboxTier, text string) (bool, string, error) {
		pushes = append(pushes, text)
		return true, "", nil
	}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, notify, time.Minute), nil, nil)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, unwrap(svc.CreateObjective(ctx, owner, "Objective", 1))(t).ID, "Result"))(t)
	items := map[domain.ID]domain.Dossier{}
	run := func(member domain.ID, cause domain.RunCause) {
		t.Helper()
		id := ids.NewID()
		r := domain.Run{ID: id, DossierID: new(items[member].ID), Role: domain.RunWorker, Runtime: "fake", Cause: cause, IntentRev: 1,
			NodeID: "node", LeaseEpoch: 1, QueuedAt: clock.at, LeasedAt: &clock.at, EndedAt: &clock.at,
			Outcome: new(domain.RunSucceeded), Tokens: new(int64(100))}
		check(t, db.Update(ctx, func(tx store.Tx) error {
			return tx.InsertRun(ctx, r, processorEvent(ids, domain.EventRunQueued, domain.EntityRun, id, r.DossierID, clock.at))
		}))
	}
	for _, member := range []domain.ID{"alice", "bob"} {
		unwrap(svc.UpsertMember(ctx, owner, UpsertMemberRequest{MemberID: member, Timezone: "UTC"}))(t)
		items[member] = unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: member, Intent: domain.IntentDraft{Goal: "Work"}}))(t)
		for range 4 {
			run(member, domain.RunCauseFirst)
		}
		run(member, domain.RunCauseRejected)
	}
	sweep := func(state domain.AlertState) map[domain.ID]domain.Alert {
		t.Helper()
		check(t, svc.Sweep(ctx))
		alerts := unwrap(read(ctx, db, func(r store.Reader) ([]domain.Alert, error) { return r.Alerts(ctx, &state) }))(t)
		byMember := map[domain.ID]domain.Alert{}
		for _, a := range alerts {
			if a.Kind != domain.AlertTokenWaste {
				continue
			}
			if _, twice := byMember[a.Addressee]; twice {
				t.Fatalf("two alerts for %s", a.Addressee)
			}
			byMember[a.Addressee] = a
		}
		return byMember
	}
	events := func() int {
		rows := unwrap(svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAlertOpened, domain.EventInboxAggregated}}))(t)
		n := 0
		for _, row := range rows {
			if strings.HasPrefix(row.Detail.ReasonCode, "token_waste:") {
				n++
			}
		}
		return n
	}

	first := sweep(domain.AlertOpen)
	equal(t, "one alert each", len(first), 2)
	for member, alert := range first {
		equal(t, "own item", alert.DossierIDs[0], items[member].ID)
	}
	headlines := 0
	for _, text := range pushes {
		if line, rest, _ := strings.Cut(text, "\n"); strings.HasSuffix(line, "repeated rounds, 24 h: 20% of tokens") && strings.HasPrefix(rest, "daily ") {
			headlines++
		}
	}
	equal(t, "digests begin with the token line", headlines, 2)

	// The same cause with other numbers neither opens nor updates an alert.
	clock.at = clock.at.Add(time.Hour)
	run("alice", domain.RunCauseRejected)
	again := sweep(domain.AlertOpen)["alice"]
	equal(t, "same alert", again.ID, first["alice"].ID)
	equal(t, "same text", again.Message, first["alice"].Message)
	equal(t, "events for two alerts", events(), 2)

	// The checks run once per hour, and the alert closes when the share falls.
	for range 10 {
		run("alice", domain.RunCauseFirst)
	}
	equal(t, "still open within the hour", len(sweep(domain.AlertOpen)), 2)
	clock.at = clock.at.Add(time.Hour)
	left := sweep(domain.AlertOpen)
	equal(t, "one alert left", len(left), 1)
	equal(t, "for bob", left["bob"].ID, first["bob"].ID)
	equal(t, "alice's is resolved", sweep(domain.AlertResolved)["alice"].ID, first["alice"].ID)
}

func TestTokenWasteLeavesOutItemsClosedBeforeTheRule(t *testing.T) {
	ctx, f := t.Context(), newFixture(t)
	kr := unwrap(f.svc.CreateKeyResult(ctx, owner, unwrap(f.svc.CreateObjective(ctx, owner, "Objective", 1))(t).ID, "Result"))(t)
	closeItem := func(cause domain.RunCause, tokens int64) domain.ID {
		t.Helper()
		d := unwrap(f.svc.CreateDossier(ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: "alice", Intent: domain.IntentDraft{Goal: "Work"}}))(t)
		at := f.clock.at
		r := domain.Run{ID: f.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", Cause: cause, IntentRev: 1,
			NodeID: "node", LeaseEpoch: 1, QueuedAt: at, LeasedAt: &at, EndedAt: &at, Outcome: new(domain.RunSucceeded), Tokens: &tokens}
		check(t, f.db.Update(ctx, func(tx store.Tx) error {
			return tx.InsertRun(ctx, r, processorEvent(f.ids, domain.EventRunQueued, domain.EntityRun, r.ID, &d.ID, at))
		}))
		return closeAsSystem(t, f, d).ID
	}
	closedItems := func() []domain.Alert {
		t.Helper()
		f.clock.at = f.clock.at.Add(time.Hour)
		check(t, f.svc.Sweep(ctx))
		alerts := unwrap(read(ctx, f.db, func(r store.Reader) ([]domain.Alert, error) { return r.Alerts(ctx, new(domain.AlertOpen)) }))(t)
		return slices.DeleteFunc(alerts, func(a domain.Alert) bool {
			return a.Kind != domain.AlertTokenWaste || !strings.Contains(a.Message, "median")
		})
	}
	for range 7 {
		closeItem(domain.RunCauseFirst, 100)
	}
	closeItem(domain.RunCauseRejected, 1000)
	closeItem(domain.RunCauseRejected, 1000)
	equal(t, "alerts of the first sweep", len(closedItems()), 0)
	fleet := New(f.db, f.clock, f.ids, NewFleetConfig(f.db, f.clock, f.ids, nil, time.Minute), nil, nil).(*service)
	latest := func() int64 {
		return unwrap(read(ctx, f.db, func(r store.Reader) (int64, error) { return r.LatestOutboxCursor(ctx) }))(t)
	}
	wakes := func(cursor int64, id domain.ID) bool {
		t.Helper()
		woke := unwrap(read(ctx, f.db, func(r store.Reader) (waitCheck, error) {
			return fleet.checkWaitInbox(ctx, r, "alice", cursor, "")
		}))(t)
		return slices.ContainsFunc(woke.result.Alerts, func(a domain.Alert) bool { return a.ID == id })
	}
	cursor := latest()
	late := closeItem(domain.RunCauseRejected, 1000)
	alerts := closedItems()
	equal(t, "alerts after a new closed item", len(alerts), 1)
	equal(t, "items of the alert", len(alerts[0].DossierIDs), 1)
	equal(t, "the new item", alerts[0].DossierIDs[0], late)
	equal(t, "the new alert wakes the supervisor", wakes(cursor, alerts[0].ID), true)

	// While the alert is open its items stay current, without a new text or a wake.
	cursor = latest()
	f.clock.at = f.clock.at.Add(12 * time.Hour)
	later := closeItem(domain.RunCauseRejected, 1000)
	for _, want := range [][]domain.ID{{late, later}, {later}} {
		updated := closedItems()
		equal(t, "open alerts", len(updated), 1)
		equal(t, "same alert", updated[0].ID, alerts[0].ID)
		equal(t, "same text", updated[0].Message, alerts[0].Message)
		if !slices.Equal(updated[0].DossierIDs, domain.OrderedIDs(want)) {
			t.Fatalf("items of the alert = %v, want %v", updated[0].DossierIDs, want)
		}
		f.clock.at = f.clock.at.Add(11 * time.Hour)
	}
	equal(t, "its new items wake the supervisor", wakes(cursor, alerts[0].ID), false)
}
