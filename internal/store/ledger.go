package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"
)

type ledgerDB struct {
	db       *sql.DB
	dialect  dialect
	readOnly bool
	writer   chan struct{}

	lifetime context.Context
	cancel   context.CancelFunc
	outboxMu sync.Mutex
	wakeup   chan struct{}
	leaderMu sync.Mutex
	leader   *leaderLease
}

func newLedger(db *sql.DB, d dialect, readOnly bool) *ledgerDB {
	ctx, cancel := context.WithCancel(context.Background())
	s := &ledgerDB{
		db: db, dialect: d, readOnly: readOnly,
		lifetime: ctx, cancel: cancel, wakeup: make(chan struct{}),
	}
	if d == sqliteDialect {
		s.writer = make(chan struct{}, 1)
	}
	return s
}

func (s *ledgerDB) Close() error {
	s.cancel()
	s.leaderMu.Lock()
	leader := s.leader
	s.leaderMu.Unlock()
	if leader != nil {
		<-leader.Lost()
	}
	return s.db.Close()
}

func (s *ledgerDB) View(ctx context.Context, fn func(Reader) error) error {
	options := sql.TxOptions{ReadOnly: true}
	if s.dialect == postgresDialect {
		options.Isolation = sql.LevelRepeatableRead
	}
	return s.transact(ctx, &options, func(tx ledgerSQL) error {
		// Pin the snapshot before passing control to the caller.
		var version int
		if err := tx.QueryRowContext(ctx, "SELECT max(version) FROM schema_migrations").Scan(&version); err != nil {
			return fmt.Errorf("pin ledger snapshot: %w", err)
		}
		return fn(&ledgerReader{tx: tx})
	})
}

func (s *ledgerDB) Update(ctx context.Context, fn func(Tx) error) error {
	if s.readOnly {
		return ErrReadOnly
	}

	var options sql.TxOptions
	if s.dialect == postgresDialect {
		options.Isolation = sql.LevelSerializable
	}
	for attempt := 0; ; attempt++ {
		appended := false
		err := s.transact(ctx, &options, func(tx ledgerSQL) error {
			if s.dialect == postgresDialect {
				// Reserve the writer before taking the snapshot. Holding this
				// lock through commit also keeps sequence cursors in commit order.
				if _, err := tx.ExecContext(ctx, "LOCK TABLE outbox IN SHARE ROW EXCLUSIVE MODE"); err != nil {
					return fmt.Errorf("reserve ledger writer: %w", err)
				}
			}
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
		state := sqlState(err)
		if attempt == 5 || errors.Is(err, ErrConflict) || (state != "40001" && state != "40P01") {
			return err
		}
		delay := time.Duration((5<<attempt)+(attempt*7)%5) * time.Millisecond
		if err := waitDelay(ctx, delay); err != nil {
			return err
		}
	}
}

func (s *ledgerDB) heartbeat(ctx context.Context, fn func(ledgerSQL) error) error {
	if s.readOnly {
		return ErrReadOnly
	}
	var options sql.TxOptions
	if s.dialect == postgresDialect {
		options.Isolation = sql.LevelReadCommitted
	}
	return s.transact(ctx, &options, fn)
}

func (s *ledgerDB) transact(ctx context.Context, options *sql.TxOptions, fn func(ledgerSQL) error) error {
	if s.writer != nil && !options.ReadOnly {
		// Queue local writers in Go so a new sweep cannot repeatedly take the
		// WAL writer lock while another request is sleeping in SQLite's busy wait.
		select {
		case s.writer <- struct{}{}:
			defer func() { <-s.writer }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// SQLite's DSN configures BEGIN IMMEDIATE for writes.
	tx, err := s.db.BeginTx(ctx, options)
	if err != nil {
		return fmt.Errorf("begin ledger transaction: %w", err)
	}
	defer tx.Rollback()
	if err := fn(ledgerSQL{Tx: tx, dialect: s.dialect}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		if !options.ReadOnly {
			err = fmt.Errorf("commit ledger update: %w", constraintError(err))
		}
		return err
	}
	return nil
}

func waitDelay(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
