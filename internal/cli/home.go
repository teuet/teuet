package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

// privateDirectory names the directory it rejects, since it checks any directory a
// caller must keep private (the ledger home, but also a node token file's own parent,
// an exported artifact's destination, and others): a bare "ledger home" message would
// misattribute the failure when the directory in question is not actually the ledger
// home.
func privateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 || !owned(info) {
		return fmt.Errorf("%s must be a directory owned by the current user with mode 0700", path)
	}
	return nil
}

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

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}

func openPrivate(path string, flags int) (*os.File, error) {
	file, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !owned(info)) {
		err = errors.New("ledger files must be regular files accessible only by their owner")
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func acquireWriter(home string) (*os.File, error) {
	if err := requireLedgerHome(home); err != nil {
		return nil, err
	}
	return acquireFileLock(filepath.Join(home, lockName))
}

func acquireFileLock(path string) (*os.File, error) {
	return lockFile(path, syscall.LOCK_EX)
}

func lockFile(path string, mode int) (*os.File, error) {
	lock, err := openPrivate(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), mode|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errWriterActive
		}
		return nil, fmt.Errorf("lock ledger writer: %w", err)
	}
	// Closing the descriptor releases the lock. The path must keep the same inode.
	return lock, nil
}

func ensurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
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
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if credential {
		err = tmp.Chmod(0o600)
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
	return os.Rename(tmp.Name(), path)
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

// listenLocked is called only while the ledger writer lock is held.
func listenLocked(home string) (*net.UnixListener, error) {
	path := filepath.Join(home, socketName)
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 || !owned(info) {
			return nil, errors.New("watch socket path is occupied by another file")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}
