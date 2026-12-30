package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
)

//go:embed migrations/*.sql
var migrations embed.FS

// sqliteURIPath keeps a Windows drive letter in the path component of a file URI.
func sqliteURIPath(absolute string) string {
	path := filepath.ToSlash(absolute)
	if volume := filepath.VolumeName(absolute); len(volume) == 2 && volume[1] == ':' {
		return "/" + path
	}
	return path
}

// OpenSQLite opens a local ledger and applies embedded migrations before returning (SPEC §11.1).
func OpenSQLite(ctx context.Context, path string) (Database, error) {
	return OpenSQLiteWithUpgradeReport(ctx, path, nil)
}

// OpenSQLiteWithUpgradeReport calls report after committing an upgrade of an existing ledger.
func OpenSQLiteWithUpgradeReport(ctx context.Context, path string, report func(from, to int, copyPath string)) (Database, error) {
	inMemory := path == ":memory:"
	if path == "" {
		return nil, errors.New("ledger path is empty")
	}

	dsn := url.URL{Scheme: "file"}
	if inMemory {
		dsn.Opaque = ":memory:"
	} else {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolve ledger path: %w", err)
		}
		dsn.Path = sqliteURIPath(absolute)
		if err := createSQLite(absolute); err != nil {
			return nil, fmt.Errorf("create ledger: %w", err)
		}
	}
	// In WAL mode, synchronous NORMAL syncs at checkpoints rather than on every
	// commit. A process crash loses nothing; a power loss or OS crash can roll
	// back only the latest commits and never corrupts the ledger.
	dsn.RawQuery = url.Values{
		"_foreign_keys": {"on"},
		"_busy_timeout": {"5000"},
		"_pragma":       {"recursive_triggers(1)", "synchronous(NORMAL)"},
		"_txlock":       {"immediate"},
	}.Encode()

	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open ledger: %w", err)
	}
	if inMemory {
		// A private in-memory database lives on one connection.
		db.SetMaxOpenConns(1)
		if err := loadNewSQLite(ctx, db); err != nil {
			db.Close()
			return nil, fmt.Errorf("create ledger: %w", err)
		}
	} else {
		var journal string
		err = db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&journal)
		if err == nil && journal != "wal" {
			err = fmt.Errorf("SQLite returned journal mode %q", journal)
		}
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("enable ledger WAL: %w", err)
		}
	}

	if err := migrateSQLite(ctx, db, report); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate ledger: %w", err)
	}
	return newLedger(db, false), nil
}

// OpenSQLiteReadOnly reads an existing ledger, including any committed WAL frames, without migrating it.
func OpenSQLiteReadOnly(ctx context.Context, path string) (Database, error) {
	return openSQLiteReadOnly(ctx, path, false)
}

// OpenSQLiteSnapshot reads a self-contained copy published by atomic rename.
// Immutable mode avoids sharing WAL files across generations. Keep one connection
// so a concurrent read cannot reopen the path after it points to the next copy.
func OpenSQLiteSnapshot(ctx context.Context, path string) (Database, error) {
	return openSQLiteReadOnly(ctx, path, true)
}

func openSQLiteReadOnly(ctx context.Context, path string, immutable bool) (Database, error) {
	if path == "" || path == ":memory:" {
		return nil, errors.New("read-only ledger path must be a file")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve ledger path: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: sqliteURIPath(absolute)}
	dsn.RawQuery = url.Values{
		"mode":          {"ro"},
		"immutable":     {strconv.FormatBool(immutable)},
		"_busy_timeout": {"5000"},
		"_pragma":       {"query_only(1)"},
	}.Encode()

	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open read-only ledger: %w", err)
	}
	if immutable {
		db.SetMaxOpenConns(1)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open read-only ledger: %w", err)
	}
	return newLedger(db, true), nil
}

// SQLiteSchemaVersion reports a standalone SQLite ledger file's applied migration count. It opens
// its own short-lived strictly read-only connection with no migration side effects, so it is safe
// to call against a `VACUUM INTO` snapshot a `teuet ledger backup`/`verify` manifest describes.
func SQLiteSchemaVersion(ctx context.Context, path string) (int, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return 0, fmt.Errorf("resolve ledger path: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: sqliteURIPath(absolute), RawQuery: url.Values{"mode": {"ro"}}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return 0, fmt.Errorf("open ledger snapshot: %w", err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&count); err != nil {
		return 0, fmt.Errorf("read ledger snapshot schema version: %w", err)
	}
	return count, nil
}

// SQLiteIntegrityCheck runs SQLite's own `PRAGMA integrity_check` against a standalone ledger
// file and returns the first reported problem, or "" when the file is structurally sound. It
// opens its own short-lived strictly read-only connection, like SQLiteSchemaVersion.
func SQLiteIntegrityCheck(ctx context.Context, path string) (string, error) {
	return checkSQLite(ctx, path, "integrity_check")
}

func checkSQLite(ctx context.Context, path, pragma string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve ledger path: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: sqliteURIPath(absolute), RawQuery: url.Values{"mode": {"ro"}}.Encode()}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return "", fmt.Errorf("open ledger snapshot: %w", err)
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&result); err != nil {
		return "", fmt.Errorf("check ledger snapshot integrity: %w", err)
	}
	if result == "ok" {
		return "", nil
	}
	return result, nil
}
