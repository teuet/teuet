package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

//go:embed pgmigrations/*.sql
var pgMigrations embed.FS

// Advisory locks of teuet: one per database while it migrates, one per ledger for its leader.
const (
	pgLockClass           = "1952806245" // "teue"
	lockPostgresMigration = "SELECT pg_advisory_xact_lock(" + pgLockClass + ", 1)"
)

// pgDB is the primary of a Postgres ledger, which several servers can share.
type pgDB struct {
	*ledgerDB
	conn     *pgx.ConnConfig
	sessions sync.WaitGroup
}

var _ Elector = (*pgDB)(nil)

// OpenPostgres opens a Postgres ledger and applies its embedded migrations before returning (SPEC §11.1).
func OpenPostgres(ctx context.Context, dsn string) (Database, error) {
	ledger, conn, err := connectPostgres(ctx, dsn, false)
	if err != nil {
		return nil, err
	}
	if err := ledger.transact(ctx, false, func(tx ledgerSQL) error {
		return migratePostgres(ctx, tx, pgMigrations, "pgmigrations")
	}); err != nil {
		ledger.Close()
		return nil, fmt.Errorf("migrate Postgres ledger: %w", err)
	}
	s := &pgDB{ledgerDB: ledger, conn: conn}
	s.sessions.Go(s.listen)
	return s, nil
}

// OpenPostgresReadOnly opens a Postgres ledger or a replica of it for reads alone; no migration runs.
func OpenPostgresReadOnly(ctx context.Context, dsn string) (Database, error) {
	ledger, _, err := connectPostgres(ctx, dsn, true)
	if err != nil {
		return nil, err
	}
	return ledger, nil
}

func connectPostgres(ctx context.Context, dsn string, readOnly bool) (*ledgerDB, *pgx.ConnConfig, error) {
	conn, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, nil, errors.New("invalid Postgres ledger DSN") // the cause may quote the password
	}
	ledger := newLedger(stdlib.OpenDB(*conn), readOnly)
	ledger.postgres = true
	if err := ledger.db.PingContext(ctx); err != nil {
		ledger.Close()
		return nil, nil, fmt.Errorf("connect Postgres ledger: %w", err)
	}
	return ledger, conn, nil
}

func migratePostgres(ctx context.Context, tx ledgerSQL, scripts fs.FS, dir string) error {
	// Two servers can start on the same new database at once.
	if _, err := tx.ExecContext(ctx, lockPostgresMigration); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (version BIGINT PRIMARY KEY CHECK (version > 0))"); err != nil {
		return err
	}
	_, err := applyMigrations(ctx, tx, scripts, dir)
	return err
}

func (s *pgDB) Close() error {
	s.cancel()
	s.sessions.Wait()
	return s.ledgerDB.Close()
}

// listen wakes the outbox stream for commits of every server on this database. Wait polls as well,
// so a lost session only delays it.
func (s *pgDB) listen() {
	for s.lifetime.Err() == nil {
		if conn, err := pgx.ConnectConfig(s.lifetime, s.conn); err == nil {
			_, err = conn.Exec(s.lifetime, "LISTEN teuet_outbox")
			for err == nil {
				s.signalOutbox()
				_, err = conn.WaitForNotification(s.lifetime)
			}
			closeSession(conn)
		}
		select {
		case <-s.lifetime.Done():
		case <-time.After(time.Second):
		}
	}
}

type pgLease struct {
	cancel context.CancelFunc
	lost   chan struct{}
}

func (l *pgLease) Lost() <-chan struct{} { return l.lost }

func (l *pgLease) Release() {
	l.cancel()
	<-l.lost
}

// TryAcquire holds the lock on a session of its own: when the server dies, Postgres ends the session
// and another server can lead.
func (s *pgDB) TryAcquire(ctx context.Context) (LeaderLease, error) {
	conn, err := pgx.ConnectConfig(ctx, s.conn)
	if err != nil {
		return nil, fmt.Errorf("connect leader session: %w", err)
	}
	var acquired bool
	err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock("+pgLockClass+", 'outbox'::regclass::oid::int)").Scan(&acquired)
	if err != nil || !acquired {
		closeSession(conn)
		return nil, err
	}
	term, cancel := context.WithCancel(s.lifetime)
	lease := &pgLease{cancel: cancel, lost: make(chan struct{})}
	s.sessions.Go(func() {
		defer close(lease.lost)
		defer cancel()
		defer closeSession(conn)
		for alive(term, conn) {
			select {
			case <-term.Done():
			case <-time.After(time.Second):
			}
		}
	})
	return lease, nil
}

func alive(ctx context.Context, conn *pgx.Conn) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return conn.Ping(ctx) == nil
}

func closeSession(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = conn.Close(ctx)
}
