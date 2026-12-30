package store

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// newSQLite is an empty ledger with every migration applied. A process runs the migrations of a
// new ledger once and starts each further one from the result.
var newSQLite = sync.OnceValues(func() (image []byte, err error) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migrateSQLite(ctx, db, nil); err != nil {
		return nil, err
	}
	err = rawSQLite(ctx, db, func(c sqliteImage) error {
		image, err = c.Serialize()
		return err
	})
	return image, err
})

type sqliteImage interface {
	Serialize() ([]byte, error)
	Deserialize([]byte) error
}

func rawSQLite(ctx context.Context, db *sql.DB, use func(sqliteImage) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(c any) error { return use(c.(sqliteImage)) })
}

func loadNewSQLite(ctx context.Context, db *sql.DB) error {
	image, err := newSQLite()
	if err != nil {
		return err
	}
	return rawSQLite(ctx, db, func(c sqliteImage) error { return c.Deserialize(image) })
}

// createSQLite puts a new ledger at path unless a file is there. The link appears whole or not at
// all, and of two processes that create the ledger at once one wins.
func createSQLite(path string) error {
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil // opening the file reports what is wrong with it
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, fs.ErrNotExist) {
			return nil // SQLite drops the log of a deleted ledger only for an empty file
		}
	}
	image, err := newSQLite()
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".ledger-*")
	if err != nil {
		return nil // SQLite names the directory it cannot write
	}
	defer os.Remove(file.Name())
	image = slices.Clone(image)
	image[18], image[19] = 2, 2 // the file starts in WAL mode: SQLite refuses processes that switch it at once
	_, err = file.Write(image)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	_ = os.Link(file.Name(), path) // without it the migrations run on the new file as on any other
	return nil
}
