package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/cas"
)

const (
	upgradeCopyMark  = ".before-upgrade-v"
	upgradeCopyLimit = 2
)

// SnapshotSQLite writes a consistent copy of the ledger file source to the new file target, readable
// by its owner only, and syncs it (SPEC §11.6). It neither blocks nor is blocked by the writer. A
// failed copy is removed.
func SnapshotSQLite(ctx context.Context, source, target string) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("snapshot SQLite ledger: %w", err)
		}
	}()
	absolute, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	// VACUUM INTO accepts an empty file, so the copy is private from its first byte.
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, file.Close())
		if err != nil {
			_ = os.Remove(target)
		}
	}()
	if err := cas.RestrictAccess(target); err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: sqliteURIPath(absolute), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", target)
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	return file.Sync()
}

// keepBeforeUpgrade copies the ledger whose writer tx holds to a file beside it, named with the
// schema version it still has. The copy gets that name only when it is complete and checked.
func keepBeforeUpgrade(ctx context.Context, tx *sql.Tx, version int) (string, error) {
	var path string
	var size int64
	if err := tx.QueryRowContext(ctx, `SELECT file, page_count * page_size
		FROM pragma_database_list, pragma_page_count, pragma_page_size WHERE name = 'main'`).Scan(&path, &size); err != nil {
		return "", fmt.Errorf("locate the ledger to copy: %w", err)
	}
	if path == "" {
		return "", nil // an in-memory ledger ends with its process
	}
	target := path + upgradeCopyMark + strconv.Itoa(version)
	if err := writeUpgradeCopy(ctx, path, target); err != nil {
		return "", fmt.Errorf("the ledger is not upgraded: its copy %s could not be made (it needs up to %d bytes of free space): %w", target, size, err)
	}
	return target, pruneUpgradeCopies(path, target)
}

func writeUpgradeCopy(ctx context.Context, path, target string) error {
	partial := path + ".before-upgrade.partial"
	if err := os.Remove(partial); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err // what an interrupted start left
	}
	if err := SnapshotSQLite(ctx, path, partial); err != nil {
		return err
	}
	defer os.Remove(partial)
	problem, err := checkSQLite(ctx, partial, "quick_check")
	if err != nil {
		return err
	}
	if problem != "" {
		return fmt.Errorf("quick check of the copy: %s", problem)
	}
	if err := os.Rename(partial, target); err != nil {
		return err
	}
	return cas.SyncDir(filepath.Dir(target))
}

// pruneUpgradeCopies removes all but the newest copies made by keepBeforeUpgrade. The one just made
// counts as the newest, whatever the clock says.
func pruneUpgradeCopies(path, made string) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	type upgradeCopy struct {
		path string
		at   time.Time
	}
	var older []upgradeCopy
	for _, entry := range entries {
		name := filepath.Join(filepath.Dir(path), entry.Name())
		version, own := strings.CutPrefix(name, path+upgradeCopyMark)
		if _, err := strconv.ParseUint(version, 10, 64); !own || err != nil || name == made || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		older = append(older, upgradeCopy{name, info.ModTime()})
	}
	slices.SortFunc(older, func(a, b upgradeCopy) int { return b.at.Compare(a.at) })
	for _, stale := range older[min(len(older), upgradeCopyLimit-1):] {
		if err := os.Remove(stale.path); err != nil {
			return fmt.Errorf("remove an old copy of the ledger: %w", err)
		}
	}
	return nil
}
