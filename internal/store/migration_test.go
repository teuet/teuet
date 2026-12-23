package store

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/teuet/teuet/internal/domain"
)

//go:embed testdata/dup_versions/*.sql
var dupVersionMigrations embed.FS

//go:embed testdata/out_of_order/*.sql
var outOfOrderMigrations embed.FS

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

func TestPreBaselineHistoryRejected(t *testing.T) {
	for _, store := range []struct {
		dir     string
		scripts embed.FS
		version int
	}{
		{"migrations", migrations, 35},
		{"pgmigrations", pgMigrations, 29},
	} {
		t.Run(store.dir, func(t *testing.T) {
			ctx := t.Context()
			db, err := sql.Open("sqlite", ":memory:")
			must(t, err)
			defer db.Close()
			tx, err := db.BeginTx(ctx, nil)
			must(t, err)
			defer tx.Rollback()

			_, err = tx.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0)) STRICT`)
			must(t, err)
			for version := 1; version <= store.version; version++ {
				_, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", version)
				must(t, err)
			}

			// Both migration sets refuse unknown recorded versions before any backend-specific script runs.
			changed, err := applyMigrations(ctx, ledgerSQL{Tx: tx}, store.scripts, store.dir)
			if changed || err == nil || !strings.Contains(err.Error(), "newer than this binary") {
				t.Errorf("applyMigrations = (%v, %v), want (false, newer-ledger error)", changed, err)
			}
			var version, count int
			must(t, tx.QueryRowContext(ctx, "SELECT max(version), count(*) FROM schema_migrations").Scan(&version, &count))
			if version != store.version || count != store.version {
				t.Errorf("history changed to version %d with %d rows", version, count)
			}
		})
	}
}

func TestFreshAndCurrentLedgersOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	files, err := migrations.ReadDir("migrations")
	must(t, err)
	for _, state := range []string{"fresh", "current"} {
		t.Run(state, func(t *testing.T) {
			db := openTestLedger(t, path)
			var first, count int
			must(t, db.db.QueryRowContext(t.Context(), "SELECT min(version), count(*) FROM schema_migrations").Scan(&first, &count))
			if first != 1 || count != len(files) {
				t.Fatalf("history starts at %d with %d rows, want start 1 and %d rows", first, count, len(files))
			}

			ctx := t.Context()
			conn, err := db.db.Conn(ctx)
			must(t, err)
			defer conn.Close()
			var foreignKeys, timeout, sync int
			var journal string
			must(t, conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys))
			must(t, conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout))
			must(t, conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&sync))
			must(t, conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal))
			equal(t, foreignKeys, 1)
			equal(t, timeout, 5000)
			equal(t, sync, 1)
			equal(t, journal, "wal")
		})
	}
}

func TestL3SwitchMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			driver, dsn, dir, scripts, suffix := "sqlite", ":memory:", "migrations", migrations, " STRICT"
			if backend == "postgres" {
				driver, dsn, dir, scripts, suffix = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations, ""
			}
			db, err := sql.Open(driver, dsn)
			must(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			applyLegacySchemaSnapshotMigrations(t, db, scripts, dir, suffix)
			ctx := t.Context()
			_, err = db.ExecContext(ctx, `
				INSERT INTO nodes (id,rev,owner,token_hash,accept_from_json,repos_json,runtimes_json,capabilities_json,registered_at)
					VALUES ('node-a',1,'alice','`+string(testHash("a"))+`','[]','[]','[]','[]',10),
					       ('node-b',1,'bob','`+string(testHash("b"))+`','[]','[]','[]','[]',10);
				INSERT INTO node_heartbeats (node_id,last_seen_at,instance)
					VALUES ('node-a',100,'shared'), ('node-b',100,'worker');
				INSERT INTO hosted_l3_leases VALUES ('alice','node-a',7,200,100)`)
			must(t, err)
			for _, name := range []string{"0004_instruction_drift.sql", "0005_l3_switch.sql"} {
				script, err := scripts.ReadFile(dir + "/" + name)
				must(t, err)
				_, err = db.ExecContext(ctx, string(script))
				must(t, err)
			}
			lease, err := scanHostedL3Lease(db.QueryRowContext(ctx, "SELECT "+hostedL3LeaseColumns+" FROM hosted_l3_leases"))
			must(t, err)
			var ambiguous, worker bool
			must(t, db.QueryRowContext(ctx, `SELECT
				(SELECT legacy_host FROM node_heartbeats WHERE node_id='node-a' AND instance='shared'),
				(SELECT legacy_host FROM node_heartbeats WHERE node_id='node-b' AND instance='worker')`).Scan(&ambiguous, &worker))
			if !ambiguous || worker {
				t.Fatal("only a former hosting node can have an ambiguous instance")
			}
			var mode, digest string
			must(t, db.QueryRowContext(ctx, "SELECT mode, proof_hash FROM hosted_l3_leases").Scan(&mode, &digest))
			if lease.MemberID != "alice" || lease.NodeID != "node-a" || lease.Epoch != 7 || mode != "hosted" || digest != "" || lease.ExpiresAt.UnixMicro() != 200 {
				t.Fatal("migration changed existing lease authority")
			}
			_, err = db.ExecContext(ctx, `UPDATE hosted_l3_leases SET mode='manual',node_id='',epoch=8 WHERE member_id='alice'`)
			must(t, err)
		})
	}
}

// TestAlertKindNeedsNoMigration: the alert kinds live in internal/domain, so a new kind
// needs no schema change. Migration 0008 drops the list but keeps rows and indexes.
func TestAlertKindNeedsNoMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			driver, dsn, dir, scripts, suffix := "sqlite", ":memory:", "migrations", migrations, " STRICT"
			if backend == "postgres" {
				driver, dsn, dir, scripts, suffix = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations, ""
			}
			db, err := sql.Open(driver, dsn)
			must(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			applyLegacySchemaSnapshotMigrations(t, db, scripts, dir, suffix)
			ctx := t.Context()
			apply := func(names ...string) {
				for _, name := range names {
					script, err := scripts.ReadFile(dir + "/" + name)
					must(t, err)
					_, err = db.ExecContext(ctx, string(script))
					must(t, err)
				}
			}
			apply("0004_instruction_drift.sql", "0005_l3_switch.sql", "0006_dossier_waits.sql", "0007_pool_declarations.sql")
			insert := `INSERT INTO alerts (id,kind,root_cause_key,addressee,tier,message,state,opened_at) VALUES `
			_, err = db.ExecContext(ctx, insert+`('a1','run_silent','run_silent:pool-1','alice','P1','quiet','open',10)`)
			must(t, err)
			apply("0008_alert_kind_open.sql")
			var kind string
			must(t, db.QueryRowContext(ctx, `SELECT kind FROM alerts WHERE id='a1'`).Scan(&kind))
			equal(t, kind, "run_silent")
			_, err = db.ExecContext(ctx, insert+`('a2','base_broken','base_broken:repo-1','bob','FYI','broken','open',20)`)
			must(t, err)
			_, err = db.ExecContext(ctx, insert+`('a3','','x','bob','FYI','m','open',20)`)
			if err == nil {
				t.Fatal("an empty kind must stay rejected")
			}
			_, err = db.ExecContext(ctx, insert+`('a4','run_silent','run_silent:pool-1','bob','FYI','m','open',20)`)
			if err == nil {
				t.Fatal("the open root-cause index must survive the migration")
			}
		})
	}
}

// TestExternalPublicationMigration: 0009 opens the side-effect states and adds the binding,
// and keeps every recorded publication with its indexes and references.
func TestExternalPublicationMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			driver, dsn, dir, scripts, suffix := "sqlite", ":memory:", "migrations", migrations, " STRICT"
			if backend == "postgres" {
				driver, dsn, dir, scripts, suffix = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations, ""
			}
			db, err := sql.Open(driver, dsn)
			must(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			ctx := t.Context()
			applyLegacySchemaSnapshotMigrations(t, db, scripts, dir, suffix)
			run := func(statement string) error {
				_, err := db.ExecContext(ctx, statement)
				return err
			}
			for _, name := range []string{"0004_instruction_drift", "0005_l3_switch", "0006_dossier_waits", "0007_pool_declarations", "0008_alert_kind_open"} {
				script, err := scripts.ReadFile(dir + "/" + name + ".sql")
				must(t, err)
				must(t, run(string(script)))
			}
			// The rows are written without their items and runs; the references are checked below.
			if backend == "postgres" {
				must(t, run("SET session_replication_role = replica"))
			} else {
				must(t, run("PRAGMA foreign_keys = OFF"))
			}
			row := func(op, target, state string) string {
				return `INSERT INTO side_effects (op_id,dossier_id,run_id,lease_epoch,intent_rev,action,target,irreversible,state,
					result_ref,reason,requested_at,updated_at,lease_nonce_hash,node_id,held_predicate)
					VALUES ('` + strings.Repeat(op, 64) + `','item','run',3,2,'merge','` + target + `','1','` + state + `','ref','why',10,20,'nonce','node','held')`
			}
			read := func() string {
				rows, err := db.QueryContext(ctx, "SELECT * FROM side_effects WHERE op_id = '"+strings.Repeat("a", 64)+"'")
				must(t, err)
				defer rows.Close()
				columns, err := rows.Columns()
				must(t, err)
				values := make([]any, len(columns))
				for i := range values {
					values[i] = new(any)
				}
				if !rows.Next() {
					t.Fatal("the publication is gone")
				}
				must(t, rows.Scan(values...))
				var out strings.Builder
				for i, name := range columns {
					fmt.Fprintf(&out, "%s=%v ", name, *values[i].(*any))
				}
				return out.String()
			}
			must(t, run(row("a", "refs/heads/main", "outcome_unknown")))
			before := read()
			script, err := scripts.ReadFile(dir + "/0009_external_publication.sql")
			must(t, err)
			must(t, run(string(script)))
			equal(t, read(), before)
			must(t, run(row("b", "example.invalid/alice/project:main", "submitted")))
			if run(row("c", "other", "")) == nil {
				t.Fatal("an empty state must stay rejected")
			}
			must(t, run("UPDATE repositories SET publish_to = NULL"))

			count := func(query string) (n int) {
				must(t, db.QueryRowContext(ctx, query).Scan(&n))
				return n
			}
			indexes, references := "SELECT count(*) FROM sqlite_master WHERE type='index' AND tbl_name='side_effects' AND name IN ('side_effects_dossier','side_effects_run')",
				"SELECT count(*) FROM pragma_foreign_key_list('side_effects') WHERE \"table\" IN ('dossiers','runs')"
			if backend == "postgres" {
				indexes = "SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND indexname IN ('side_effects_dossier','side_effects_run')"
				references = "SELECT count(*) FROM pg_constraint WHERE conrelid='side_effects'::regclass AND contype='f'"
			}
			equal(t, count(indexes), 2)
			equal(t, count(references), 2)
		})
	}
}

// TestBundleArtifactMigration: the artifact type bundle replaces deploy_receipt, and every
// artifact stays in place for the links, verdicts and probe results that reference it.
func TestBundleArtifactMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			driver, dsn, dir, scripts := "sqlite", ":memory:", "migrations", migrations
			if backend == "postgres" {
				driver, dsn, dir, scripts = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations
			}
			db, err := sql.Open(driver, dsn)
			must(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			ctx := t.Context()
			run := func(statement string) error {
				_, err := db.ExecContext(ctx, statement)
				return err
			}
			count := func(query string) (n int) {
				t.Helper()
				must(t, db.QueryRowContext(ctx, query).Scan(&n))
				return n
			}
			hash := func(c string) string { return strings.Repeat(c, 64) }
			artifact := func(c, kind string) string {
				return `INSERT INTO artifacts (sha256,type,schema_ver,cas_ref,size,retention_class,secret_scan)
					VALUES ('` + hash(c) + `','` + kind + `',1,'cas:sha256:` + hash(c) + `',7,'evidence','clean')`
			}
			references := `SELECT count(*) FROM sqlite_master m, pragma_foreign_key_list(m.name) f WHERE m.type='table' AND f."table"='artifacts'`
			// The rows are written without their items and runs, so only artifacts are checked.
			relax := "PRAGMA foreign_keys = OFF"
			if backend == "postgres" {
				references = "SELECT count(*) FROM pg_constraint WHERE confrelid='artifacts'::regclass AND contype='f'"
				relax = "SET session_replication_role = replica"
			}
			held := `SELECT count(*) FROM artifacts a
				JOIN artifact_links l ON l.artifact_sha256 = a.sha256
				JOIN verdicts v ON v.artifact_sha256 = a.sha256
				JOIN probe_results p ON p.delivery_sha256 = a.sha256
				JOIN artifacts e ON e.sha256 = p.evidence_sha256
				WHERE a.type = 'commit' AND a.size = 7 AND a.retention_class = 'evidence' AND e.type = 'log'`

			files, err := scripts.ReadDir(dir)
			must(t, err)
			for _, file := range files {
				script, err := scripts.ReadFile(dir + "/" + file.Name())
				must(t, err)
				if !strings.HasSuffix(file.Name(), "_bundle_artifact.sql") {
					must(t, run(string(script)))
					continue
				}
				must(t, run(relax))
				for _, statement := range []string{
					artifact("a", "commit"), artifact("b", "log"),
					`INSERT INTO artifact_links (id,artifact_sha256,dossier_id,intent_rev,run_id,linked_at) VALUES ('l1','` + hash("a") + `','item',1,'run',10)`,
					`INSERT INTO verdicts (id,artifact_sha256,dossier_id,intent_rev,decision,reason,provenance,principal_id,principal_kind,spot_checked,unsolicited,idempotency_key,created_at)
						VALUES ('v1','` + hash("a") + `','item',1,'approve','fine','human','alice','human','0','0','k1',10)`,
					`INSERT INTO probe_results (id,dossier_id,intent_rev,delivery_sha256,check_id,run_id,evidence_sha256,result,recorded_at)
						VALUES ('p1','item',1,'` + hash("a") + `','suite','run','` + hash("b") + `','pass',10)`,
				} {
					must(t, run(statement))
				}
				before := count(references)
				equal(t, count(held), 1)
				must(t, run(string(script)))
				equal(t, count(held), 1)
				equal(t, count("SELECT count(*) FROM artifacts"), 2)
				equal(t, count(references), before)
				must(t, run(artifact("c", "bundle")))
				if run(artifact("d", "deploy_receipt")) == nil {
					t.Fatal("deploy_receipt must be rejected")
				}
				return
			}
			t.Fatal("no bundle artifact migration")
		})
	}
}

// TestSingleTargetSurvivesMigration: 0013 turns publish_to into the entry for main and leaves an
// open external change and its operation ID alone.
func TestSingleTargetSurvivesMigration(t *testing.T) {
	const target = "example.invalid/alice/project:main"
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			driver, dsn, dir, scripts, suffix := "sqlite", ":memory:", "migrations", migrations, " STRICT"
			if backend == "postgres" {
				driver, dsn, dir, scripts, suffix = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations, ""
			}
			db, err := sql.Open(driver, dsn)
			must(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			ctx := t.Context()
			applyLegacySchemaSnapshotMigrations(t, db, scripts, dir, suffix)
			run := func(statement string) {
				t.Helper()
				_, err := db.ExecContext(ctx, statement)
				must(t, err)
			}
			files, err := scripts.ReadDir(dir)
			must(t, err)
			for _, file := range files[3:] {
				last := strings.HasSuffix(file.Name(), "_publication_targets.sql")
				if last {
					// The change is written without its item and run.
					if backend == "postgres" {
						run("SET session_replication_role = replica")
					} else {
						run("PRAGMA foreign_keys = OFF")
					}
					run(`INSERT INTO repositories (id,root,rev,ref_tips_json,bindings_json,registered_at,publish_to) VALUES
						('repo-1','/alice/project',1,'[]','[]',10,'fake=` + target + `'), ('repo-2','/bob/project',1,'[]','[]',10,NULL)`)
					run(`INSERT INTO side_effects (op_id,dossier_id,run_id,lease_epoch,intent_rev,action,target,irreversible,state,result_ref,requested_at,updated_at)
						VALUES ('` + string(domain.SideEffectOpID("item", 1, domain.ActionMerge, target)) + `','item','run',1,1,'merge','` + target + `','1','submitted','change-1',10,20)`)
				}
				script, err := scripts.ReadFile(dir + "/" + file.Name())
				must(t, err)
				run(string(script))
				if last {
					break // later migrations are not under test
				}
			}
			repo := func(id string) domain.Repository {
				r, err := scanRepository(db.QueryRowContext(ctx, "SELECT "+repositoryColumns+" FROM repositories WHERE id = '"+id+"'"))
				must(t, err)
				return r
			}
			bound := repo("repo-1")
			equal(t, len(bound.Targets), 1)
			equal(t, bound.Targets[0], domain.PublicationTarget{Branch: "refs/heads/main", PublishTo: "fake=" + target})
			equal(t, len(repo("repo-2").Targets), 0)
			var op, state, published string
			must(t, db.QueryRowContext(ctx, "SELECT op_id, state, target FROM side_effects").Scan(&op, &state, &published))
			equal(t, op, string(domain.SideEffectOpID("item", 1, domain.ActionMerge, bound.Targets[0].External())))
			equal(t, state, "submitted")
			if _, open := bound.ExternalTarget(published); !open {
				t.Fatalf("the open change to %s lost its target", published)
			}
		})
	}
}

// TestRuleWakeCausesMigration: 0017 and the later finding batches admit the causes of domain.WakeRules, keeps the recorded
// triggers and still rejects an unknown cause.
func TestRuleWakeCausesMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			driver, dsn, dir, scripts, suffix := "sqlite", ":memory:", "migrations", migrations, " STRICT"
			if backend == "postgres" {
				driver, dsn, dir, scripts, suffix = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations, ""
			}
			db, err := sql.Open(driver, dsn)
			must(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			applyLegacySchemaSnapshotMigrations(t, db, scripts, dir, suffix)
			if backend == "postgres" {
				_, err = db.ExecContext(t.Context(), "SET session_replication_role = replica")
			} else {
				_, err = db.ExecContext(t.Context(), "PRAGMA foreign_keys = OFF")
			}
			must(t, err)
			insert := func(id, cause string) error {
				_, err := db.ExecContext(t.Context(), `INSERT INTO wake_triggers (id,shard_key,dossier_id,intent_rev,cause,detail,created_at)
					VALUES ('`+id+`','KR:kr-1','item',1,'`+cause+`','alice',10)`)
				return err
			}
			must(t, insert("old", "review_block"))
			for _, name := range []string{"0017_rule_wake_causes.sql", "202612240630_finding_batches.sql"} {
				script, err := scripts.ReadFile(dir + "/" + name)
				must(t, err)
				_, err = db.ExecContext(t.Context(), string(script))
				must(t, err)
			}
			l2Causes := 0
			for cause, rule := range domain.WakeRules {
				if rule.Who == "l3" || rule.Who == "summary" {
					continue
				}
				l2Causes++
				must(t, insert(string(cause), string(cause)))
			}
			if insert("unknown", "unknown") == nil {
				t.Fatal("an unknown cause must stay rejected")
			}
			var n int
			must(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM wake_triggers WHERE detail='alice'`).Scan(&n))
			equal(t, n, l2Causes+1)
		})
	}
}

func TestTimestampMigrations(t *testing.T) {
	subset := func(t *testing.T, names ...string) fs.FS {
		t.Helper()
		m := make(fstest.MapFS, len(names))
		for _, name := range names {
			data, err := outOfOrderMigrations.ReadFile("testdata/out_of_order/" + name)
			must(t, err)
			m["migrations/"+name] = &fstest.MapFile{Data: data}
		}
		return m
	}

	type runner struct {
		migrate func(fs.FS) error
		query   func(string, ...any) []int64
		exec    func(string, ...any) error
	}
	withRunner := func(t *testing.T, fn func(context.Context, runner)) {
		t.Helper()
		for _, backend := range []string{"sqlite", "postgres"} {
			t.Run(backend, func(t *testing.T) {
				ctx := t.Context()
				driver, dsn := "sqlite", filepath.Join(t.TempDir(), "ledger.sqlite")
				if backend == "postgres" {
					driver, dsn = "pgx", testPostgresConfig(t).DSN
				}
				openRaw := func() *sql.DB {
					db, err := sql.Open(driver, dsn)
					must(t, err)
					if backend == "sqlite" {
						db.SetMaxOpenConns(1)
					}
					return db
				}
				r := runner{
					migrate: func(scripts fs.FS) error {
						db := openRaw()
						defer db.Close()
						if backend == "postgres" {
							return (&pgDB{ledgerDB: newLedger(db, postgresDialect, false)}).migrate(ctx, scripts, "migrations")
						}
						return migrateSQLiteFrom(ctx, db, scripts, "migrations")
					},
					query: func(q string, args ...any) []int64 {
						db := openRaw()
						defer db.Close()
						rows, err := db.QueryContext(ctx, q, args...)
						must(t, err)
						defer rows.Close()
						var got []int64
						for rows.Next() {
							var v int64
							must(t, rows.Scan(&v))
							got = append(got, v)
						}
						must(t, rows.Err())
						return got
					},
					exec: func(q string, args ...any) error {
						db := openRaw()
						defer db.Close()
						_, err := db.ExecContext(ctx, q, args...)
						return err
					},
				}
				fn(ctx, r)
			})
		}
	}

	versionsFor := func(t *testing.T, names ...string) []int64 {
		t.Helper()
		want := make([]int64, 0, len(names))
		for _, name := range names {
			v, ok := parseMigrationVersion(name)
			if !ok {
				t.Fatalf("bad migration name %q", name)
			}
			want = append(want, v)
		}
		return want
	}

	t.Run("older_lands_after_newer", func(t *testing.T) {
		withRunner(t, func(_ context.Context, r runner) {
			must(t, r.migrate(subset(t, "0001_init.sql", "202602010000_newer.sql")))
			full := []string{"0001_init.sql", "202601010000_older.sql", "202602010000_newer.sql"}
			must(t, r.migrate(subset(t, full...)))
			must(t, r.migrate(subset(t, full...)))

			got := r.query("SELECT version FROM schema_migrations ORDER BY version")
			equal(t, len(got), len(full))
			for i, want := range versionsFor(t, full...) {
				equal(t, got[i], want)
			}
			must(t, r.exec("INSERT INTO t_older (id) VALUES (1)"))
		})
	})

	t.Run("pre_change_ledger_goes_on", func(t *testing.T) {
		withRunner(t, func(_ context.Context, r runner) {
			must(t, r.migrate(subset(t, "0001_init.sql")))
			next := []string{"0001_init.sql", "202601010000_older.sql"}
			must(t, r.migrate(subset(t, next...)))

			got := r.query("SELECT version FROM schema_migrations ORDER BY version")
			equal(t, len(got), len(next))
			for i, want := range versionsFor(t, next...) {
				equal(t, got[i], want)
			}
			must(t, r.exec("INSERT INTO t_older (id) VALUES (1)"))
		})
	})

	t.Run("unknown_recorded_version_refused", func(t *testing.T) {
		withRunner(t, func(_ context.Context, r runner) {
			must(t, r.migrate(subset(t, "0001_init.sql", "202602010000_newer.sql")))
			err := r.migrate(subset(t, "0001_init.sql"))
			if err == nil || !strings.Contains(err.Error(), "the ledger is newer") {
				t.Fatalf("got %v, want newer-ledger refusal", err)
			}
		})
	})
}

// TestL2MessagesMigration: the script lets a run write a message and keeps the recorded steers.
func TestL2MessagesMigration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			driver, dsn, dir, scripts, suffix := "sqlite", ":memory:", "migrations", migrations, " STRICT"
			if backend == "postgres" {
				driver, dsn, dir, scripts, suffix = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations, ""
			}
			db, err := sql.Open(driver, dsn)
			must(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)
			applyLegacySchemaSnapshotMigrations(t, db, scripts, dir, suffix)
			off := "PRAGMA foreign_keys = OFF"
			if backend == "postgres" {
				off = "SET session_replication_role = replica"
			}
			_, err = db.ExecContext(t.Context(), off)
			must(t, err)
			insert := func(id, kind string) error {
				_, err := db.ExecContext(t.Context(), `INSERT INTO steers
					(id,dossier_id,author_id,author_kind,kind,scope,overrides_json,payload_json,unsolicited,disposition,created_at,live,reply)
					VALUES ('`+id+`','item','alice','`+kind+`','append_only','info','[]','{}',FALSE,'applied',10,TRUE,'from bob')`)
				return err
			}
			must(t, insert("old", "l3"))
			script, err := scripts.ReadFile(dir + "/202612232301_l2_messages.sql")
			must(t, err)
			_, err = db.ExecContext(t.Context(), string(script))
			must(t, err)
			must(t, insert("new", "run"))
			if insert("unknown", "node") == nil {
				t.Fatal("an unknown author must stay rejected")
			}
			var n int
			must(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM steers WHERE reply='from bob' AND live AND created_at=10`).Scan(&n))
			equal(t, n, 2)
		})
	}
}
