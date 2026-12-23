package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDropSteerConflictsMigration verifies that a ledger created before migration 18
// (with the old steer_conflicts table present) migrates cleanly on SQLite and Postgres
// and drops steer_conflicts.
func TestDropSteerConflictsMigration(t *testing.T) {
	ctx := t.Context()

	t.Run("SQLite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "old-ledger.sqlite")
		raw, err := sql.Open("sqlite", path)
		must(t, err)
		raw.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = raw.Close() })

		// Apply all prior migrations so steer_conflicts exists with its original schema.
		entries, err := migrations.ReadDir("migrations")
		must(t, err)
		tx, err := raw.BeginTx(ctx, nil)
		must(t, err)
		_, err = tx.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0)) STRICT`)
		must(t, err)
		for _, entry := range entries {
			if entry.Name() == "202612240026_drop_steer_conflicts.sql" {
				continue
			}
			body, err := migrations.ReadFile("migrations/" + entry.Name())
			must(t, err)
			_, err = tx.ExecContext(ctx, string(body))
			must(t, err)
			var ver int
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version) VALUES (?)`, mustVersion(t, entry.Name())); err != nil {
				t.Fatalf("record migration %s: %v", entry.Name(), err)
			}
			_ = ver
		}
		must(t, tx.Commit())

		// Confirm steer_conflicts exists before migration 18.
		var name string
		must(t, raw.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='steer_conflicts'`).Scan(&name))
		must(t, raw.Close())

		// Open through OpenSQLite, which runs migration 18.
		db, err := OpenSQLite(ctx, path)
		must(t, err)
		t.Cleanup(func() { _ = db.Close() })

		var after string
		err = db.(*sqliteDB).db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name='steer_conflicts'`).Scan(&after)
		if err != sql.ErrNoRows {
			t.Fatalf("steer_conflicts still exists after migration 18: name=%q err=%v", after, err)
		}
	})

	t.Run("Postgres", func(t *testing.T) {
		body, err := pgMigrations.ReadFile("pgmigrations/202612240026_drop_steer_conflicts.sql")
		must(t, err)
		if !strings.Contains(strings.ToUpper(string(body)), "DROP TABLE IF EXISTS STEER_CONFLICTS") {
			t.Fatalf("pgmigrations/202612240026_drop_steer_conflicts.sql = %q", string(body))
		}
		url := os.Getenv("TEUET_PG_URL")
		if url == "" {
			t.Skip("TEUET_PG_URL is not set")
		}
		db, err := OpenPostgres(ctx, PostgresConfig{DSN: url})
		must(t, err)
		t.Cleanup(func() { _ = db.Close() })
		var exists bool
		must(t, db.(*pgDB).db.QueryRowContext(ctx, `SELECT to_regclass('steer_conflicts') IS NOT NULL`).Scan(&exists))
		if exists {
			t.Fatal("steer_conflicts still exists in Postgres after migration 18")
		}
	})
}

func mustVersion(t *testing.T, name string) int {
	t.Helper()
	prefix, _, _ := strings.Cut(name, "_")
	var v int
	for _, ch := range prefix {
		v = v*10 + int(ch-'0')
	}
	return v
}
