package store

import (
	"errors"
	"fmt"
	"strings"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func withMembers(table, columns string, relations ...memberTable) string {
	for _, relation := range relations {
		columns += ", (" + selectIDs(relation, table+".id") + ")"
	}
	return "SELECT " + columns + " FROM " + table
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
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return fmt.Errorf("%w: %w", ErrConflict, err)
		}
	}
	return err
}
