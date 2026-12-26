//go:build unix

package plugin

import "context"

func runShellCommand(ctx context.Context, dir string, env []string, limit int, onOutput func(), spec string) (RunCommandResult, error) {
	return runDetachedCommand(ctx, dir, env, nil, limit, onOutput, "sh", "-c", spec)
}
