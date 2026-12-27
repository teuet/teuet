package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/testutil"
)

func TestInitSQLite(t *testing.T) {
	requireTestServer(t)
	home := filepath.Join(t.TempDir(), "ledger")
	openErr := errors.New("test open failure")
	if err := initialize(t.Context(), home, testActor.ID, func(context.Context, string) (store.Database, error) {
		return nil, openErr
	}); !errors.Is(err, openErr) {
		t.Fatalf("initialize error = %v", err)
	}
	if _, err := readOwner(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete initialization left an owner: %v", err)
	}

	open := store.OpenSQLite
	for range 2 {
		if err := initialize(t.Context(), home, testActor.ID, open); err != nil {
			t.Fatal(err)
		}
	}
	if err := initialize(t.Context(), home, "another-owner", open); err == nil {
		t.Fatal("initialization changed the configured owner")
	}
	if owner, err := readOwner(home); owner != testActor.ID || err != nil {
		t.Fatalf("owner = %q, err = %v", owner, err)
	}
	for leaf, perm := range map[string]os.FileMode{".": 0o700, ownerName: 0o600, ledgerName: 0o600, lockName: 0o600} {
		info, err := os.Stat(filepath.Join(home, leaf))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != perm {
			t.Errorf("%s mode = %o, want %o", leaf, info.Mode().Perm(), perm)
		}
	}
	db, err := store.OpenSQLite(t.Context(), filepath.Join(home, ledgerName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ap domain.AutonomyPolicy
	err = db.View(t.Context(), func(r store.Reader) (err error) {
		_, ap, err = genome.ReadAutonomyPolicy(t.Context(), r, "")
		return err
	})
	if err != nil {
		t.Fatalf("a fresh ledger has no active policy_pack: %v", err)
	}
	if budget := ap.Envelope.IrreversibleActionBudget; budget.MaxActions <= 0 || budget.WindowSeconds <= 0 ||
		!ap.Acceptable(domain.UncertaintyDetailNaming) || !ap.Acceptable(domain.UncertaintyDetailParameter) || ap.Acceptable(domain.UncertaintyDirectionIntent) {
		t.Fatalf("init did not seed the governed default autonomy policy: %+v", ap)
	}
}

func TestLock(t *testing.T) {
	requireTestServer(t)
	home := testutil.SocketDir(t)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLockHelper$")
	// The killed helper cannot remove what its TestMain made.
	cmd.Env = append(os.Environ(), "TEUET_TEST_LOCK_HOME="+home, "TMPDIR="+t.TempDir())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("writer did not start: %q, %v", line, err)
	}
	for range 2 {
		lock, err := acquireWriter(home)
		if lock != nil {
			lock.Close()
		}
		if !errors.Is(err, errWriterActive) {
			t.Fatalf("second writer = %v", err)
		}
	}
	path := filepath.Join(home, socketName)
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("contention disconnected live socket: %v", err)
	}
	conn.Close()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket info = %v, error = %v", info, err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("killed writer should leave a stale socket: %v", err)
	}
	lock, err := acquireWriter(home)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	recovered, err := listenLocked(home)
	if err != nil {
		t.Fatalf("recover stale socket: %v", err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean shutdown left a socket: %v", err)
	}
}

func TestLockHelper(t *testing.T) {
	home := os.Getenv("TEUET_TEST_LOCK_HOME")
	if home == "" {
		return
	}
	lock, err := acquireWriter(home)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	listener, err := listenLocked(home)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	fmt.Fprintln(os.Stdout, "ready")
	_, _ = bufio.NewReader(os.Stdin).ReadByte()
}

func TestWatchSocketPathTooLong(t *testing.T) {
	requireTestServer(t)
	home := filepath.Join(t.TempDir(), strings.Repeat("a", 110))
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := acquireWriter(home)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	listener, err := listenLocked(home)
	if err == nil {
		listener.Close()
		t.Fatal("listening on an overlong Unix socket path succeeded")
	}
	if !strings.Contains(err.Error(), "Unix socket path is too long") || !strings.Contains(err.Error(), home) {
		t.Fatalf("expected the socket length error to name %q, got %v", home, err)
	}
}

func TestPrivatePaths(t *testing.T) {
	requireTestServer(t)
	for _, name := range []string{"home", "lock-regular", "lock-symlink", "socket-regular", "socket-symlink"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if name == "home" {
				if err := os.Chmod(home, 0o755); err != nil {
					t.Fatal(err)
				}
				if lock, err := acquireWriter(home); err == nil {
					lock.Close()
					t.Fatal("accepted public directory")
				}
				return
			}
			path := filepath.Join(home, lockName)
			if name == "socket-regular" || name == "socket-symlink" {
				lock, err := acquireWriter(home)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				path = filepath.Join(home, socketName)
			}
			var err error
			switch name {
			case "lock-symlink", "socket-symlink":
				err = os.Symlink("missing-target", path)
			default:
				err = os.WriteFile(path, []byte("fixture"), 0o600)
				if err == nil {
					err = os.Chmod(path, 0o644)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if path == filepath.Join(home, lockName) {
				if lock, err := acquireWriter(home); err == nil {
					lock.Close()
					t.Fatal("accepted unexpected lock file")
				}
			} else if listener, err := listenLocked(home); err == nil {
				listener.Close()
				t.Fatal("accepted unexpected socket file")
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatalf("path was removed: %v", err)
			}
		})
	}
}
