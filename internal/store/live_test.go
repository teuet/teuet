package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestWaitForOutbox(t *testing.T) { onBothStores(t, testWaitForOutbox) }

func testWaitForOutbox(t *testing.T, open func() *ledgerDB) {
	ctx := t.Context()
	db, other := open(), open()
	wake := func(id domain.ID) domain.AuditRow { return event(id, "test.wake", domain.EntityDossier, "example") }
	waitForMissingCursor := func(after int64) {
		t.Helper()
		missing, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if err := db.Wait(missing, after); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("wait beyond available cursor returned %v", err)
		}
	}

	refused := errors.New("abort the update")
	equal(t, db.Update(ctx, func(tx Tx) error {
		must(t, tx.AppendEvent(ctx, wake("aborted")))
		return refused
	}), refused)
	waitForMissingCursor(0)

	waited := make(chan error, 1)
	go func() { waited <- db.Wait(ctx, 0) }()
	must(t, db.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, wake("first")) }))
	must(t, waitWithin(t, waited, 3*time.Second)) // shorter than the safety poll
	first := readEvents(t, db)
	equal(t, len(first), 1)
	equal(t, first[0].Event, wake("first"))
	waitForMissingCursor(first[0].Cursor)

	// A commit through another handle is there for the next wait.
	must(t, other.Update(ctx, func(tx Tx) error { return tx.AppendEvent(ctx, wake("second")) }))
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second) // shorter than the safety poll
	defer cancel()
	must(t, db.Wait(waitCtx, first[0].Cursor))
	last := readEvents(t, db)[1].Cursor

	go func() { waited <- db.Wait(ctx, last) }()
	must(t, db.Close())
	if err := waitWithin(t, waited, 3*time.Second); err == nil || ctx.Err() != nil {
		t.Fatalf("closing the ledger ended the wait with %v, context %v", err, ctx.Err())
	}
}

func waitTestResult[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	return waitWithin(t, result, 5*time.Second)
}

func waitWithin[T any](t *testing.T, result <-chan T, limit time.Duration) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(limit):
		t.Fatal("timed out waiting for ledger operation")
		var zero T
		return zero
	}
}
