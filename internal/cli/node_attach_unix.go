//go:build unix

package cli

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/teuet/teuet/internal/domain"
)

func tryAttachInputLock(file *os.File) (bool, error) { return tryFileLock(file) }

func lockAttachPublication(stateDir string) (*os.File, error) {
	dir, err := os.Open(stateDir)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

// openAttachTmuxWindow opens runID's `teuet node attach` in a named tmux window
// `teuet:<run>` (SPEC; dossier id-SIDWNWIYLIMY7PIE2QH4MKX4NZ), creating the `teuet`
// session first if it does not already exist, so a person can keep a wall of runs
// open across multiple attach sessions.
func openAttachTmuxWindow(home string, runID domain.ID) error {
	window := shortID(runID)
	exe, err := os.Executable()
	if err != nil {
		exe = "teuet"
	}
	attachCmd := fmt.Sprintf("%s --home %s node attach %s", domain.ShellQuote(exe), domain.ShellQuote(home), domain.ShellQuote(string(runID)))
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
