//go:build !windows

package nodeagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/teuet/teuet/internal/cas"
)

const releaseBinaryName = "teuet"

func lockUpgradeAttempt(binary string) (func(), error) {
	lock, err := os.OpenFile(binary+".upgrade.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: lock installation: %w", errUpgradeInstall, err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errUpgradeDeferred
		}
		return nil, fmt.Errorf("%w: lock installation: %w", errUpgradeInstall, err)
	}
	return func() { _ = lock.Close() }, nil
}

func installUpgrade(target UpgradeTarget, newBinary, extractDir, tmp string, confirm func() error) error {
	names, err := adapterNames(extractDir)
	if err != nil {
		return err
	}
	prev := filepath.Join(tmp, "prev")
	names, err = backupChangedAdapters(target, names, extractDir, prev)
	if err != nil {
		return fmt.Errorf("back up installed adapters: %w", err)
	}
	binaryChanged, err := backupIfChanged(newBinary, target.BinaryPath, target.BinaryPath+".prev")
	if err != nil {
		return fmt.Errorf("%w: keep previous binary: %w", errUpgradeInstall, err)
	}
	err = installAdapters(target, names, extractDir)
	if err == nil && binaryChanged {
		err = copyFile(newBinary, target.BinaryPath)
	}
	if err != nil {
		return withRestoreError(fmt.Errorf("%w: install candidate: %w", errUpgradeInstall, err),
			restoreInstalled(target, names, prev))
	}
	if confirm != nil {
		if err := confirm(); err != nil {
			restoreErr := restoreInstalled(target, names, prev)
			if binaryChanged {
				restoreErr = errors.Join(restoreErr, restorePreviousBinary(target))
			}
			return withRestoreError(err, restoreErr)
		}
	}

	return nil
}

// Rollback restores target.BinaryPath from the ".prev" backup Upgrade kept at its last
// successful upgrade (the manual `node upgrade --rollback` path, requirement 3).
func Rollback(target UpgradeTarget) error {
	unlock, err := lockUpgradeAttempt(target.BinaryPath)
	if err != nil {
		return err
	}
	defer unlock()
	return restorePreviousBinary(target)
}

func restorePreviousBinary(target UpgradeTarget) error {
	backup := target.BinaryPath + ".prev"
	if _, err := os.Stat(backup); err != nil {
		return fmt.Errorf("no previous binary to roll back to at %s: %w", backup, err)
	}
	return copyFile(backup, target.BinaryPath)
}

func replaceExecutable(src, dst string) error {
	return cas.RetrySharing(func() error { return os.Rename(src, dst) })
}

func CleanupUpgrade(string) {}
