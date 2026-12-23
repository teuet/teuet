package kernel

import (
	"context"
	"path/filepath"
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
