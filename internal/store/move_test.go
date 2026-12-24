package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func differing(compared []TableComparison) (tables []string) {
	for _, table := range compared {
		if table.SQLite != table.Postgres {
			tables = append(tables, table.Table)
		}
	}
	return tables
}

func TestMoveToPostgresLeavesNoSQLiteSidecars(t *testing.T) {
	ctx, dsn := t.Context(), newPostgres(t)
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	source := openTestLedger(t, path)
	insertDossiers(t, source, makeDossier("d1"))
	must(t, source.Close())

	noSidecars := func() {
		t.Helper()
		files, err := filepath.Glob(path + "*")
		must(t, err)
		equal(t, files, []string{path})
	}
	noSidecars()
	_, err := MoveToPostgres(ctx, path, dsn)
	must(t, err)
	noSidecars()
	_, err = CompareWithPostgres(ctx, path, dsn)
	must(t, err)
	noSidecars()
}

// The records of other tests fill the ledgers that move.
func TestMoveToPostgresKeepsEveryRow(t *testing.T) {
	for name, records := range map[string]func(*testing.T, func() *ledgerDB){
		"records": testRecordRoundTrips, "fleet": testFleetRecordRoundTripsAndReopen,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, dsn, path := t.Context(), newPostgres(t), filepath.Join(t.TempDir(), "ledger.sqlite")
			records(t, func() *ledgerDB { return openTestLedger(t, path) })
			source := openTestLedger(t, path)
			before, err := os.ReadFile(path)
			must(t, err)

			compared, err := MoveToPostgres(ctx, path, dsn)
			must(t, err)
			equal(t, len(differing(compared)), 0)
			after, err := os.ReadFile(path)
			must(t, err)
			equal(t, string(after) == string(before), true)
			var tables []string
			for _, table := range compared {
				tables = append(tables, table.Table)
			}
			equal(t, tables, columns(t, source.db, `SELECT name FROM sqlite_master
				WHERE type = 'table' AND name NOT IN ('schema_migrations', 'sqlite_sequence') ORDER BY name`))

			target := openTestPostgres(t, dsn)
			equal(t, readEvents(t, target), readEvents(t, source))
			foreignKeys := func(db *ledgerDB) []string {
				return columns(t, db.db, `SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid)
					FROM pg_constraint WHERE contype = 'f' AND connamespace = current_schema()::regnamespace ORDER BY 1`)
			}
			equal(t, foreignKeys(target.ledgerDB), foreignKeys(openTestPostgres(t, newPostgres(t)).ledgerDB))
		})
	}
}

func TestMoveToPostgresContinuesCursorsOfPrunedOutbox(t *testing.T) {
	ctx, dsn, path := t.Context(), newPostgres(t), filepath.Join(t.TempDir(), "ledger.sqlite")
	source := openTestLedger(t, path)
	insertDossiers(t, source, makeDossier("d1"))
	events := readEvents(t, source)
	execute(t, source, "DELETE FROM outbox")
	_, err := MoveToPostgres(ctx, path, dsn)
	must(t, err)
	target := openTestPostgres(t, dsn)
	must(t, target.Update(ctx, func(tx Tx) error {
		return tx.AppendEvent(ctx, event("next", "test.next", domain.EntityDossier, "d1"))
	}))
	next := readEvents(t, target)
	equal(t, len(next), 1)
	equal(t, next[0].Cursor, events[len(events)-1].Cursor+1)
	audit := readValue(t, target, func(r Reader) ([]domain.AuditRow, error) { return r.Audit(ctx, AuditFilter{}) })
	equal(t, audit[len(audit)-1].EventID, domain.ID("next"))
}

func TestCompareWithPostgresReportsChangedAndMissingRows(t *testing.T) {
	ctx, dsn, path := t.Context(), newPostgres(t), filepath.Join(t.TempDir(), "ledger.sqlite")
	insertDossiers(t, openTestLedger(t, path), makeDossier("d1"))
	_, err := MoveToPostgres(ctx, path, dsn)
	must(t, err)
	compared, err := CompareWithPostgres(ctx, path, dsn)
	must(t, err)
	equal(t, len(differing(compared)), 0)

	target := openTestPostgres(t, dsn).ledgerDB
	execute(t, target, "UPDATE objectives SET title = title || '.'")
	execute(t, target, "DELETE FROM outbox WHERE cursor = 1")
	compared, err = CompareWithPostgres(ctx, path, dsn)
	equal(t, errors.Is(err, ErrLedgersDiffer), true)
	equal(t, differing(compared), []string{"objectives", "outbox"})
}

// A row Postgres refuses breaks the move off after the first tables were copied.
func TestMoveToPostgresThatBreaksOffIsRefused(t *testing.T) {
	ctx, dsn, path := t.Context(), newPostgres(t), filepath.Join(t.TempDir(), "ledger.sqlite")
	source := openTestLedger(t, path)
	insertDossiers(t, source, makeDossier("d1"))
	execute(t, source, `UPDATE objectives SET title = 'a' || char(0)`)
	_, err := MoveToPostgres(ctx, path, dsn)
	if err == nil || !strings.Contains(err.Error(), `drop the Postgres database "`) || !strings.Contains(err.Error(), "copy table objectives") {
		t.Fatalf("the broken move returned %v", err)
	}
	execute(t, source, "UPDATE objectives SET title = 'a'")

	_, err = OpenPostgres(ctx, dsn)
	equal(t, errors.Is(err, errUnfinishedMove), true)
	for _, again := range []func(context.Context, string, string) ([]TableComparison, error){MoveToPostgres, CompareWithPostgres} {
		_, err = again(ctx, path, dsn)
		equal(t, errors.Is(err, errUnfinishedMove), true)
	}
	_, err = MoveToPostgres(ctx, path, newPostgres(t))
	must(t, err)
}

func TestMoveToPostgresRefusesOlderSchemaAndUsedDatabase(t *testing.T) {
	ctx, dsn, path := t.Context(), newPostgres(t), filepath.Join(t.TempDir(), "ledger.sqlite")
	source := openTestLedger(t, path)
	raw, err := sql.Open("pgx", dsn)
	must(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(ctx, "CREATE TABLE notes (id BIGINT)")
	must(t, err)
	_, err = MoveToPostgres(ctx, path, dsn)
	if err == nil || !strings.HasSuffix(err.Error(), "it is not empty: create a new, empty database for the move") {
		t.Fatalf("a move into a used database returned %v", err)
	}
	execute(t, source, "DELETE FROM schema_migrations WHERE version = (SELECT max(version) FROM schema_migrations)")
	empty := newPostgres(t)
	_, err = MoveToPostgres(ctx, path, empty)
	equal(t, errors.Is(err, errOlderSchema), true)
	equal(t, len(columns(t, raw, "SELECT tablename FROM pg_tables WHERE schemaname = current_schema()")), 1)
}
