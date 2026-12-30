package store

import (
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// migrationsWithoutLast is the schema of a binary that lacks the newest n migrations.
func migrationsWithoutLast(t *testing.T, n int) (scripts fs.FS, version int) {
	t.Helper()
	files, err := fs.ReadDir(migrations, "migrations")
	must(t, err)
	files = files[:len(files)-n]
	out := make(fstest.MapFS, len(files))
	for _, file := range files {
		data, err := migrations.ReadFile("migrations/" + file.Name())
		must(t, err)
		out["migrations/"+file.Name()] = &fstest.MapFile{Data: data}
	}
	return out, len(files)
}

func openRawSQLite(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, db.Close()) })
	return db
}

// oldLedger makes a ledger that lacks the newest migration and holds one member. It stays open, so
// the row is only in the write-ahead log.
func oldLedger(t *testing.T) (path string, version int) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "ledger.sqlite")
	scripts, version := migrationsWithoutLast(t, 1)
	must(t, os.WriteFile(path, nil, 0o600))
	db := openRawSQLite(t, path)
	_, err := db.Exec("PRAGMA journal_mode = WAL")
	must(t, err)
	must(t, migrateSQLiteFrom(t.Context(), db, scripts, "migrations", nil))
	_, err = db.Exec("INSERT INTO team_members (id, timezone, joined_at, updated_at) VALUES ('alice', 'UTC', 10, 10)")
	must(t, err)
	return path, version
}

func ledgerFiles(t *testing.T, path string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	must(t, err)
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasSuffix(name, "-wal") && !strings.HasSuffix(name, "-shm") {
			names = append(names, name)
		}
	}
	return names
}

func schemaVersion(t *testing.T, path string) int {
	t.Helper()
	version, err := SQLiteSchemaVersion(t.Context(), path)
	must(t, err)
	return version
}

func TestUpgradeKeepsCopyOfOldLedger(t *testing.T) {
	path, old := oldLedger(t)
	before := sqliteSchema(t, openRawSQLite(t, path))
	must(t, os.WriteFile(path+".before-upgrade.partial", []byte("interrupted"), 0o600))

	for range 2 { // the second start misses no migration
		must(t, openTestLedger(t, path).Close())
		equal(t, schemaVersion(t, path), old+1)
		equal(t, ledgerFiles(t, path), []string{"ledger.sqlite", "ledger.sqlite.before-upgrade-v" + strconv.Itoa(old)})
	}

	kept := path + ".before-upgrade-v" + strconv.Itoa(old)
	info, err := os.Stat(kept)
	must(t, err)
	if runtime.GOOS != "windows" {
		equal(t, info.Mode().Perm(), fs.FileMode(0o600))
	}
	db := openRawSQLite(t, kept)
	equal(t, sqliteSchema(t, db), before)
	var member string
	must(t, db.QueryRow("SELECT id FROM team_members").Scan(&member))
	equal(t, member, "alice")
}

func TestNewLedgerKeepsNoCopy(t *testing.T) {
	for _, empty := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "ledger.sqlite")
		if empty {
			must(t, os.WriteFile(path, nil, 0o600))
		}
		must(t, openTestLedger(t, path).Close())
		equal(t, ledgerFiles(t, path), []string{"ledger.sqlite"})
	}
}

func TestFailedCopyLeavesLedgerUnmigrated(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, path string){
		"unwritable": func(t *testing.T, path string) {
			must(t, os.MkdirAll(filepath.Join(path+".before-upgrade.partial", "taken"), 0o700))
		},
		"quick check": func(t *testing.T, path string) {
			_, err := openRawSQLite(t, path).Exec(`CREATE TABLE spoiled (n INTEGER);
				INSERT INTO spoiled VALUES (NULL);
				PRAGMA writable_schema = ON;
				UPDATE sqlite_master SET sql = 'CREATE TABLE spoiled (n INTEGER NOT NULL)' WHERE name = 'spoiled'`)
			must(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			path, old := oldLedger(t)
			spoil(t, path)
			files := ledgerFiles(t, path)
			db, err := OpenSQLite(t.Context(), path)
			if err == nil {
				db.Close()
				t.Fatal("the ledger was migrated without a copy")
			}
			for _, want := range []string{path + ".before-upgrade-v" + strconv.Itoa(old), "bytes of free space"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q lacks %q", err, want)
				}
			}
			if name == "quick check" && !strings.Contains(err.Error(), "NULL value in spoiled.n") {
				t.Fatalf("error %q does not say what the check found", err)
			}
			equal(t, schemaVersion(t, path), old)
			equal(t, ledgerFiles(t, path), files)
		})
	}
}

func TestThirdUpgradeRemovesOldestOwnCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.sqlite")
	foreign := []string{"ledger-20260101T000000.000000000Z.sqlite", "ledger.sqlite.before-upgrade-v1.mine", "ledger.sqlite.bak"}
	for _, name := range foreign {
		must(t, os.WriteFile(filepath.Join(filepath.Dir(path), name), []byte("kept"), 0o600))
	}
	db := openRawSQLite(t, path)
	want := append([]string{"ledger.sqlite"}, foreign...)
	for missing := 3; missing >= 0; missing-- {
		scripts, version := migrationsWithoutLast(t, missing)
		must(t, migrateSQLiteFrom(t.Context(), db, scripts, "migrations", nil))
		if missing == 3 {
			continue
		}
		made := "ledger.sqlite.before-upgrade-v" + strconv.Itoa(version-1)
		at := time.Date(2026, 1, 10-missing, 0, 0, 0, 0, time.UTC)
		must(t, os.Chtimes(filepath.Join(filepath.Dir(path), made), at, at))
		if missing < 2 {
			want = append(want, made)
		}
	}
	slices.Sort(want)
	equal(t, ledgerFiles(t, path), want)
}
