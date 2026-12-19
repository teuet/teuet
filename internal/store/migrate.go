package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

// rejectDuplicateMigrationVersions refuses to start the migration runner when two
// embedded migration files under dir share the same numeric version, naming both files
// so the collision is obvious instead of surfacing as the generic "invalid ledger
// migration name" the main application loop below would otherwise report for whichever
// file happens to land out of its expected sequence position.
func rejectDuplicateMigrationVersions(dir string, files []fs.DirEntry) error {
	seen := make(map[int]string, len(files))
	for _, file := range files {
		prefix, _, found := strings.Cut(file.Name(), "_")
		if !found || len(prefix) != 4 {
			continue
		}
		version, err := strconv.Atoi(prefix)
		if err != nil {
			continue
		}
		if other, ok := seen[version]; ok {
			return fmt.Errorf("migration runner: %s has two migrations at version %d: %s and %s", dir, version, other, file.Name())
		}
		seen[version] = file.Name()
	}
	return nil
}

func migrateSQLite(ctx context.Context, db *sql.DB) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer func() {
		_, fkErr := conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
		err = errors.Join(err, fkErr, conn.Close())
	}()

	// Table rebuilds require foreign_keys OFF outside the transaction.
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("suspend foreign keys for migration: %w", err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reserve migration writer: %w", err)
	}
	defer tx.Rollback()
	changed, err := applyMigrations(ctx, ledgerSQL{Tx: tx}, migrations, "migrations")
	if err != nil {
		return err
	}
	if changed {
		if err := checkSQLiteForeignKeys(ctx, tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func checkSQLiteForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("verify migrated foreign keys: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		_ = rows.Scan(&table, &rowid, &parent, &fkid)
		return fmt.Errorf("migration foreign key check failed on %s -> %s", table, parent)
	}
	return rows.Err()
}

// legacyBaselineVersions names, per migration directory, the last version number a ledger
// could reach before its incremental migrations were squashed into a single 0001_baseline.sql.
// A ledger exactly at that version has the same schema the baseline produces, so applyMigrations
// below recognizes it as already at baseline instead of refusing its now-unsupported history
// length (SPEC §11.7). Removable once no ledger predates the squash.
var legacyBaselineVersions = map[string]int{
	"migrations":   35,
	"pgmigrations": 29,
}

func applyMigrations(ctx context.Context, tx ledgerSQL, scripts embed.FS, dir string) (bool, error) {
	files, err := scripts.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if err := rejectDuplicateMigrationVersions(dir, files); err != nil {
		return false, err
	}
	ddl := "CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0))"
	if tx.dialect == sqliteDialect {
		ddl += " STRICT"
	}
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return false, err
	}

	var current, count, first int
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(version), 0), count(*), coalesce(min(version), 1) FROM schema_migrations").
		Scan(&current, &count, &first); err != nil {
		return false, err
	}
	if legacy, ok := legacyBaselineVersions[dir]; ok && first == 1 && current == legacy && count == legacy {
		if _, err := tx.ExecContext(ctx, "DELETE FROM schema_migrations"); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (1)"); err != nil {
			return false, err
		}
		current, count = 1, 1
	}
	if first != 1 || current != count || current > len(files) {
		return false, fmt.Errorf("unsupported ledger migration history at version %d", current)
	}
	for i, file := range files {
		prefix, _, found := strings.Cut(file.Name(), "_")
		version, err := strconv.Atoi(prefix)
		if !found || len(prefix) != 4 || err != nil || version != i+1 {
			return false, fmt.Errorf("invalid ledger migration name %q", file.Name())
		}
		if version <= current {
			continue
		}
		script, err := scripts.ReadFile(dir + "/" + file.Name())
		if err != nil {
			return false, err
		}
		if _, err := tx.Tx.ExecContext(ctx, string(script)); err != nil {
			return false, fmt.Errorf("apply %s: %w", file.Name(), err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", version); err != nil {
			return false, fmt.Errorf("record %s: %w", file.Name(), err)
		}
	}
	return current < len(files), nil
}
