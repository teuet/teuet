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

// ledgerSQL runs the ledger's queries. They are written once, for SQLite; the Postgres baseline
// defines the SQLite functions they use, so only the placeholders differ.
type ledgerSQL struct {
	*sql.Tx
	postgres bool
}

// bind numbers the placeholders for Postgres. A query uses '?' for nothing else.
func (tx ledgerSQL) bind(query string) string {
	if !tx.postgres {
		return query
	}
	parts := strings.Split(query, "?")
	var bound strings.Builder
	bound.WriteString(parts[0])
	for i, part := range parts[1:] {
		bound.WriteString("$" + strconv.Itoa(i+1) + part)
	}
	return bound.String()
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

func withMembers(table, columns string, relations ...memberTable) string {
	return "SELECT " + columnsWithMembers(table, columns, relations...) + " FROM " + table
}

func columnsWithMembers(table, columns string, relations ...memberTable) string {
	for _, relation := range relations {
		columns += ", (" + selectIDs(relation, table+".id") + ")"
	}
	return columns
}

// owner is a fixed column reference or a placeholder.
func selectIDs(r memberTable, owner string) string {
	return "SELECT json_group_array(" + r.member + " ORDER BY " + r.member + ") FROM " + r.table +
		" WHERE " + r.owner + " = " + owner + r.filter
}

func qualifyFields(table, fields string) string {
	columns := strings.Split(fields, ",")
	for i, column := range columns {
		columns[i] = table + "." + strings.TrimSpace(column)
	}
	return strings.Join(columns, ", ")
}

func constraintError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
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
