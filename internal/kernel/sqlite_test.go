package kernel

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
	_ "modernc.org/sqlite"
)

// Use the published schema with a narrow Store adapter while the real adapter
// is developed on its own lane. Only the planning write under test is needed.
type sqlitePlanningStore struct {
	store.Store
	db *sql.DB
}

func (s sqlitePlanningStore) Update(ctx context.Context, fn func(store.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(sqlitePlanningTx{sql: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

type sqlitePlanningTx struct {
	store.Tx
	sql *sql.Tx
}

func (sqlitePlanningTx) NextOrdinal(context.Context, domain.EntityKind, domain.ID) (int, error) {
	return 1, nil
}

func (tx sqlitePlanningTx) InsertObjective(ctx context.Context, o domain.Objective, ev domain.AuditRow) error {
	detail, err := json.Marshal(ev.Detail)
	if err != nil {
		return err
	}
	_, err = tx.sql.ExecContext(ctx, `INSERT INTO objectives (id, title, priority, created_by, created_at) VALUES (?, ?, ?, ?, ?)`,
		o.ID, o.Title, o.Priority, o.CreatedBy.ID, o.CreatedAt.UnixMicro())
	if err != nil {
		return err
	}
	_, err = tx.sql.ExecContext(ctx, `INSERT INTO audit_events
		(event_id, kind, entity_kind, entity_id, actor_id, actor_kind, at, detail_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.EventID, ev.Kind, ev.EntityKind, ev.EntityID, ev.Actor.ID, ev.Actor.Kind, ev.At.UnixMicro(), string(detail))
	if err != nil {
		return err
	}
	_, err = tx.sql.ExecContext(ctx, `INSERT INTO outbox (event_id) VALUES (?)`, ev.EventID)
	return err
}

func TestSQLiteKernelWriteAndPairedLedgerRows(t *testing.T) {
	ctx := t.Context()
	migration := unwrap(os.ReadFile("../store/migrations/0001_baseline.sql"))(t)
	for _, tc := range []struct {
		name    string
		trigger string
	}{
		{"committed", ""},
		{"failed audit insert", `CREATE TRIGGER reject_write BEFORE INSERT ON audit_events
			BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END;`},
		{"failed outbox insert", `CREATE TRIGGER reject_write BEFORE INSERT ON outbox
			BEGIN SELECT RAISE(ABORT, 'injected outbox failure'); END;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ledger.sqlite")
			db := unwrap(sql.Open("sqlite", path))(t)
			t.Cleanup(func() { _ = db.Close() })
			db.SetMaxOpenConns(1)
			unwrap(db.ExecContext(ctx, "PRAGMA foreign_keys = ON"))(t)
			unwrap(db.ExecContext(ctx, string(migration)))(t)
			if tc.trigger != "" {
				unwrap(db.ExecContext(ctx, tc.trigger))(t)
			}
			clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 1234, time.UTC)}
			svc := New(sqlitePlanningStore{db: db}, clock, &sequentialIDs{}, Config{}, nil, nil)
			objective, err := svc.CreateObjective(ctx, owner, "Ledger durability drill", 1)
			equal(t, "injected failure propagated", err != nil, tc.trigger != "")
			check(t, db.Close())
			reopened := unwrap(sql.Open("sqlite", path))(t)
			t.Cleanup(func() { check(t, reopened.Close()) })
			var objectives, audits, outbox int
			check(t, reopened.QueryRowContext(ctx, `SELECT
				(SELECT count(*) FROM objectives),
				(SELECT count(*) FROM audit_events),
				(SELECT count(*) FROM outbox)`).Scan(&objectives, &audits, &outbox))
			if tc.trigger != "" {
				equal(t, "rollback removed objective, audit, and outbox", [3]int{objectives, audits, outbox}, [3]int{})
				equal(t, "failed write returned no objective", objective.ID, "")
				return
			}
			equal(t, "durable objective, audit, and outbox", [3]int{objectives, audits, outbox}, [3]int{1, 1, 1})
			var kind domain.EventKind
			var recordedAt int64
			check(t, reopened.QueryRowContext(ctx, `SELECT a.kind, a.at FROM objectives o
				JOIN audit_events a ON a.entity_id = o.id JOIN outbox x ON a.event_id = x.event_id
				WHERE o.id = ?`, objective.ID).Scan(&kind, &recordedAt))
			equal(t, "durable event kind", kind, domain.EventOKREntered)
			equal(t, "durable normalized event time", recordedAt, utc(clock.at).UnixMicro())
		})
	}
}
