package store

import (
	"database/sql"
	"embed"
	"strings"
	"testing"
)

//go:embed testdata/dup_versions/*.sql
var dupVersionMigrations embed.FS

// TestRunnerRefusesDuplicateMigrationVersions covers the case three parallel deliveries
// hit in production: two embedded migration files landed on the same numeric version.
// The runner must refuse to start with a clear error naming both files, rather than
// surfacing the generic "invalid ledger migration name" the sequential check below would
// otherwise report for whichever file lands out of its expected position.
func TestRunnerRefusesDuplicateMigrationVersions(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	must(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, db.Close()) })

	tx, err := db.BeginTx(ctx, nil)
	must(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })

	_, err = applyMigrations(ctx, ledgerSQL{Tx: tx}, dupVersionMigrations, "testdata/dup_versions")
	if err == nil {
		t.Fatal("applyMigrations accepted two migrations sharing a version")
	}
	for _, want := range []string{"0001_a.sql", "0001_b.sql", "version 1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not clearly name the collision (missing %q)", err, want)
		}
	}
}

func TestTeamModeConstraints(t *testing.T) {
	ctx := t.Context()
	db := openTestLedger(t, ":memory:")

	// Embedded Postgres ledger baseline exists and is readable.
	pgSQL, err := pgMigrations.ReadFile("pgmigrations/0001_baseline.sql")
	if err != nil || len(pgSQL) == 0 {
		t.Fatalf("pgmigrations/0001_baseline.sql missing or empty: err=%v len=%d", err, len(pgSQL))
	}

	// digests accepts relayed_daily.
	if _, err := db.db.ExecContext(ctx, `INSERT INTO digests (id, kind, addressee, period_key, item_count, delivered, sent_at)
		VALUES ('dig-relayed', 'relayed_daily', 'alice', '2026-03-01', 2, 1, 100)`); err != nil {
		t.Fatalf("relayed_daily digest rejected: %v", err)
	}

	// tokens rejects non-64-hex token hashes (K5).
	goodHash := strings.Repeat("c", 64)
	if _, err := db.db.ExecContext(ctx, `INSERT INTO tokens (
		id, principal_id, principal_kind, owner, token_hash, scope_json, created_by, created_by_kind, created_at
	) VALUES ('t-bad', 'alice', 'human', 'alice', 'not-a-sha256', '{}', 'alice', 'human', 10)`); err == nil {
		t.Fatal("malformed token_hash was accepted")
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO tokens (
		id, principal_id, principal_kind, owner, token_hash, scope_json, created_by, created_by_kind, created_at
	) VALUES ('t-ok', 'l3-alice', 'l3', 'alice', '`+goodHash+`', '{}', 'alice', 'human', 10)`); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}

	// team_members rejects self-deputy.
	if _, err := db.db.ExecContext(ctx, `INSERT INTO team_members (id, timezone, deputy_id, joined_at, updated_at)
		VALUES ('alice', 'UTC', 'alice', 10, 10)`); err == nil {
		t.Fatal("self-deputy team_member was accepted")
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO team_members (id, timezone, deputy_id, joined_at, updated_at)
		VALUES ('alice', 'America/Los_Angeles', 'bob', 10, 10)`); err != nil {
		t.Fatalf("valid team_member rejected: %v", err)
	}

	// authorization_grants rejects empty scope.
	if _, err := db.db.ExecContext(ctx, `INSERT INTO authorization_grants (id, human_id, grantee_id, scope, created_at)
		VALUES ('g-bad', 'alice', 'l3-alice', '   ', 10)`); err == nil {
		t.Fatal("empty-scope grant was accepted")
	}
	if _, err := db.db.ExecContext(ctx, `INSERT INTO authorization_grants (id, human_id, grantee_id, scope, repos_json, created_at)
		VALUES ('g-ok', 'alice', 'l3-alice', 'verdict:light', '["repo-1"]', 10)`); err != nil {
		t.Fatalf("valid grant rejected: %v", err)
	}
}
