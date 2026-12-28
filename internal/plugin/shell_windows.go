package plugin

import (
	"context"
	"os"
	"path/filepath"
)

func runShellCommand(ctx context.Context, dir string, env []string, limit int, onOutput func(), spec string) (RunCommandResult, error) {
	if err := ctx.Err(); err != nil {
		return RunCommandResult{ExitCode: -1}, err
	}
	sh, err := shellPath(env)
	if err != nil {
		return RunCommandResult{ExitCode: -1}, err
	}
	return runDetachedCommand(ctx, dir, shellEnvironment(sh, env), nil, limit, onOutput, true, sh, "-c", spec)
}

func shellEnvironment(sh string, env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	// Windows users can have only Git's cmd folder on PATH. Checks also
	// expect the POSIX utilities installed alongside the shell.
	return mergeEnv(env, map[string]string{
		"PATH": filepath.Dir(sh) + string(os.PathListSeparator) + envValue(env, "PATH"),
	})
}

func shellPath(env []string) (string, error) {
	git, err := windowsCommandPath(env, "git.exe")
	if err == nil {
		// Git exposes git.exe from cmd, bin, or mingw64/bin. Use its
		// bundled MSYS sh, even if Windows has a WSL launcher on PATH.
		root := filepath.Dir(git)
		for range 3 {
			for _, subdir := range []string{"usr/bin", "bin"} {
				sh := filepath.Join(root, subdir, "sh.exe")
				if commandFileExists(sh) {
					return sh, nil
				}
			}
			root = filepath.Dir(root)
		}
	}
	return "", ErrShellUnsupported
}
