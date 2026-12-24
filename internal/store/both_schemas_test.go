package store

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestBothStoresHaveTheSameMigrations needs no Postgres: a migration written for one store only fails here.
func TestBothStoresHaveTheSameMigrations(t *testing.T) {
	names := func(scripts fs.FS, dir string) []string {
		files, err := fs.ReadDir(scripts, dir)
		must(t, err)
		_, _, err = parseMigrationFiles(dir, files)
		must(t, err)
		var names []string
		for _, file := range files {
			names = append(names, file.Name())
		}
		return names
	}
	postgres := names(pgMigrations, "pgmigrations")
	baseline, _, _ := strings.Cut(postgres[0], "_")
	later := slices.DeleteFunc(names(migrations, "migrations"), func(name string) bool {
		version, _, _ := strings.Cut(name, "_")
		return len(version) == 4 || version <= baseline
	})
	if !slices.Equal(postgres[1:], later) {
		t.Fatalf("after the Postgres baseline, pgmigrations has %q and migrations has %q", postgres[1:], later)
	}
}

// TestBothStoresHaveTheSameColumns compares every table and column: type, NULL, primary key and text order.
func TestBothStoresHaveTheSameColumns(t *testing.T) {
	postgres := openTestPostgres(t, newPostgres(t))
	sqlite := openTestLedger(t, filepath.Join(t.TempDir(), "ledger.sqlite"))
	want := columns(t, sqlite.db, `SELECT m.name || '.' || c.name || ' ' || CASE
			WHEN instr(replace(m.sql, ' ', ''), 'CHECK(' || c.name || 'IN(0,1))') > 0 THEN 'BOOLEAN' ELSE c.type END ||
			CASE WHEN c."notnull" OR c.pk > 0 THEN ' NOT NULL' ELSE '' END || CASE WHEN c.pk > 0 THEN ' KEY ' || c.pk ELSE '' END
		FROM sqlite_master m, pragma_table_info(m.name) c WHERE m.type = 'table' AND m.name <> 'sqlite_sequence'`)
	want = append(want, "audit_events.rowid INTEGER NOT NULL") // implicit in SQLite
	slices.Sort(want)
	got := columns(t, postgres.db, `SELECT c.table_name || '.' || c.column_name || ' ' || CASE c.data_type
			WHEN 'bigint' THEN 'INTEGER' WHEN 'double precision' THEN 'REAL' WHEN 'boolean' THEN 'BOOLEAN'
			WHEN 'text' THEN CASE c.collation_name WHEN 'C' THEN 'TEXT' ELSE 'TEXT without COLLATE "C"' END ELSE c.data_type END ||
			CASE c.is_nullable WHEN 'NO' THEN ' NOT NULL' ELSE '' END || COALESCE(' KEY ' || k.ordinal_position, '')
		FROM information_schema.columns c
		LEFT JOIN information_schema.table_constraints p ON p.constraint_type = 'PRIMARY KEY'
			AND p.table_schema = c.table_schema AND p.table_name = c.table_name
		LEFT JOIN information_schema.key_column_usage k ON k.constraint_schema = p.constraint_schema
			AND k.constraint_name = p.constraint_name AND k.table_name = c.table_name AND k.column_name = c.column_name
		WHERE c.table_schema = current_schema()`)
	slices.Sort(got)
	for _, column := range want {
		if !slices.Contains(got, column) {
			t.Errorf("Postgres lacks %s", column)
		}
	}
	for _, column := range got {
		if !slices.Contains(want, column) {
			t.Errorf("SQLite lacks %s", column)
		}
	}
}

func columns(t *testing.T, db *sql.DB, query string) (found []string) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		var column string
		must(t, rows.Scan(&column))
		found = append(found, column)
	}
	must(t, rows.Err())
	return found
}
