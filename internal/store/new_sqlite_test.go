package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func sqliteSchema(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "SELECT type || ' ' || name || ' ' || coalesce(sql, '') FROM sqlite_master UNION ALL SELECT 'migration ' || version FROM schema_migrations ORDER BY 1")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		out = append(out, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNewLedgerEqualsMigratedOne(t *testing.T) {
	migrated, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "migrated.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	if err := migrateSQLite(t.Context(), migrated, nil); err != nil {
		t.Fatal(err)
	}
	want := sqliteSchema(t, migrated)
	for _, path := range []string{":memory:", filepath.Join(t.TempDir(), "ledger.sqlite")} {
		db, err := OpenSQLite(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if got := sqliteSchema(t, db.(*ledgerDB).db); len(want) == 0 || !slices.Equal(got, want) {
			t.Fatalf("%s: schema differs from the migrated one:\n%q\nwant\n%q", path, got, want)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNewLedgerCreatedTwiceAtOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.sqlite")
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			db, err := OpenSQLite(context.Background(), path)
			if err == nil {
				_, err = db.(*ledgerDB).db.Exec("CREATE TABLE IF NOT EXISTS kept (n INTEGER); INSERT INTO kept VALUES (1)")
				_ = db.Close()
			}
			errs[i] = err
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.(*ledgerDB).db.QueryRow("SELECT count(*) FROM kept").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(errs) {
		t.Fatalf("%d of %d writes kept", n, len(errs))
	}
	left, err := filepath.Glob(filepath.Join(dir, ".ledger-*"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 || info.Mode().Perm() != 0o600 {
		t.Fatalf("left %v, mode %v", left, info.Mode())
	}
}

func TestNewLedgerIgnoresLogOfDeletedOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	old, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.(*ledgerDB).db.Exec("CREATE TABLE old (n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(path + "-wal")
	if err != nil || len(log) == 0 {
		t.Fatalf("log of the open ledger: %d bytes, %v", len(log), err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"-wal", log, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSQLite(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.(*ledgerDB).db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = 'old'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the new ledger holds a table of the deleted one")
	}
}
