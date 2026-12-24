package store

import (
	"context"
	"database/sql"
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
	applyLegacySchemaSnapshotMigrations(t, db)
	got := dumpSQLiteSchema(t, db)
	want, err := os.ReadFile("testdata/legacy_schema_sqlite.txt")
	must(t, err)
	equal(t, got, string(want))
}

// The frozen catalog fixture includes the node-upgrade and L3-journal migrations.
func applyLegacySchemaSnapshotMigrations(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	_, err := db.ExecContext(ctx, "CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0)) STRICT")
	must(t, err)
	for _, name := range []string{"0001_baseline.sql", "0002_node_upgrade.sql", "0003_l3_journal.sql"} {
		script, err := migrations.ReadFile("migrations/" + name)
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
