package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestSQLiteLiveTeamDatabase(t *testing.T) {
	ctx := t.Context()
	db := openTestLedger(t, ":memory:")
	lease, ok, err := db.TryAcquire(ctx)
	must(t, err)
	equal(t, ok, true)
	_, ok, err = db.TryAcquire(ctx)
	must(t, err)
	equal(t, ok, false)
	must(t, lease.Release(ctx))
	waitTestResult(t, lease.Lost())

	lease, ok, err = db.TryAcquire(ctx)
	must(t, err)
	equal(t, ok, true)
	outboxCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	waited := make(chan error, 1)
	go func() { waited <- db.Wait(outboxCtx, 0) }()
	e := event("local-wake", "test.wake", domain.EntityDossier, "example")
	must(t, db.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, e) }))
	must(t, waitTestResult(t, waited))
	must(t, db.Wait(outboxCtx, 0))
	waitForMissingCursor(t, db, readEvents(t, db)[0].Cursor)
	must(t, db.Close())
	waitTestResult(t, lease.Lost())
}

func TestPostgresLiveTeamDatabase(t *testing.T) {
	ctx := t.Context()
	cfg := testPostgresConfig(t)
	writer := openTestPostgres(t, cfg)
	dsn, err := url.Parse(cfg.DSN)
	must(t, err)
	params := dsn.Query()
	params.Set("application_name", params.Get("application_name")+"_watch")
	dsn.RawQuery = params.Encode()
	cfg.DSN = dsn.String()
	watcher := openTestPostgres(t, cfg)

	lease, ok, err := writer.TryAcquire(ctx)
	must(t, err)
	equal(t, ok, true)
	_, ok, err = watcher.TryAcquire(ctx)
	must(t, err)
	equal(t, ok, false)

	app := watcher.connConfig.RuntimeParams["application_name"]
	listenerPID := waitForBackend(t, writer.db, `SELECT pid FROM pg_stat_activity
		WHERE application_name = $1 AND query LIKE 'LISTEN %'`, app)
	aborted := event("aborted", "test.wake", domain.EntityDossier, "example")
	refused := errors.New("abort the update")
	err = writer.Update(ctx, func(tx Tx) error {
		if err := tx.AppendEvent(ctx, aborted); err != nil {
			return err
		}
		return refused
	})
	equal(t, err, refused)
	waitForMissingCursor(t, watcher, 0)

	commitAndWait := func(id domain.ID, after int64) int64 {
		t.Helper()
		// The wait is shorter than the safety poll, so a waiting consumer
		// must be woken by the listener or find a durable row on its first read.
		bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		waited := make(chan error, 1)
		go func() { waited <- watcher.Wait(bounded, after) }()
		e := event(id, "test.wake", domain.EntityDossier, "example")
		must(t, writer.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, e) }))
		must(t, waitTestResult(t, waited))
		events := readValue(t, watcher, func(r Reader) ([]domain.OutboxRow, error) { return r.Outbox(ctx, after, 5) })
		equal(t, len(events), 1)
		equal(t, events[0].Event, e)
		return events[0].Cursor
	}

	cursor := commitAndWait("first", 0)
	terminateBackend(t, writer.db, listenerPID)
	newPID := waitForBackend(t, writer.db, `SELECT pid FROM pg_stat_activity
		WHERE application_name = $1 AND query LIKE 'LISTEN %' AND pid <> $2`, app, listenerPID)
	if newPID == listenerPID {
		t.Fatal("listener session was not replaced")
	}
	commitAndWait("second", cursor)

	leaderPID := waitForBackend(t, writer.db, `SELECT pid FROM pg_locks JOIN pg_stat_activity USING (pid)
		WHERE locktype = 'advisory' AND granted AND application_name = $1`, writer.connConfig.RuntimeParams["application_name"])
	terminateBackend(t, writer.db, leaderPID)
	waitTestResult(t, lease.Lost())
	standby, ok, err := watcher.TryAcquire(ctx)
	must(t, err)
	equal(t, ok, true)
	must(t, watcher.Close())
	waitTestResult(t, standby.Lost())
}

func waitForMissingCursor(t *testing.T, db TeamDatabase, after int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := db.Wait(ctx, after); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait beyond available cursor returned %v", err)
	}
}

func waitTestResult[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ledger operation")
		var zero T
		return zero
	}
}

func waitForBackend(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		var pid int
		err := db.QueryRowContext(ctx, query, args...).Scan(&pid)
		if !errors.Is(err, sql.ErrNoRows) {
			must(t, err)
			return pid
		}
		must(t, waitDelay(ctx, 10*time.Millisecond))
	}
}

func terminateBackend(t *testing.T, db *sql.DB, pid int) {
	t.Helper()
	var terminated bool
	must(t, db.QueryRowContext(t.Context(), "SELECT pg_terminate_backend($1)", pid).Scan(&terminated))
	equal(t, terminated, true)
}
