package store

import (
	"context"
	"database/sql"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestBaselineSchemaMatchesLegacyMigrations compares the baseline and the two
// migrations included in the frozen SQLite catalog fixture against that fixture.
func TestBaselineSchemaMatchesLegacyMigrations(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	db.SetMaxOpenConns(1)
	applyLegacySchemaSnapshotMigrations(t, db, migrations, "migrations", " STRICT")
	got := dumpSQLiteSchema(t, db)
	want, err := os.ReadFile("testdata/legacy_schema_sqlite.txt")
	must(t, err)
	equal(t, got, string(want))
}

// The frozen catalog fixtures include the node-upgrade and L3-journal migrations.
func applyLegacySchemaSnapshotMigrations(t *testing.T, db *sql.DB, scripts fs.FS, dir, tableSuffix string) {
	t.Helper()
	ctx := t.Context()
	_, err := db.ExecContext(ctx, "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0))"+tableSuffix)
	must(t, err)
	for _, name := range []string{"0001_baseline.sql", "0002_node_upgrade.sql", "0003_l3_journal.sql"} {
		script, err := fs.ReadFile(scripts, dir+"/"+name)
		must(t, err)
		_, err = db.ExecContext(ctx, string(script))
		must(t, err)
	}
}

// TestBaselineIsFinalSchemaOnly guards the shape of internal/store/migrations/0001_baseline.sql:
// it must hold the final schema only, with no rebuild table from a SQLite ALTER TABLE rebuild
// left behind, and no literal ALTER or DROP statement replaying migration history.
func TestBaselineIsFinalSchemaOnly(t *testing.T) {
	script, err := migrations.ReadFile("migrations/0001_baseline.sql")
	must(t, err)
	text := string(script)
	upper := strings.ToUpper(text)
	for _, forbidden := range []string{"ALTER TABLE", "DROP TABLE"} {
		if strings.Contains(upper, forbidden) {
			t.Fatalf("baseline contains %q; a final-schema-only file replays no migration history", forbidden)
		}
	}
	if m := regexp.MustCompile(`(?i)CREATE TABLE\s+"?(\w+)"?.*_v\d+`).FindString(text); m != "" {
		t.Fatalf("baseline names a versioned rebuild table: %q", m)
	}
	names := map[string]int{}
	for _, m := range regexp.MustCompile(`(?i)CREATE TABLE\s+"?(\w+)"?`).FindAllStringSubmatch(text, -1) {
		names[m[1]]++
	}
	for name, count := range names {
		if count != 1 {
			t.Fatalf("table %q is created %d times; a final schema creates each table once", name, count)
		}
	}
}

// TestPostgresBaselineSchemaMatchesLegacyMigrations is the Postgres counterpart of
// TestBaselineSchemaMatchesLegacyMigrations: it compares a fresh ledger's catalog (tables,
// columns, constraints, indexes, triggers, functions) against the legacy dump captured once
// from the original, now-retired pgmigrations/0001_ledger through 0029 chain.
func TestPostgresBaselineSchemaMatchesLegacyMigrations(t *testing.T) {
	cfg := testPostgresConfig(t)
	db, err := sql.Open("pgx", cfg.DSN)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	applyLegacySchemaSnapshotMigrations(t, db, pgMigrations, "pgmigrations", "")
	schema := schemaFromDSN(t, cfg.DSN)
	got := dumpPostgresSchema(t, db, schema)
	want, err := os.ReadFile("testdata/legacy_schema_pg.txt")
	must(t, err)
	equal(t, got, string(want))
}

func schemaFromDSN(t *testing.T, dsn string) string {
	t.Helper()
	base, err := url.Parse(dsn)
	must(t, err)
	schema := base.Query().Get("search_path")
	if schema == "" {
		t.Fatal("DSN has no search_path to isolate the dumped schema")
	}
	return schema
}

// dumpSQLiteSchema renders the CREATE statements of a migrated SQLite ledger: both the
// bookkeeping schema_migrations table (built by applyMigrations itself, identically regardless
// of migration file count) and the sqlite_sequence table SQLite creates implicitly for
// AUTOINCREMENT columns are included, since they appear the same way on both sides of the
// comparison this feeds.
func dumpSQLiteSchema(t *testing.T, conn *sql.DB) string {
	t.Helper()
	rows, err := conn.QueryContext(context.Background(),
		`SELECT type, name, sql FROM sqlite_master WHERE sql IS NOT NULL ORDER BY name, type`)
	must(t, err)
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var typ, name, sqlText string
		must(t, rows.Scan(&typ, &name, &sqlText))
		b.WriteString("-- " + typ + " " + name + "\n" + sqlText + ";\n\n")
	}
	must(t, rows.Err())
	return b.String()
}

// pgSchemaDumpQuery renders a migrated Postgres ledger's catalog as deterministic, sorted
// text: one line per column, constraint, index, trigger, and function, each produced by the
// server's own pg_get_*def() builtins rather than reimplementing DDL formatting. Schema-
// qualified names are stripped by the caller (the schema is search_path-scoped per test, so
// regclass casts already come back unqualified; pg_get_triggerdef/indexdef/functiondef do not
// and need the literal replace).
const pgSchemaDumpQuery = `
SELECT string_agg(line, E'\n' ORDER BY grp, sort_key) FROM (
  SELECT 1 AS grp, c.relname || '.' || lpad(a.attnum::text, 5, '0') AS sort_key,
         'COLUMN ' || c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) ||
         CASE WHEN a.attnotnull THEN ' NOT NULL' ELSE '' END ||
         COALESCE(' DEFAULT ' || pg_get_expr(ad.adbin, ad.adrelid), '') AS line
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
  LEFT JOIN pg_attrdef ad ON ad.adrelid = c.oid AND ad.adnum = a.attnum
  WHERE n.nspname = current_schema() AND c.relkind IN ('r', 'p')
  UNION ALL
  SELECT 2, conrelid::regclass::text || '.' || conname,
         'CONSTRAINT ' || conrelid::regclass::text || '.' || conname || ' ' || pg_get_constraintdef(oid)
  FROM pg_constraint
  WHERE connamespace = (SELECT oid FROM pg_namespace WHERE nspname = current_schema())
  UNION ALL
  SELECT 3, indexrelid::regclass::text,
         'INDEX ' || pg_get_indexdef(indexrelid)
  FROM pg_index idx
  JOIN pg_class c ON c.oid = idx.indrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = current_schema() AND NOT idx.indisprimary
  UNION ALL
  SELECT 4, tgrelid::regclass::text || '.' || tgname,
         'TRIGGER ' || pg_get_triggerdef(t.oid)
  FROM pg_trigger t
  JOIN pg_class c ON c.oid = t.tgrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = current_schema() AND NOT t.tgisinternal
  UNION ALL
  SELECT 5, p.proname,
         'FUNCTION ' || pg_get_functiondef(p.oid)
  FROM pg_proc p
  JOIN pg_namespace n ON n.oid = p.pronamespace
  WHERE n.nspname = current_schema()
) x`

func dumpPostgresSchema(t *testing.T, conn *sql.DB, schema string) string {
	t.Helper()
	var dump sql.NullString
	must(t, conn.QueryRowContext(context.Background(), pgSchemaDumpQuery).Scan(&dump))
	return strings.ReplaceAll(dump.String, schema+".", "") + "\n"
}
