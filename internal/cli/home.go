package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

const (
	ledgerName = "ledger.sqlite"
	ownerName  = "owner"
	lockName   = "writer.lock"
	socketName = "watch.sock"
	casName    = "cas"
	stateName  = "node-state"
	maxOwner   = 256
)

var errWriterActive = errors.New("a writer already owns this ledger")

// requireLedgerHome checks specifically that home itself (not some other private
// directory, such as a node token file's own parent) is a usable ledger home, turning the
// otherwise-bare "lstat <home>: no such file or directory" a brand-new machine hits into
// the next step, rather than a filesystem error naming an internal file nobody told it about.
func requireLedgerHome(home string) error {
	if err := privateDirectory(home); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return errors.New("no ledger here; run `teuet init` or `teuet join`")
		}
		return err
	}
	return nil
}

func acquireWriter(home string) (*os.File, error) {
	if err := requireLedgerHome(home); err != nil {
		return nil, err
	}
	return acquireFileLock(filepath.Join(home, lockName))
}

func acquireFileLock(path string) (*os.File, error) {
	return lockFile(path, true)
}

func lockFile(path string, exclusive bool) (*os.File, error) {
	lock, err := openPrivate(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := lockHandle(lock, exclusive); err != nil {
		lock.Close()
		if errors.Is(err, errWriterActive) {
			return nil, err
		}
		return nil, fmt.Errorf("lock ledger writer: %w", err)
	}
	// Closing the descriptor releases the lock. The path must keep the same inode.
	return lock, nil
}

func tryFileLock(file *os.File) (bool, error) {
	err := lockHandle(file, true)
	if errors.Is(err, errWriterActive) {
		return false, nil
	}
	return err == nil, err
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	if err := cas.RestrictAccess(path); err != nil {
		return err
	}
	return privateDirectory(path)
}

func checkPrivateFile(path string, flags int) error {
	file, err := openPrivate(path, flags)
	if err != nil {
		return err
	}
	return file.Close()
}

func writePrivateLine(path, value string) error {
	if err := ensurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return writeAtomicFile(path, []byte(value+"\n"), true)
}

func writeAtomicFile(path string, data []byte, credential bool) error {
	return publishAtomicFile(path, data, credential, os.Rename)
}

func publishAtomicFile(path string, data []byte, credential bool, publish func(string, string) error) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if credential {
		err = errors.Join(tmp.Chmod(0o600), cas.RestrictAccess(tmp.Name()))
	}
	if err == nil {
		_, err = tmp.Write(data)
	}
	if credential && err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return cas.RetrySharing(func() error { return publish(tmp.Name(), path) })
}

func validateOwner(owner domain.ID) error {
	if len(owner) == 0 || len(owner) > maxOwner || owner == domain.L0ActorID || !utf8.ValidString(string(owner)) ||
		strings.ContainsFunc(string(owner), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return errors.New("--owner must be a local human ID of at most 256 bytes without whitespace or control characters; l0 is reserved")
	}
	return nil
}

func readOwner(home string) (domain.ID, error) {
	file, err := openPrivate(filepath.Join(home, ownerName), os.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxOwner+2))
	if err != nil {
		return "", err
	}
	owner := domain.ID(strings.TrimSuffix(string(data), "\n"))
	if err := validateOwner(owner); err != nil {
		return "", fmt.Errorf("invalid local owner configuration: %w", err)
	}
	return owner, nil
}

func initialize(ctx context.Context, home string, owner domain.ID, open func(context.Context, string) (store.Database, error)) error {
	if err := serverSupported(); err != nil {
		return err
	}
	if err := validateOwner(owner); err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	lock, err := acquireWriter(home)
	if err != nil {
		return err
	}
	defer lock.Close()

	stored, err := readOwner(home)
	switch {
	case err == nil && stored != owner:
		return errors.New("ledger already initialized with a different owner")
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	}
	path := filepath.Join(home, ledgerName)
	if err := checkPrivateFile(path, os.O_CREATE|os.O_RDWR); err != nil {
		return err
	}
	db, err := open(ctx, path)
	if err != nil {
		return err
	}
	ids := localIDs{owner}
	seed := db.Update(ctx, func(tx store.Tx) error { return genome.New(ids).EnsureSeeded(ctx, tx, time.Now()) })
	if err := errors.Join(seed, db.Close()); err != nil {
		return err
	}
	if stored == owner {
		return nil
	}
	if err := writePrivateLine(filepath.Join(home, ownerName), string(owner)); err != nil {
		return err
	}
	return cas.SyncDir(home)
}
