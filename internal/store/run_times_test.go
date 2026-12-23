package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestMigrationRunTimesAndOldRows(t *testing.T) {
	for _, backend := range []string{"SQLite", "Postgres"} {
		t.Run(backend, func(t *testing.T) {
			testMigrationRunTimesAndOldRows(t, backend)
		})
	}
}

func testMigrationRunTimesAndOldRows(t *testing.T, backend string) {
	const runTimesMigration = "202612232345_run_times.sql"
	ctx := t.Context()
	driver, dsn, dir, scripts, dialect := "sqlite", ":memory:", "migrations", migrations, sqliteDialect
	if backend == "Postgres" {
		driver, dsn, dir, scripts, dialect = "pgx", testPostgresConfig(t).DSN, "pgmigrations", pgMigrations, postgresDialect
	}
	raw, err := sql.Open(driver, dsn)
	must(t, err)
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, raw.Close()) })

	// Apply main's migrations to simulate an existing ledger.
	tx, err := raw.BeginTx(ctx, nil)
	must(t, err)
	entries, err := scripts.ReadDir(dir)
	must(t, err)
	_, err = tx.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY)`)
	must(t, err)
	for _, entry := range entries {
		if entry.Name() == runTimesMigration {
			continue
		}
		sqlBytes, readErr := scripts.ReadFile(dir + "/" + entry.Name())
		must(t, readErr)
		if _, err := tx.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", entry.Name(), err)
		}
		version, ok := parseMigrationVersion(entry.Name())
		if !ok {
			t.Fatalf("parse version %s", entry.Name())
		}
		_, err = tx.ExecContext(ctx, dialect.bind("INSERT INTO schema_migrations(version) VALUES (?)"), version)
		must(t, err)
	}
	must(t, tx.Commit())

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	hash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// Seed objective, KR, dossier, artifact, three legacy runs, audit events, and an old probe row.
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := raw.ExecContext(ctx, dialect.bind(q), args...)
		must(t, err)
	}
	exec(`INSERT INTO objectives(id, title, priority, created_by, created_at) VALUES ('obj-1', 'Obj', 1, 'alice', ?)`, t0.UnixMicro())
	exec(`INSERT INTO key_results(id, objective_id, title, paused, created_by, created_at) VALUES ('kr-1', 'obj-1', 'KR', FALSE, 'alice', ?)`, t0.UnixMicro())
	exec(`INSERT INTO dossiers(id, kr_id, owner, rev, intent_rev, intent_goal, approach, acceptance_json, intent_sha256, weight, tags_json, repo_targets_json, state, waiting_on, attempts_json, rework_count, policy_pack_ver, created_by, created_by_kind, created_at, last_event_at)
		VALUES ('d-1', 'kr-1', 'alice', 1, 1, 'goal', '', '[]', ?, 'standard', '[]', '[]', 'running', 'none', '[]', 0, 'policy-v1', 'alice', 'human', ?, ?)`,
		hash, t0.UnixMicro(), t0.UnixMicro())
	exec(`INSERT INTO artifacts(sha256, type, schema_ver, cas_ref, size, retention_class, secret_scan)
		VALUES (?, 'commit', 1, ?, 1, 'evidence', 'clean')`, hash, "cas:sha256:"+hash)
	exec(`INSERT INTO runs(id, dossier_id, role, runtime, node_id, lease_epoch, router_state_ver, policy_pack_ver, intent_rev, reserved_cost, started_at, ended_at, outcome)
		VALUES
		('run-waited', 'd-1', 'worker', 'claude', 'alice', 1, 'r1', 'p1', 1, 0, ?, ?, 'succeeded'),
		('run-cancelled', 'd-1', 'worker', 'claude', '', 1, 'r1', 'p1', 1, 0, ?, ?, 'cancelled'),
		('run-twice', 'd-1', 'worker', 'claude', 'bob', 2, 'r1', 'p1', 1, 0, ?, ?, 'succeeded')`,
		t0.UnixMicro(), t0.Add(21*time.Minute).UnixMicro(),
		t0.UnixMicro(), t0.Add(15*time.Minute).UnixMicro(),
		t0.UnixMicro(), t0.Add(25*time.Minute).UnixMicro())
	tx, err = raw.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	writer := &ledgerTx{ledgerReader: ledgerReader{tx: ledgerSQL{Tx: tx, dialect: dialect}}}
	for _, lease := range []struct {
		eventID, runID, actorID domain.ID
		wait                    time.Duration
	}{
		{"ev-1", "run-waited", "alice", 20 * time.Minute},
		{"ev-2", "run-twice", "alice", 5 * time.Minute},
		{"ev-3", "run-twice", "bob", 12 * time.Minute},
	} {
		row := event(lease.eventID, domain.EventRunLeased, domain.EntityRun, lease.runID)
		row.Actor.ID, row.Actor.Kind = lease.actorID, "node"
		row.DossierID, row.At = new(domain.ID("d-1")), t0.Add(lease.wait)
		must(t, writer.AppendEvent(ctx, row))
	}
	must(t, tx.Commit())
	exec(`INSERT INTO probe_results(id, dossier_id, intent_rev, delivery_sha256, check_id, run_id, evidence_sha256, result, recorded_at)
		VALUES ('probe-old', 'd-1', 1, ?, 'suite', 'run-waited', ?, 'pass', ?)`,
		hash, hash, t0.Add(21*time.Minute).UnixMicro())

	// Upgrade the populated ledger.
	tx, err = raw.BeginTx(ctx, nil)
	must(t, err)
	_, err = applyMigrations(ctx, ledgerSQL{Tx: tx, dialect: dialect}, scripts, dir)
	must(t, err)
	must(t, tx.Commit())

	// Read back through ledgerReader.
	tx, err = raw.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	r := &ledgerReader{tx: ledgerSQL{Tx: tx, dialect: dialect}}
	runs, err := r.Runs(ctx, nil)
	must(t, err)
	byID := map[domain.ID]domain.Run{}
	for _, run := range runs {
		byID[run.ID] = run
	}

	waited := byID["run-waited"]
	equal(t, waited.QueuedAt, t0)
	if waited.LeasedAt == nil || !waited.LeasedAt.Equal(t0.Add(20*time.Minute)) {
		t.Fatalf("run-waited LeasedAt = %v, want %v", waited.LeasedAt, t0.Add(20*time.Minute))
	}
	equal(t, waited.WaitingTime(*waited.EndedAt), 20*time.Minute)
	work, ok := waited.WorkingTime(*waited.EndedAt)
	equal(t, ok, true)
	equal(t, work, time.Minute)

	cancelled := byID["run-cancelled"]
	equal(t, cancelled.QueuedAt, t0)
	if cancelled.LeasedAt != nil {
		t.Fatalf("run-cancelled LeasedAt = %v, want nil", cancelled.LeasedAt)
	}
	equal(t, cancelled.WaitingTime(*cancelled.EndedAt), 15*time.Minute)
	_, ok = cancelled.WorkingTime(*cancelled.EndedAt)
	equal(t, ok, false)

	twice := byID["run-twice"]
	if twice.LeasedAt == nil || !twice.LeasedAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("run-twice LeasedAt = %v, want first lease %v", twice.LeasedAt, t0.Add(5*time.Minute))
	}

	probes, err := r.AllProbeResults(ctx)
	must(t, err)
	equal(t, len(probes), 1)
	if probes[0].DurationMs != nil || probes[0].PackageDurations != nil {
		t.Fatalf("old probe row timings = (%v, %v), want (nil, nil)", probes[0].DurationMs, probes[0].PackageDurations)
	}
}

func TestTokenReportStageWorkingAndWaiting(t *testing.T) {
	testLedgerDialects(t, func(t *testing.T, open func() TeamDatabase) {
		db := open()
		ctx := t.Context()
		d := makeDossier("alice-stage-times")
		insertDossiers(t, db, d)
		t0 := testTime
		must(t, db.Update(ctx, func(tx Tx) error {
			waited := domain.Run{
				ID: "run-waited", DossierID: &d.ID, Role: domain.RunWorker, Runtime: "claude", Model: new("m1"),
				NodeID: "alice", LeaseEpoch: 1, IntentRev: 1,
				QueuedAt: t0, LeasedAt: new(t0.Add(20 * time.Minute)), EndedAt: new(t0.Add(21 * time.Minute)),
				Outcome: new(domain.RunSucceeded), Tokens: new(int64(100)),
			}
			must(t, tx.InsertRun(ctx, waited, event("ev-w", domain.EventRunQueued, domain.EntityRun, waited.ID)))
			cancelled := domain.Run{
				ID: "run-cancelled", DossierID: &d.ID, Role: domain.RunReviewer, Runtime: "claude", Model: new("m1"),
				LeaseEpoch: 1, IntentRev: 1,
				QueuedAt: t0, EndedAt: new(t0.Add(15 * time.Minute)),
				Outcome: new(domain.RunCancelled), Tokens: new(int64(10)),
			}
			return tx.InsertRun(ctx, cancelled, event("ev-c", domain.EventRunQueued, domain.EntityRun, cancelled.ID))
		}))
		report := readValue(t, db, func(r Reader) (domain.TokenReport, error) {
			return r.TokenReport(ctx, domain.TimeRange{From: t0, To: t0.Add(time.Hour)}, false)
		})
		byStage := map[string]domain.TokenGroup{}
		for _, g := range report.Stages {
			byStage[g.Name] = g
		}
		writing := byStage["first_writing"]
		equal(t, *writing.WorkingSeconds, 60.0)
		equal(t, *writing.WaitingSeconds, 1200.0)
		review := byStage["review"]
		if review.WorkingSeconds != nil {
			t.Fatalf("cancelled review stage WorkingSeconds = %v, want nil", *review.WorkingSeconds)
		}
		equal(t, *review.WaitingSeconds, 900.0)
	})
}
