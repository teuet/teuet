package nodeagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
)

const releaseBinaryName = "teuet.exe"
const retiredPrefix = ".teuet-retired-"

func replaceExecutable(src, dst string) error {
	return moveExecutable(dst, src)
}

// A running executable can be renamed on Windows, but its image cannot be deleted
// or overwritten until the last process using it exits.
func moveExecutable(dst, src string) error {
	retired, err := os.CreateTemp(filepath.Dir(dst), retiredPrefix)
	if err != nil {
		return err
	}
	retired.Close()
	aside := retired.Name()
	// The temporary name is unique. Remove the placeholder before moving dst.
	if err := os.Remove(aside); err != nil {
		return err
	}
	moved := os.Rename(dst, aside)
	if moved != nil && !errors.Is(moved, os.ErrNotExist) {
		return moved
	}
	if src != "" {
		if err := os.Rename(src, dst); err != nil {
			if moved == nil {
				restoreErr := os.Rename(aside, dst)
				if restoreErr != nil {
					return errors.Join(err, fmt.Errorf("original remains at %s: %w", aside, restoreErr))
				}
			}
			return err
		}
	}
	_ = os.Remove(aside)
	return nil
}

func CleanupUpgrade(binary string) {
	lock, err := lockUpgrade(binary)
	if err != nil {
		return
	}
	defer lock.Close()
	dir := filepath.Dir(binary)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), retiredPrefix) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func lockUpgrade(binary string) (*os.File, error) {
	path, err := windows.UTF16PtrFromString(binary + ".upgrade.lock")
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(path, windows.GENERIC_WRITE, 0, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, fmt.Errorf("lock node installation: %w", err)
	}
	return os.NewFile(uintptr(handle), binary+".upgrade.lock"), nil
}

// Windows locks the installation inside installUpgrade and Rollback.
func lockUpgradeAttempt(string) (func(), error) { return func() {}, nil }

func installUpgrade(target UpgradeTarget, newBinary, extractDir, _ string, confirm func() error) error {
	lock, err := lockUpgrade(target.BinaryPath)
	if err != nil {
		return fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}
	defer lock.Close()

	parent := filepath.Dir(target.BinaryPath)
	stage, err := os.MkdirTemp(parent, ".teuet-previous-")
	if err != nil {
		return fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}
	defer os.RemoveAll(stage)

	names, err := adapterNames(extractDir)
	if err != nil {
		return fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}
	adapters := filepath.Join(stage, "adapters")
	names, err = backupChangedAdapters(target, names, extractDir, adapters)
	if err != nil {
		return fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}
	changed, err := backupIfChanged(newBinary, target.BinaryPath, filepath.Join(stage, releaseBinaryName))
	if err != nil {
		return fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}
	if !changed && len(names) == 0 {
		if confirm != nil {
			return confirm()
		}
		return nil
	}
	if !changed {
		if err := copyFile(target.BinaryPath, filepath.Join(stage, releaseBinaryName)); err != nil {
			return fmt.Errorf("%w: %w", errUpgradeInstall, err)
		}
	}
	if err := os.WriteFile(filepath.Join(stage, "changed"), []byte(strings.Join(names, "\n")), 0o600); err != nil {
		return fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}
	previous := target.BinaryPath + ".prev"
	older := stage + "-older"
	if err := os.Rename(previous, older); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}
	if err = installAdapters(target, names, extractDir); err == nil && changed {
		err = copyFile(newBinary, target.BinaryPath)
	}
	// A refresh of one adapter for an already-installed release must
	// retain the previous release's original set.
	committed := stage
	restoreBinary := err == nil
	if err == nil && !changed {
		committed, err = mergePrevious(stage, older, names, target)
	}
	if err == nil {
		err = os.Rename(committed, previous)
	}
	snapshot := stage
	published := err == nil
	if published {
		if confirm != nil {
			err = confirm()
		}
		if err == nil {
			_ = os.RemoveAll(older)
			return nil
		}
		// The merged backup can describe an older release. Restore
		// from the snapshot of the installation we just replaced.
		if committed == stage {
			snapshot = previous
		}
		restoreBinary = changed
	} else {
		err = fmt.Errorf("%w: %w", errUpgradeInstall, err)
	}

	restoreErr := restoreUpgradeAdapters(target, names, filepath.Join(snapshot, "adapters"))
	if restoreBinary {
		restoreErr = errors.Join(restoreErr, copyFile(filepath.Join(snapshot, releaseBinaryName), target.BinaryPath))
	}
	if published {
		restoreErr = errors.Join(restoreErr, os.Rename(previous, committed))
	}
	if _, statErr := os.Stat(older); statErr == nil {
		restoreErr = errors.Join(restoreErr, os.Rename(older, previous))
	}
	return withRestoreError(err, restoreErr)
}

func mergePrevious(stage, older string, names []string, target UpgradeTarget) (string, error) {
	oldNames, err := previousAdapterNames(older, target.AdapterDir)
	if errors.Is(err, os.ErrNotExist) {
		return stage, nil
	}
	if err != nil {
		return "", err
	}
	merged := filepath.Join(stage, "merged")
	if err := os.CopyFS(merged, os.DirFS(older)); err != nil {
		return "", err
	}
	for _, name := range names {
		if slices.Contains(oldNames, name) {
			continue
		}
		oldNames = append(oldNames, name)
		src := filepath.Join(stage, "adapters", name)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			continue
		}
		dst := filepath.Join(merged, "adapters", name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", err
		}
		if err := copyFile(src, dst); err != nil {
			return "", err
		}
	}
	return merged, os.WriteFile(filepath.Join(merged, "changed"), []byte(strings.Join(oldNames, "\n")), 0o600)
}

func restoreUpgradeAdapters(target UpgradeTarget, names []string, backup string) error {
	var result error
	for _, name := range names {
		dst, src := filepath.Join(target.AdapterDir, name), filepath.Join(backup, name)
		if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, moveExecutable(dst, ""))
		} else {
			result = errors.Join(result, copyFile(src, dst))
		}
	}
	return result
}

// Rollback restores the previous executable and all adapters changed with it.
func Rollback(target UpgradeTarget) error {
	lock, err := lockUpgrade(target.BinaryPath)
	if err != nil {
		return err
	}
	defer lock.Close()
	previous := target.BinaryPath + ".prev"
	names, err := previousAdapterNames(previous, target.AdapterDir)
	if err != nil {
		return err
	}
	if err := restoreUpgradeAdapters(target, names, filepath.Join(previous, "adapters")); err != nil {
		return err
	}
	return copyFile(filepath.Join(previous, releaseBinaryName), target.BinaryPath)
}

func previousAdapterNames(previous, adapterDir string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(previous, "changed"))
	if err != nil {
		return nil, fmt.Errorf("read previous installation: %w", err)
	}
	var names []string
	for name := range strings.SplitSeq(string(raw), "\n") {
		if name != "" {
			if !strings.HasPrefix(name, "teuet-runtime-") || filepath.Base(name) != name || adapterDir == "" {
				return nil, fmt.Errorf("invalid previous adapter name %q", name)
			}
			names = append(names, name)
		}
	}
	return names, nil
}
