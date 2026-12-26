//go:build unix

package cli

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/teuet/teuet/internal/domain"
)

func acquireAttachInput(stateDir string, runID domain.ID) (*os.File, string, error) {
	// Serialize acquisition and PID publication so a read-only attach can name
	// the holder even when it arrives while that holder is starting.
	dir, err := os.Open(stateDir)
	if err != nil {
		return nil, "", err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return nil, "", err
	}
	path := filepath.Join(stateDir, "attach-"+url.PathEscape(string(runID))+".lock")
	lock, err := openPrivate(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, "", err
	}
	acquired, err := tryFileLock(lock)
	if err != nil {
		lock.Close()
		return nil, "", err
	}
	if !acquired {
		pid, err := io.ReadAll(lock)
		lock.Close()
		return nil, string(pid), err
	}
	if err := lock.Truncate(0); err != nil {
		lock.Close()
		return nil, "", err
	}
	if _, err := fmt.Fprint(lock, os.Getpid()); err != nil {
		lock.Close()
		return nil, "", err
	}
	return lock, "", nil
}

// openAttachTmuxWindow opens runID's `teuet node attach` in a named tmux window
// `teuet:<run>` (SPEC; dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ), creating the `teuet`
// session first if it does not already exist, so a person can keep a wall of runs
// open across multiple attach sessions.
func openAttachTmuxWindow(runID domain.ID) error {
	window := shortID(runID)
	exe, err := os.Executable()
	if err != nil {
		exe = "teuet"
	}
	attachCmd := fmt.Sprintf("%s node attach %s", domain.ShellQuote(exe), domain.ShellQuote(string(runID)))
	if err := exec.Command("tmux", "has-session", "-t", "teuet").Run(); err != nil {
		if out, err := exec.Command("tmux", "new-session", "-d", "-s", "teuet", "-n", window, attachCmd).CombinedOutput(); err != nil {
			return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if out, err := exec.Command("tmux", "new-window", "-t", "teuet", "-n", window, attachCmd).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
