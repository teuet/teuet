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
	postgres bool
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
	return s.transact(ctx, true, func(tx ledgerSQL) error {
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
	err := s.write(ctx, func(tx ledgerSQL) error {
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

func (s *ledgerDB) write(ctx context.Context, fn func(ledgerSQL) error) error {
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
	return s.transact(ctx, false, func(tx ledgerSQL) error {
		if s.postgres {
			// SQLite holds its writer lock from BEGIN on. This lock does the same for every server on the
			// database, so a write never meets another one and cursors follow the commit order.
			if _, err := tx.ExecContext(ctx, "LOCK TABLE outbox IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return fmt.Errorf("reserve ledger writer: %w", err)
			}
		}
		return fn(tx)
	})
}

func (s *ledgerDB) transact(ctx context.Context, readOnly bool, fn func(ledgerSQL) error) error {
	// SQLite's DSN configures BEGIN IMMEDIATE for writes, and its reads are snapshots.
	options := &sql.TxOptions{ReadOnly: readOnly}
	if s.postgres {
		options.Isolation = sql.LevelReadCommitted
		if readOnly {
			options.Isolation = sql.LevelRepeatableRead
		}
	}
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return fmt.Errorf("begin ledger transaction: %w", err)
	}
	defer tx.Rollback()
	if err := fn(ledgerSQL{Tx: tx, postgres: s.postgres}); err != nil {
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
	// Polling also covers commits from another handle of the ledger and a lost Postgres listener.
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	query := ledgerSQL{postgres: s.postgres}.bind("SELECT EXISTS (SELECT 1 FROM outbox WHERE cursor > ?)")
	for {
		// Subscribe before checking the durable cursor to close the read/wait race.
		s.outboxMu.Lock()
		wakeup := s.wakeup
		s.outboxMu.Unlock()
		var ready bool
		if err := s.db.QueryRowContext(ctx, query, afterCursor).Scan(&ready); err != nil {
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
