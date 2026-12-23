package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/teuet/teuet/internal/domain"
)

func testPostgresConfig(t *testing.T) PostgresConfig {
	t.Helper()
	dsn := os.Getenv("TEUET_PG_URL")
	if dsn == "" {
		t.Skip("TEUET_PG_URL is unset")
	}
	base, err := url.Parse(dsn)
	must(t, err)
	admin, err := sql.Open("pgx", dsn)
	must(t, err)
	t.Cleanup(func() { must(t, admin.Close()) })
	var random [8]byte
	_, err = rand.Read(random[:])
	must(t, err)
	name := "teuet_store_" + hex.EncodeToString(random[:])
	schema := pgx.Identifier{name}.Sanitize()
	_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
	must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		must(t, err)
	})
	q := base.Query()
	q.Set("search_path", name)
	q.Set("application_name", name)
	base.RawQuery = q.Encode()
	key := fnv.New64a()
	key.Write([]byte(name))
	return PostgresConfig{DSN: base.String(), LeaderLockKey: int64(key.Sum64())}
}

func openTestPostgres(t *testing.T, cfg PostgresConfig) *pgDB {
	t.Helper()
	db, err := OpenPostgres(t.Context(), cfg)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db.(*pgDB)
}

// Exercise the same records, guards, and reopens through both dialects.
func testLedgerDialects(t *testing.T, test func(*testing.T, func() TeamDatabase)) {
	t.Helper()
	t.Run("SQLite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ledger #1?.sqlite")
		test(t, func() TeamDatabase { return openTestLedger(t, path) })
	})
	t.Run("Postgres", func(t *testing.T) {
		cfg := testPostgresConfig(t)
		test(t, func() TeamDatabase { return openTestPostgres(t, cfg) })
	})
}

func TestPostgresAuditPartitions(t *testing.T) {
	ctx := t.Context()
	db := openTestPostgres(t, testPostgresConfig(t))
	february := testTime
	march := time.Date(2025, time.March, 1, 0, 0, 0, 0, time.UTC)
	january := march.AddDate(0, -1, 0).Add(-time.Microsecond)
	e := event("preexisting", "test.partition", domain.EntityDossier, "example")
	e.At = february
	must(t, db.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, e) }))
	before := readEvents(t, db)

	must(t, EnsureAuditPartitions(ctx, db, february, march))
	must(t, EnsureAuditPartitions(ctx, db, february, march))
	equal(t, readEvents(t, db), before)

	for _, fixture := range []struct {
		id   domain.ID
		at   time.Time
		part string
	}{
		{"preexisting", february, "audit_events_2025_02"},
		{"boundary", march, "audit_events_2025_03"},
		{"fallback", january, "audit_events_default"},
	} {
		if fixture.id != e.EventID {
			added := e
			added.EventID, added.At = fixture.id, fixture.at
			must(t, db.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, added) }))
		}
		var part string
		must(t, db.db.QueryRowContext(ctx, `SELECT relname FROM audit_events JOIN pg_class ON oid = audit_events.tableoid
			WHERE event_id = $1`, fixture.id).Scan(&part))
		equal(t, part, fixture.part)
	}

	err := db.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, e) })
	must(t, err)
	e.At = march
	err = db.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, e) })
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("same event ID in another month returned %v", err)
	}
	// The reverse FK must reject an extra audit row at a different timestamp,
	// including a write outside the Go transaction path.
	_, err = db.db.ExecContext(ctx, `INSERT INTO audit_events (`+auditColumns+`)
		SELECT event_id, kind, entity_kind, entity_id, dossier_id, dossier_rev, actor_id, actor_kind, $1, detail_json
		FROM audit_events WHERE event_id = $2`, march.UnixMicro(), e.EventID)
	equal(t, sqlState(err), "23503")
	d := makeDossier("audit-revision")
	insertDossiers(t, db, d)
	tx, err := db.db.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events (`+auditColumns+`)
		SELECT 'mismatched', kind, entity_kind, entity_id, dossier_id, dossier_rev, actor_id, actor_kind, at, detail_json
		FROM audit_events WHERE event_id = $1`, "created-"+d.ID)
	must(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO outbox (event_id, event_at) VALUES ($1, $2)", "mismatched", d.LastEventAt.UnixMicro())
	must(t, err)
	equal(t, sqlState(tx.Commit()), "23503")

	_, err = db.db.ExecContext(ctx, "DELETE FROM audit_events WHERE event_id = $1", e.EventID)
	if err == nil {
		t.Fatal("moving rows to a partition disabled append-only protection")
	}
	equal(t, len(readEvents(t, db)), 6)
}

func TestPostgresUpdateRetryAndReadOnly(t *testing.T) {
	ctx := t.Context()
	cfg := testPostgresConfig(t)
	db := openTestPostgres(t, cfg)
	e := event("retry", "test.retry", domain.EntityDossier, "example")
	attempts := 0
	must(t, db.Update(ctx, func(tx Tx) error {
		attempts++
		if err := tx.AppendEvent(ctx, e); err != nil {
			return err
		}
		switch attempts {
		case 1:
			return raiseSQLState(ctx, tx, "40001")
		case 2:
			return raiseSQLState(ctx, tx, "40P01")
		default:
			return nil
		}
	}))
	equal(t, attempts, 3)
	before := readEvents(t, db)
	equal(t, len(before), 1)
	equal(t, before[0].Event, e)

	attempts = 0
	err := db.Update(ctx, func(tx Tx) error {
		attempts++
		return raiseSQLState(ctx, tx, "23514")
	})
	equal(t, sqlState(err), "23514")
	equal(t, attempts, 1)

	attempts = 0
	err = db.Update(ctx, func(tx Tx) error {
		attempts++
		return raiseSQLState(ctx, tx, "40001")
	})
	equal(t, sqlState(err), "40001")
	equal(t, attempts, 6)
	equal(t, readEvents(t, db), before)

	cfg.ReadOnly = true
	replica := openTestPostgres(t, cfg)
	equal(t, readEvents(t, replica), before)
	equal(t, replica.Update(ctx, func(Tx) error {
		t.Fatal("read-only store invoked a writer")
		return nil
	}), ErrReadOnly)
	equal(t, replica.RecordHeartbeat(ctx, domain.NodeHeartbeat{NodeID: "node", LastSeenAt: testTime}, testTime, nil), ErrReadOnly)
	_, acquired, err := replica.TryAcquire(ctx)
	equal(t, acquired, false)
	equal(t, err, ErrReadOnly)
	equal(t, EnsureAuditPartitions(ctx, replica, testTime, testTime), ErrReadOnly)
}

func raiseSQLState(ctx context.Context, tx Tx, state string) error {
	_, err := tx.(*ledgerTx).tx.ExecContext(ctx, "DO $$ BEGIN RAISE SQLSTATE '"+state+"'; END; $$")
	return err
}

func TestPostgresCursorOrderAcrossWriters(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := testPostgresConfig(t)
	first := openTestPostgres(t, cfg)
	second := openTestPostgres(t, cfg)
	write := func(tx Tx, id domain.ID) error {
		return tx.AppendEvent(ctx, event(id, "test.cursor", domain.EntityDossier, "example"))
	}
	staged := make(chan struct{})
	unblock := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		results <- first.Update(ctx, func(tx Tx) error {
			if err := write(tx, "first"); err != nil {
				return err
			}
			close(staged)
			select {
			case <-unblock:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	waitTestResult(t, staged)
	go func() { results <- second.Update(ctx, func(tx Tx) error { return write(tx, "second") }) }()
	waitForBackend(t, second.db, `SELECT pid FROM pg_locks WHERE relation = 'outbox'::regclass
		AND mode = 'ShareRowExclusiveLock' AND NOT granted`)
	equal(t, len(readEvents(t, second)), 0)
	close(unblock)
	must(t, waitTestResult(t, results))
	must(t, waitTestResult(t, results))
	events := readEvents(t, second)
	equal(t, len(events), 2)
	equal(t, events[0].Event.EventID, domain.ID("first"))
	equal(t, events[1].Event.EventID, domain.ID("second"))
}
