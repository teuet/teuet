package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"
)

type ledgerDB struct {
	db       *sql.DB
	readOnly bool
	writer   chan struct{}

	lifetime context.Context
	cancel   context.CancelFunc
	outboxMu sync.Mutex
	wakeup   chan struct{}
}

func newLedger(db *sql.DB, readOnly bool) *ledgerDB {
	ctx, cancel := context.WithCancel(context.Background())
	return &ledgerDB{
		db: db, readOnly: readOnly, writer: make(chan struct{}, 1),
		lifetime: ctx, cancel: cancel, wakeup: make(chan struct{}),
	}
}

func (s *ledgerDB) Close() error {
	s.cancel()
	return s.db.Close()
}

func (s *ledgerDB) View(ctx context.Context, fn func(Reader) error) error {
	return s.transact(ctx, true, func(tx *sql.Tx) error {
		// Pin the snapshot before passing control to the caller.
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&count); err != nil {
			return fmt.Errorf("pin ledger snapshot: %w", err)
		}
		return fn(&ledgerReader{tx: tx})
	})
}

func (s *ledgerDB) Update(ctx context.Context, fn func(Tx) error) error {
	appended := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		writer := &ledgerTx{ledgerReader: ledgerReader{tx: tx}}
		if err := fn(writer); err != nil {
			return err
		}
		appended = writer.appended
		return writer.failed
	})
	if err == nil && appended {
		s.signalOutbox()
	}
	return err
}

func (s *ledgerDB) write(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.readOnly {
		return ErrReadOnly
	}
	// Queue local writers in Go so a new sweep cannot repeatedly take the
	// WAL writer lock while another request is sleeping in SQLite's busy wait.
	select {
	case s.writer <- struct{}{}:
		defer func() { <-s.writer }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.transact(ctx, false, fn)
}

func (s *ledgerDB) transact(ctx context.Context, readOnly bool, fn func(*sql.Tx) error) error {
	// SQLite's DSN configures BEGIN IMMEDIATE for writes.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return fmt.Errorf("begin ledger transaction: %w", err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		if !readOnly {
			err = fmt.Errorf("commit ledger update: %w", constraintError(err))
		}
		return err
	}
	return nil
}

func (s *ledgerDB) signalOutbox() {
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	close(s.wakeup)
	s.wakeup = make(chan struct{})
}

func (s *ledgerDB) Wait(ctx context.Context, afterCursor int64) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.lifetime, cancel)
	defer stop()
	// Polling also covers commits from another handle of the ledger.
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	for {
		// Subscribe before checking the durable cursor to close the read/wait race.
		s.outboxMu.Lock()
		wakeup := s.wakeup
		s.outboxMu.Unlock()
		var ready bool
		if err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM outbox WHERE cursor > ?)", afterCursor).Scan(&ready); err != nil {
			return err
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wakeup:
		case <-poll.C:
		}
	}
}
