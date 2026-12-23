package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

//go:embed pgmigrations/*.sql
var pgMigrations embed.FS

type pgDB struct {
	*ledgerDB
	connConfig *pgx.ConnConfig
	lockKey    int64
	channel    string
	listening  chan struct{}
}

var _ TeamDatabase = (*pgDB)(nil)
var _ TeamDatabase = (*sqliteDB)(nil)

// OpenPostgres opens a team-mode Postgres ledger (or read-only replica when cfg.ReadOnly is true),
// applies embedded pgmigrations in order (when writable), and returns a TeamDatabase supporting
// advisory-lock leader election and LISTEN/NOTIFY outbox streaming (SPEC §11.1–§11.2).
func OpenPostgres(ctx context.Context, cfg PostgresConfig) (TeamDatabase, error) {
	if cfg.DSN == "" {
		return nil, errors.New("Postgres ledger DSN is empty")
	}
	connConfig, err := pgx.ParseConfig(cfg.DSN)
	if err != nil {
		return nil, errors.New("invalid Postgres ledger DSN")
	}
	if cfg.LeaderLockKey == 0 {
		cfg.LeaderLockKey = DefaultLeaderLockKey
	}
	if cfg.NotifyChannel == "" {
		cfg.NotifyChannel = DefaultNotifyChannel
	}

	db := stdlib.OpenDB(*connConfig)
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	s := &pgDB{
		ledgerDB:   newLedger(db, postgresDialect, cfg.ReadOnly),
		connConfig: connConfig, lockKey: cfg.LeaderLockKey, channel: cfg.NotifyChannel,
	}
	if err := db.PingContext(ctx); err != nil {
		s.Close()
		return nil, fmt.Errorf("connect Postgres ledger: %w", err)
	}
	if !cfg.ReadOnly {
		if err := s.migrate(ctx, pgMigrations, "pgmigrations"); err != nil {
			s.Close()
			return nil, fmt.Errorf("migrate Postgres ledger: %w", err)
		}
	}

	s.listening = make(chan struct{})
	go s.listen()
	return s, nil
}

func (s *pgDB) migrate(ctx context.Context, scripts fs.FS, dir string) error {
	return s.transact(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(tx ledgerSQL) error {
		// Database-wide while booting, so even a brand-new ledger schema is safe to initialize.
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(1952806245, 1)"); err != nil {
			return err
		}
		_, err := applyMigrations(ctx, tx, scripts, dir)
		return err
	})
}

func (s *pgDB) Close() error {
	err := s.ledgerDB.Close()
	if s.listening != nil {
		<-s.listening
	}
	return err
}

// EnsureAuditPartitions creates monthly audit_events_YYYY_MM range partitions covering [from, to]
// on a Postgres ledger (SPEC §11.1). It is a no-op on SQLite.
func EnsureAuditPartitions(ctx context.Context, db Database, from, to time.Time) error {
	s, ok := db.(*pgDB)
	if !ok {
		return nil
	}
	if s.readOnly {
		return ErrReadOnly
	}
	if to.Before(from) {
		return errors.New("audit partition range ends before it starts")
	}

	from, to = from.UTC(), to.UTC()
	first := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(to.Year(), to.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	return s.transact(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(tx ledgerSQL) error {
		if _, err := tx.ExecContext(ctx, "LOCK TABLE outbox IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		return ensureAuditMonths(ctx, tx, first, end)
	})
}

func ensureAuditMonths(ctx context.Context, tx ledgerSQL, first, end time.Time) error {
	var redistribute bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM audit_events_default WHERE at >= ? AND at < ?)",
		first.UnixMicro(), end.UnixMicro()).Scan(&redistribute); err != nil {
		return err
	}

	// Postgres ties deferred checks to the old leaf partition. Suspend that FK
	// and the delete guard only within this DDL transaction and validate the FK
	// again after moving the history. Existing outbox rows and cursors stay put.
	if redistribute {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE outbox DROP CONSTRAINT outbox_audit_fk"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "ALTER TABLE audit_events_default DISABLE TRIGGER audit_events_no_delete"); err != nil {
			return err
		}
	}
	for month := first; month.Before(end); month = month.AddDate(0, 1, 0) {
		if err := ensureAuditMonth(ctx, tx, month, redistribute); err != nil {
			return fmt.Errorf("create audit partition for %s: %w", month.Format("2006-01"), err)
		}
	}
	if redistribute {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE audit_events_default ENABLE TRIGGER audit_events_no_delete"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `ALTER TABLE outbox ADD CONSTRAINT outbox_audit_fk
			FOREIGN KEY (event_id, event_at) REFERENCES audit_events(event_id, at)
			DEFERRABLE INITIALLY DEFERRED`)
		return err
	}
	return nil
}

func ensureAuditMonth(ctx context.Context, tx ledgerSQL, month time.Time, redistribute bool) error {
	name := "audit_events_" + month.Format("2006_01")
	var attached bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_inherits JOIN pg_class ON oid = inhrelid
		WHERE inhparent = 'audit_events'::regclass AND relname = ?)`, name).Scan(&attached)
	if err != nil || attached {
		return err
	}

	partition := pgx.Identifier{name}.Sanitize()
	lower, upper := month.UnixMicro(), month.AddDate(0, 1, 0).UnixMicro()
	bounds := fmt.Sprintf(" FOR VALUES FROM (%d) TO (%d)", lower, upper)
	if !redistribute {
		_, err := tx.ExecContext(ctx, "CREATE TABLE "+partition+" PARTITION OF audit_events"+bounds)
		return err
	}

	if _, err := tx.ExecContext(ctx, "CREATE TABLE "+partition+" (LIKE audit_events INCLUDING CONSTRAINTS)"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "WITH moved AS (DELETE FROM audit_events_default"+
		" WHERE at >= ? AND at < ? RETURNING "+auditColumns+") INSERT INTO "+partition+
		" ("+auditColumns+") SELECT "+auditColumns+" FROM moved", lower, upper); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "ALTER TABLE audit_events ATTACH PARTITION "+partition+bounds)
	return err
}
