package merge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/teuet/teuet/internal/cas"
)

// removeLegacyProtection restores the Git hook configuration of a checkout
// used by an older node. Only paths installed by teuet are changed.
func removeLegacyProtection(ctx context.Context, root, common string) error {
	got, err := RunGit(ctx, root, "config", "--local", "--null", "--get", "core.hooksPath")
	if err == nil && legacyHooksPath(strings.TrimSuffix(got, "\x00"), common) {
		saved, err := RunGit(ctx, root, "config", "--local", "--null", "--get", "teuet.originalHooksPath")
		switch {
		case err == nil:
			_, err = RunGit(ctx, root, "config", "--local", "core.hooksPath", strings.TrimSuffix(saved, "\x00"))
		case gitConfigMissing(err):
			_, err = RunGit(ctx, root, "config", "--local", "--unset-all", "core.hooksPath")
		}
		if err != nil {
			return err
		}
		if _, err := RunGit(ctx, root, "config", "--local", "--unset-all", "teuet.originalHooksPath"); err != nil && !gitConfigMissing(err) {
			return err
		}
	} else if err != nil && !gitConfigMissing(err) {
		return err
	}
	return restoreLegacyHook(filepath.Join(common, "hooks", "reference-transaction"))
}

// The hooks directory may be gone. Compare its name and resolve its parent.
func legacyHooksPath(path, common string) bool {
	if samePath(path, filepath.Join(common, "teuet-hooks")) {
		return true
	}
	if !filepath.IsAbs(path) || !samePath(filepath.Base(path), "teuet-hooks") {
		return false
	}
	parent, parentErr := filepath.EvalSymlinks(filepath.Dir(path))
	root, rootErr := filepath.EvalSymlinks(common)
	return parentErr == nil && rootErr == nil && samePath(parent, root)
}

func gitConfigMissing(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && (exit.ExitCode() == 1 || exit.ExitCode() == 5)
}

func ownHook(content []byte) bool {
	for line := range strings.SplitSeq(string(content), "\n") {
		if strings.TrimSpace(line) == "# teuet:reference-transaction-hook" {
			return true
		}
	}
	text := string(content)
	return strings.Contains(text, "teuet-permits/") && strings.Contains(text, `"$pid" = "$PPID"`)
}

func restoreLegacyHook(path string) error {
	backup := path + ".teuet-original"
	backupInfo, backupErr := os.Lstat(backup)
	hookInfo, err := os.Lstat(path)
	if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, os.ErrNotExist) && errors.Is(backupErr, os.ErrNotExist) {
		return nil
	}
	uncertain := fmt.Errorf("inspect %s and %s before retrying; teuet cannot identify the installed hook and its backup safely", path, backup)
	if err != nil || backupErr != nil && !errors.Is(backupErr, os.ErrNotExist) {
		return uncertain
	}
	if !hookInfo.Mode().IsRegular() {
		if hookInfo.Mode()&os.ModeSymlink != 0 && backupInfo == nil {
			target, err := os.Stat(path)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err == nil && target.Mode().IsRegular() {
				data, err := os.ReadFile(path)
				if err == nil && !ownHook(data) {
					return nil
				}
			}
		}
		return uncertain
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if strings.Contains(string(data), "\n# teuet:forward-hooks\n") {
		return uncertain
	}
	if !ownHook(data) {
		if backupInfo != nil {
			return uncertain
		}
		return nil
	}
	if backupInfo != nil {
		if !backupInfo.Mode().IsRegular() {
			return uncertain
		}
		data, err := os.ReadFile(backup)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "\n# teuet:forward-hooks\n") {
			return uncertain
		}
		if !ownHook(data) {
			return cas.RetrySharing(func() error { return os.Rename(backup, path) })
		}
		if err := os.Remove(backup); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

func hookGitCommand(ctx context.Context, root string, args ...string) *exec.Cmd {
	cmd := localGitCommand(ctx, root, args...)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT":
			cmd.Env = append(cmd.Env, entry)
		default:
			if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
	}
	return cmd
}

func runHookGit(ctx context.Context, root string, args ...string) (string, error) {
	return runGitCommand(ctx, func() *exec.Cmd {
		return hookGitCommand(ctx, root, args...)
	}, args)
}
