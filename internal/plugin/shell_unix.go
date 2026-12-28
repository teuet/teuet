//go:build unix

package plugin

import (
	"context"
	"os/exec"
)

func runShellCommand(ctx context.Context, dir string, env []string, limit int, onOutput func(), spec string) (RunCommandResult, error) {
	return runDetachedCommand(ctx, dir, env, nil, limit, onOutput, true, "sh", "-c", spec)
}

func shellPath(_ []string) (string, error) { return exec.LookPath("sh") }
