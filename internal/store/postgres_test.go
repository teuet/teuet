package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

// newPostgres makes an empty schema for one test and returns its DSN.
func newPostgres(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEUET_PG_URL")
	if dsn == "" {
		t.Skip("TEUET_PG_URL is unset")
	}
	admin, err := sql.Open("pgx", dsn)
	must(t, err)
	t.Cleanup(func() { must(t, admin.Close()) })
	name := "teuet_store_" + strings.ToLower(rand.Text())
	_, err = admin.ExecContext(t.Context(), "CREATE SCHEMA "+name)
	must(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+name+" CASCADE")
		must(t, err)
	})
	own, err := url.Parse(dsn)
	must(t, err)
	q := own.Query()
	q.Set("search_path", name)
	q.Set("application_name", name)
	own.RawQuery = q.Encode()
	return own.String()
}

func openTestPostgres(t *testing.T, dsn string) *pgDB {
	t.Helper()
	db, err := OpenPostgres(t.Context(), dsn)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	return db.(*pgDB)
}

// onBothStores runs a storage test on SQLite and on Postgres. Each call of open is another handle
// of the same ledger.
func onBothStores(t *testing.T, test func(t *testing.T, open func() *ledgerDB)) {
	t.Helper()
	t.Run("SQLite", func(t *testing.T) {
		name := "ledger #1?.sqlite"
		if runtime.GOOS == "windows" {
			name = "ledger #1%.sqlite"
		}
		path := filepath.Join(t.TempDir(), name)
		test(t, func() *ledgerDB { return openTestLedger(t, path) })
	})
	t.Run("Postgres", func(t *testing.T) {
		dsn := newPostgres(t)
		test(t, func() *ledgerDB { return openTestPostgres(t, dsn).ledgerDB })
	})
}

// failWrite makes the insert of one event into a table fail until the returned function runs.
func failWrite(t *testing.T, db *ledgerDB, table string, id domain.ID) func() {
	t.Helper()
	if db.postgres {
		execute(t, db, "ALTER TABLE "+table+" ADD CONSTRAINT fail_write CHECK (event_id <> '"+string(id)+"') NOT VALID")
		return func() { execute(t, db, "ALTER TABLE "+table+" DROP CONSTRAINT fail_write") }
	}
	execute(t, db, "CREATE TRIGGER fail_write BEFORE INSERT ON "+table+" WHEN new.event_id = '"+string(id)+`'
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	return func() { execute(t, db, "DROP TRIGGER fail_write") }
}

// failCommit lets the insert of one event pass and the commit fail.
func failCommit(t *testing.T, db *ledgerDB, id domain.ID) func() {
	t.Helper()
	if db.postgres {
		execute(t, db, `CREATE CONSTRAINT TRIGGER fail_commit AFTER INSERT ON outbox DEFERRABLE INITIALLY DEFERRED
			FOR EACH ROW WHEN (new.event_id = '`+string(id)+"') EXECUTE FUNCTION reject_mutation()")
		return func() { execute(t, db, "DROP TRIGGER fail_commit ON outbox") }
	}
	execute(t, db, `CREATE TABLE deferred (id TEXT REFERENCES objectives(id) DEFERRABLE INITIALLY DEFERRED);
		CREATE TRIGGER fail_commit AFTER INSERT ON outbox WHEN new.event_id = '`+string(id)+`'
		BEGIN INSERT INTO deferred VALUES ('missing'); END`)
	return func() { execute(t, db, "DROP TRIGGER fail_commit") }
}

func execute(t *testing.T, db *ledgerDB, statement string) {
	t.Helper()
	_, err := db.db.ExecContext(t.Context(), statement)
	must(t, err)
}

func TestPostgresRefusesLedgerOfOlderVersion(t *testing.T) {
	dsn := newPostgres(t)
	raw, err := sql.Open("pgx", dsn)
	must(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(t.Context(), "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY); INSERT INTO schema_migrations VALUES (1), (2)")
	must(t, err)
	_, err = OpenPostgres(t.Context(), dsn)
	if err == nil || !strings.HasSuffix(err.Error(), "this ledger was made by an older version of teuet: create a new database") {
		t.Fatalf("opening an older ledger returned %v", err)
	}
	var tables int
	must(t, raw.QueryRowContext(t.Context(), "SELECT count(*) FROM pg_tables WHERE schemaname = current_schema()").Scan(&tables))
	equal(t, tables, 1)
}

func TestPostgresReadOnlyRefusesWrites(t *testing.T) {
	ctx, dsn := t.Context(), newPostgres(t)
	insertDossiers(t, openTestPostgres(t, dsn).ledgerDB, makeDossier("d1"))
	db, err := OpenPostgresReadOnly(ctx, dsn)
	must(t, err)
	defer db.Close()
	equal(t, readDossier(t, db, "d1").ID, domain.ID("d1"))
	equal(t, db.Update(ctx, func(Tx) error { return nil }), ErrReadOnly)
	equal(t, db.RecordL3Heartbeat(ctx, "alice", testTime), ErrReadOnly)
	if _, ok := db.(Elector); ok {
		t.Fatal("a read-only ledger can lead")
	}
}

func TestPostgresLeaderChanges(t *testing.T) {
	ctx, dsn := t.Context(), newPostgres(t)
	first, second := openTestPostgres(t, dsn), openTestPostgres(t, dsn)
	acquire := func(db *pgDB) LeaderLease {
		t.Helper()
		lease, err := db.TryAcquire(ctx)
		must(t, err)
		return lease
	}
	lease := acquire(first)
	if lease == nil || acquire(second) != nil || acquire(first) != nil {
		t.Fatal("not exactly one server leads")
	}
	lease.Release()
	lease = acquire(second)
	if lease == nil {
		t.Fatal("a released ledger has no new leader")
	}
	// Postgres ends the session of a server that dies.
	_, err := first.db.ExecContext(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks JOIN pg_stat_activity USING (pid)
		WHERE locktype = 'advisory' AND application_name = current_setting('application_name')`)
	must(t, err)
	waitTestResult(t, lease.Lost())
	lease = acquire(first)
	if lease == nil {
		t.Fatal("the other server cannot lead after the first one died")
	}
	must(t, first.Close())
	waitTestResult(t, lease.Lost())
}

func TestPostgresWakesOtherServer(t *testing.T) {
	ctx, dsn := t.Context(), newPostgres(t)
	writer, watcher := openTestPostgres(t, dsn), openTestPostgres(t, dsn)
	const listeners = `FROM pg_stat_activity WHERE query LIKE 'LISTEN %' AND application_name = current_setting('application_name')`
	listening := func() (n int) {
		must(t, writer.db.QueryRowContext(ctx, "SELECT count(*) "+listeners).Scan(&n))
		return n
	}
	var cursor int64
	for _, id := range []domain.ID{"first", "after a lost session"} {
		for deadline := time.Now().Add(testcmd.WaitTimeout); listening() != 2; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("both PostgreSQL listeners did not connect")
			}
		}
		bounded, cancel := context.WithTimeout(ctx, 3*time.Second) // shorter than the safety poll
		defer cancel()
		waited := make(chan error, 1)
		go func() { waited <- watcher.Wait(bounded, cursor) }()
		must(t, writer.Update(ctx, func(tx Tx) error {
			return tx.AppendEvent(ctx, event(id, "test.wake", domain.EntityDossier, "example"))
		}))
		must(t, waitTestResult(t, waited))
		events := readEvents(t, watcher)
		equal(t, events[len(events)-1].Event.EventID, id)
		cursor = events[len(events)-1].Cursor
		_, err := writer.db.ExecContext(ctx, "SELECT pg_terminate_backend(pid) "+listeners)
		must(t, err)
	}
}
