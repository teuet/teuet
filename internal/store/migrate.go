package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
)

type migrationFile struct {
	version int64
	name    string
}

func parseMigrationVersion(name string) (int64, bool) {
	prefix, _, found := strings.Cut(name, "_")
	if !found || (len(prefix) != 4 && len(prefix) != 12) {
		return 0, false
	}
	for i := 0; i < len(prefix); i++ {
		if prefix[i] < '0' || prefix[i] > '9' {
			return 0, false
		}
	}
	version, err := strconv.ParseInt(prefix, 10, 64)
	return version, err == nil && version > 0
}

func parseMigrationFiles(dir string, files []fs.DirEntry) ([]migrationFile, map[int64]string, error) {
	parsed := make([]migrationFile, 0, len(files))
	seen := make(map[int64]string, len(files))
	for _, file := range files {
		version, ok := parseMigrationVersion(file.Name())
		if !ok {
			return nil, nil, fmt.Errorf("invalid ledger migration name %q", file.Name())
		}
		if other, dup := seen[version]; dup {
			return nil, nil, fmt.Errorf("migration runner: %s has two migrations at version %d: %s and %s", dir, version, other, file.Name())
		}
		seen[version] = file.Name()
		parsed = append(parsed, migrationFile{version: version, name: file.Name()})
	}
	return parsed, seen, nil
}

func readRecordedMigrations(ctx context.Context, tx ledgerSQL, files []migrationFile, known map[int64]string) (map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recorded := make(map[int64]bool)
	for rows.Next() {
		var version int64
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		if version == unfinishedMove {
			return nil, errUnfinishedMove
		}
		if _, ok := known[version]; !ok {
			if version < files[0].version {
				return nil, errors.New("this ledger was made by an older version of teuet: create a new database")
			}
			return nil, fmt.Errorf("ledger has migration version %d that this binary does not know: the ledger is newer than this binary", version)
		}
		recorded[version] = true
	}
	return recorded, rows.Err()
}

func migrateSQLite(ctx context.Context, db *sql.DB, report func(from, to int, copyPath string)) error {
	return migrateSQLiteFrom(ctx, db, migrations, "migrations", report)
}

func migrateSQLiteFrom(ctx context.Context, db *sql.DB, scripts fs.FS, dir string, report func(from, to int, copyPath string)) (err error) {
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
	if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY CHECK (version > 0)) STRICT"); err != nil {
		return err
	}
	files, recorded, err := readMigrations(ctx, ledgerSQL{Tx: tx}, scripts, dir)
	if err != nil {
		return err
	}
	var copyPath string
	if len(recorded) > 0 && len(recorded) < len(files) {
		copyPath, err = keepBeforeUpgrade(ctx, tx, len(recorded))
		if err != nil {
			return err
		}
	}
	changed, err := applyMigrations(ctx, ledgerSQL{Tx: tx}, scripts, dir)
	if err != nil {
		return err
	}
	if changed {
		if err := checkSQLiteForeignKeys(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if copyPath != "" && report != nil {
		report(len(recorded), len(files), copyPath)
	}
	return nil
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

func readMigrations(ctx context.Context, tx ledgerSQL, scripts fs.FS, dir string) ([]migrationFile, map[int64]bool, error) {
	files, err := fs.ReadDir(scripts, dir)
	if err != nil {
		return nil, nil, err
	}
	parsed, known, err := parseMigrationFiles(dir, files)
	if err != nil {
		return nil, nil, err
	}
	recorded, err := readRecordedMigrations(ctx, tx, parsed, known)
	return parsed, recorded, err
}

func applyMigrations(ctx context.Context, tx ledgerSQL, scripts fs.FS, dir string) (bool, error) {
	parsed, recorded, err := readMigrations(ctx, tx, scripts, dir)
	if err != nil {
		return false, err
	}
	changed := false
	for _, file := range parsed {
		if recorded[file.version] {
			continue
		}
		script, err := fs.ReadFile(scripts, dir+"/"+file.name)
		if err != nil {
			return false, err
		}
		if _, err := tx.Tx.ExecContext(ctx, string(script)); err != nil {
			return false, fmt.Errorf("apply %s: %w", file.name, err)
		}
		if file.version == 202612260109 {
			if err := backfillRecallTerms(ctx, tx); err != nil {
				return false, fmt.Errorf("backfill %s: %w", file.name, err)
			}
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version) VALUES (?)", file.version); err != nil {
			return false, fmt.Errorf("record %s: %w", file.name, err)
		}
		changed = true
	}
	return changed, nil
}
