package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type dialect uint8

const (
	sqliteDialect dialect = iota
	postgresDialect
)

type ledgerSQL struct {
	*sql.Tx
	dialect
}

// Ledger queries use '?' only for parameters. Migration scripts bypass rebinding.
func (d dialect) bind(query string) string {
	if d == sqliteDialect || !strings.Contains(query, "?") {
		return query
	}
	var result strings.Builder
	result.Grow(len(query))
	for i := 1; ; i++ {
		before, rest, found := strings.Cut(query, "?")
		result.WriteString(before)
		if !found {
			return result.String()
		}
		result.WriteByte('$')
		result.WriteString(strconv.Itoa(i))
		query = rest
	}
}

func (tx ledgerSQL) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return tx.Tx.QueryContext(ctx, tx.bind(query), args...)
}

func (tx ledgerSQL) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return tx.Tx.QueryRowContext(ctx, tx.bind(query), args...)
}

func (tx ledgerSQL) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return tx.Tx.ExecContext(ctx, tx.bind(query), args...)
}

func (d dialect) scalarMax() string {
	if d == postgresDialect {
		return "greatest"
	}
	return "max"
}

func (d dialect) auditJoin() string {
	const join = " FROM outbox JOIN audit_events ON outbox.event_id = audit_events.event_id"
	if d == postgresDialect {
		return join + " AND event_at = at"
	}
	return join
}

func (d dialect) withMembers(table, columns string, relations ...memberTable) string {
	for _, relation := range relations {
		columns += ", (" + d.selectIDs(relation, table+".id") + ")"
	}
	return "SELECT " + columns + " FROM " + table
}

// owner is a fixed column reference or a placeholder.
func (d dialect) selectIDs(r memberTable, owner string) string {
	ordered := r.member + " ORDER BY " + r.member
	aggregate := "json_group_array(" + ordered + ")"
	if d == postgresDialect {
		aggregate = "COALESCE(json_agg(" + ordered + ` COLLATE "C")::text, '[]')`
	}
	return "SELECT " + aggregate + " FROM " + r.table + " WHERE " + r.owner + " = " + owner + r.filter
}

func qualifyFields(table, fields string) string {
	columns := strings.Split(fields, ",")
	for i, column := range columns {
		columns[i] = table + "." + strings.TrimSpace(column)
	}
	return strings.Join(columns, ", ")
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func constraintError(err error) error {
	if sqlState(err) == "23505" {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return fmt.Errorf("%w: %w", ErrConflict, err)
		}
	}
	return err
}
