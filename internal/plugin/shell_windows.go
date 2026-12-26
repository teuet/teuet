package plugin

import "context"

func runShellCommand(context.Context, string, []string, int, func(), string) (RunCommandResult, error) {
	return RunCommandResult{ExitCode: -1}, ErrShellUnsupported
}
