package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestSQLiteReservesWriterBeforeCallbackReads(t *testing.T) {
	ctx := t.Context()
	db := openTestLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	other, err := db.db.Conn(ctx)
	must(t, err)
	defer other.Close()
	_, err = other.ExecContext(ctx, "PRAGMA busy_timeout = 0")
	must(t, err)
	must(t, db.Update(ctx, func(Tx) error {
		if _, err := other.ExecContext(ctx, "BEGIN IMMEDIATE"); err == nil {
			_, _ = other.ExecContext(ctx, "ROLLBACK")
			t.Fatal("callback began before SQLite reserved the writer")
		}
		return nil
	}))
}

func TestSQLiteWriterWaitsForActiveUpdate(t *testing.T) {
	ctx := t.Context()
	db := openTestLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	must(t, db.Update(ctx, func(Tx) error {
		other, err := db.db.Conn(ctx)
		must(t, err)
		_, err = other.ExecContext(ctx, "PRAGMA busy_timeout = 0")
		must(t, err)
		must(t, other.Close())

		must(t, db.View(ctx, func(Reader) error { return nil }))
		waiting, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		err = db.Update(waiting, func(Tx) error {
			t.Error("second writer ran while an update was active")
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second writer returned %v, want context deadline exceeded", err)
		}
		return nil
	}))
	must(t, db.Update(ctx, func(Tx) error { return nil }))
}

func TestCursorOrderAcrossHandles(t *testing.T) { onBothStores(t, testCursorOrderAcrossHandles) }

func testCursorOrderAcrossHandles(t *testing.T, open func() *ledgerDB) {
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	first, second := open(), open()
	write := func(tx Tx, id domain.ID) error {
		return tx.AppendEvent(ctx, event(id, "test.cursor", domain.EntityDossier, "example"))
	}
	entered, result := make(chan struct{}), make(chan error, 1)
	must(t, first.Update(ctx, func(tx Tx) error {
		must(t, write(tx, "first"))
		go func() {
			result <- second.Update(ctx, func(tx Tx) error {
				close(entered)
				return write(tx, "second")
			})
		}()
		select {
		case <-entered:
			t.Fatal("two handles held the writer at once")
		case <-time.After(50 * time.Millisecond):
		}
		equal(t, len(readEvents(t, second)), 0)
		return nil
	}))
	must(t, waitTestResult(t, result))
	events := readEvents(t, first)
	equal(t, len(events), 2)
	equal(t, events[0].Event.EventID, domain.ID("first"))
	equal(t, events[1].Event.EventID, domain.ID("second"))
}

func TestSQLiteFileURI(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger #1.sqlite")
	ledger, err := OpenSQLite(ctx, path)
	must(t, err)
	must(t, ledger.Close())

	reader, err := OpenSQLiteReadOnly(ctx, path)
	must(t, err)
	must(t, reader.Close())

	version, err := SQLiteSchemaVersion(ctx, path)
	must(t, err)
	if version == 0 {
		t.Fatal("ledger has no applied migrations")
	}
	integrity, err := SQLiteIntegrityCheck(ctx, path)
	must(t, err)
	if integrity != "" {
		t.Fatalf("ledger integrity: %s", integrity)
	}
}

func TestReadOnlyLedgerRefusesWrites(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ledger #%.sqlite")
	insertDossiers(t, openTestLedger(t, path), makeDossier("d1"))
	_, err := SQLiteSchemaVersion(ctx, path)
	must(t, err)
	problem, err := SQLiteIntegrityCheck(ctx, path)
	must(t, err)
	equal(t, problem, "")
	db, err := OpenSQLiteReadOnly(ctx, path)
	must(t, err)
	defer db.Close()
	equal(t, readDossier(t, db, "d1"), makeDossier("d1"))
	equal(t, db.Update(ctx, func(Tx) error {
		t.Fatal("read-only store invoked a writer")
		return nil
	}), ErrReadOnly)
	equal(t, db.Update(ctx, func(tx Tx) error {
		return tx.RecordNodeHeartbeat(ctx, domain.NodeHeartbeat{NodeID: "node", LastSeenAt: testTime}, testTime, nil, false)
	}), ErrReadOnly)
	equal(t, db.RecordL3Heartbeat(ctx, testActor.ID, testTime), ErrReadOnly)
}

func TestConcurrentCASAndAuditDelta(t *testing.T) { onBothStores(t, testConcurrentCASAndAuditDelta) }

func testConcurrentCASAndAuditDelta(t *testing.T, open func() *ledgerDB) {
	ctx, cancel := context.WithTimeout(t.Context(), testcmd.WaitTimeout)
	defer cancel()
	db := open()
	other := open()
	d := makeDossier("d1")
	insertDossiers(t, db, d, makeDossier("d2"))
	initial := readEvents(t, db)

	assertOneCASWinner(t, ctx, db, other, func(i int, tx Tx) error {
		target := d
		target.Rev++
		target.Approach = []string{"example first", "example second"}[i]
		target.LastEventAt = testTime.Add(time.Second)
		candidate := dossierEvent([]domain.ID{"event-first", "event-second"}[i], domain.EventDossierSteered, target)
		return tx.UpdateDossier(ctx, d.Rev, target, candidate)
	})
	afterRace := readDossier(t, db, d.ID)
	equal(t, afterRace.Rev, domain.Revision(2))
	equal(t, len(readEvents(t, db)), len(initial)+1)

	touchAt := testTime.Add(4 * time.Second)
	touch := event("touch", domain.EventDossierTouched, domain.EntityDossier, d.ID)
	touch.At, touch.DossierID = touchAt, &d.ID
	reject := event("rejected", domain.EventSteerRejectedStale, domain.EntityDossier, d.ID)
	reject.At, reject.DossierID = testTime.Add(2*time.Second), &d.ID
	next := afterRace
	next.Rev++
	next.Approach = "Example refinement"
	next.LastEventAt = testTime.Add(3 * time.Second)
	nextEvent := dossierEvent("updated", domain.EventDossierSteered, next)
	bad := next
	bad.Approach = "Stale write"
	must(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.AppendEvent(ctx, reject))
		must(t, tx.TouchDossier(ctx, d.ID, touch))
		got, err := tx.Dossier(ctx, d.ID)
		must(t, err)
		equal(t, got.Rev, afterRace.Rev)
		equal(t, got.LastEventAt, touchAt)
		return tx.UpdateDossier(ctx, afterRace.Rev, next, nextEvent)
	}))
	err := db.Update(ctx, func(tx Tx) error {
		return tx.UpdateDossier(ctx, afterRace.Rev, bad, dossierEvent("stale-attempt", domain.EventDossierSteered, bad))
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale revision returned %v", err)
	}
	got := readDossier(t, db, d.ID)
	next.LastEventAt = touchAt
	equal(t, got, next)

	events := readEvents(t, db)
	raceEvent := events[len(initial)].Event
	must(t, db.View(ctx, func(r Reader) error {
		tests := []struct {
			filter AuditFilter
			want   []domain.AuditRow
		}{
			{AuditFilter{DossierID: &d.ID, AfterRev: &d.Rev, ThroughRev: &next.Rev}, []domain.AuditRow{raceEvent, nextEvent}},
			{AuditFilter{DossierID: &d.ID, ThroughRev: &d.Rev}, []domain.AuditRow{dossierEvent("created-d1", domain.EventDossierCreated, d)}},
			{AuditFilter{DossierID: &d.ID, Kinds: []domain.EventKind{domain.EventSteerRejectedStale}}, []domain.AuditRow{reject}},
			{AuditFilter{DossierID: &d.ID, Window: domain.TimeRange{From: raceEvent.At, To: nextEvent.At},
				Kinds: []domain.EventKind{domain.EventDossierSteered, domain.EventSteerRejectedStale}}, []domain.AuditRow{raceEvent, reject}},
			{AuditFilter{DossierID: &d.ID, Window: domain.TimeRange{From: raceEvent.At.Add(time.Nanosecond), To: reject.At.Add(time.Nanosecond)}},
				[]domain.AuditRow{reject}},
			{AuditFilter{AfterRev: &next.Rev}, []domain.AuditRow{}},
		}
		for _, tc := range tests {
			audit, err := r.Audit(ctx, tc.filter)
			must(t, err)
			equal(t, withoutPosition(audit), tc.want)

			// Match selects the same rows, and those of them in Except are left out.
			matched, err := r.Audit(ctx, AuditFilter{})
			must(t, err)
			matched = slices.DeleteFunc(matched, func(row domain.AuditRow) bool { return !tc.filter.Match(row) })
			equal(t, matched, audit)
			if len(audit) > 0 {
				tc.filter.Except = []int64{audit[0].Position}
				rest, err := r.Audit(ctx, tc.filter)
				must(t, err)
				equal(t, rest, audit[1:])
			}
		}
		return nil
	}))
}

func TestInvalidRelationsRollBack(t *testing.T) {
	onBothStores(t, testInvalidRelationsRollBack)
}

func testInvalidRelationsRollBack(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db := open()
	d := makeDossier("d1")
	d.DependsOn = []domain.ID{"known-or-missing"}
	insertDossiers(t, db, d)
	initial := readEvents(t, db)

	next := d
	next.Rev++
	next.DependsOn = []domain.ID{"new-missing", d.ID}
	ask := domain.Ask{ID: "ask-bad", Kind: domain.AskAuthorization, Addressee: d.Owner, DossierIDs: []domain.ID{d.ID, "missing"},
		Deadline: testTime, TimeoutDefault: domain.TimeoutPark, Tier: domain.InboxP0, State: domain.AskOpen, OpenedAt: testTime}
	blocked := domain.Artifact{SHA256: d.Intent.SHA256, Type: domain.ArtifactCommit, SchemaVer: 1, SecretScan: domain.ScanBlocked}
	for _, tc := range []struct {
		name  string
		want  error
		write func(Tx) error
	}{
		{"self dependency", nil, func(tx Tx) error {
			return tx.UpdateDossier(ctx, d.Rev, next, dossierEvent("event-bad", domain.EventDependencyChanged, next))
		}},
		{"missing ask member", nil, func(tx Tx) error {
			return tx.InsertAsk(ctx, ask, event("event-bad", domain.EventAskOpened, domain.EntityAsk, ask.ID))
		}},
		{"duplicate ask member", ErrConflict, func(tx Tx) error {
			duplicate := ask
			duplicate.DossierIDs = []domain.ID{d.ID, d.ID}
			return tx.InsertAsk(ctx, duplicate, event("event-bad", domain.EventAskOpened, domain.EntityAsk, duplicate.ID))
		}},
		{"blocked artifact", nil, func(tx Tx) error {
			return tx.InsertArtifact(ctx, blocked, event("event-bad", domain.EventArtifactRecorded, domain.EntityArtifact, domain.ID(blocked.SHA256)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Update(ctx, tc.write); err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("unexpected write result: %v", err)
			}
			equal(t, readDossier(t, db, d.ID), d)
			equal(t, readEvents(t, db), initial)
		})
	}
}

func assertOneCASWinner(t *testing.T, ctx context.Context, first, second Database, update func(int, Tx) error) {
	t.Helper()
	release := make(chan struct{})
	results := make(chan error, 2)
	for i, db := range []Database{first, second} {
		go func() {
			<-release
			results <- db.Update(ctx, func(tx Tx) error { return update(i, tx) })
		}()
	}
	close(release)
	wins, conflicts := 0, 0
	for range 2 {
		switch err := <-results; {
		case err == nil:
			wins++
		case errors.Is(err, ErrConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	equal(t, wins, 1)
	equal(t, conflicts, 1)
}
