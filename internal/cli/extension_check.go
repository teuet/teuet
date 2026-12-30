package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

func (c *invocation) extensionCheck(args []string) int {
	p := newOperatorOptions("extension check")
	p.maxPositional, p.positionalUsage = 2, "<runtime|notifier|message-verifier> COMMAND"
	if err := p.parse(args); err != nil {
		return optionResult(err, c.stdout, c.stderr)
	}
	if len(p.positionals) != 2 {
		return printError(c.stderr, errors.New("extension check requires a kind and a command"), 2)
	}
	kind, command := p.positionals[0], p.positionals[1]
	switch kind {
	case "runtime", "notifier", "message-verifier":
	default:
		return printError(c.stderr, fmt.Errorf("unknown extension kind %q, expected runtime, notifier or message-verifier", kind), 2)
	}
	return c.runCheck(p.outputMode(), kind, func(ctx context.Context) (plugin.CheckReport, error) {
		return runExtensionCheck(ctx, kind, command)
	})
}

func runExtensionCheck(ctx context.Context, kind, command string) (plugin.CheckReport, error) {
	var report plugin.CheckReport
	// Resolve relative commands before changing the child's working directory.
	path, err := extensionPath(command)
	if err != nil {
		return report, err
	}
	tmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return report, err
	}
	dir, err := os.MkdirTemp(tmp, "teuet-extension-check-*")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(dir)
	env := plugin.MergeEnv([]string{}, map[string]string{
		"PATH": os.Getenv("PATH"), "SystemRoot": os.Getenv("SystemRoot"),
		"HOME": dir, "USERPROFILE": dir, "APPDATA": dir, "LOCALAPPDATA": dir,
		"TMPDIR": dir, "TMP": dir, "TEMP": dir, "PWD": dir,
		"XDG_CONFIG_HOME": dir, "XDG_CACHE_HOME": dir, "XDG_DATA_HOME": dir, "XDG_STATE_HOME": dir,
	})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	switch kind {
	case "runtime":
		report.CheckRuntime(ctx, dir, env, path)
	case "notifier":
		report.CheckNotifier(ctx, dir, env, path)
	case "message-verifier":
		report.Check("the message verifier returns a usable reply", "", func() error {
			at := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
			verifier := messageVerifier{dir: dir, env: env, command: path}
			_, _, err := verifier.verify(ctx, "alice", "msg-1", "", at)
			if errors.Is(err, context.DeadlineExceeded) {
				return context.DeadlineExceeded
			}
			return err
		})
		report.Skip("sender, time and quote match the original message", "", "needs a person's message and a paired account")
	}
	return report, nil
}

func extensionPath(command string) (string, error) {
	if filepath.Base(command) == command {
		var err error
		command, err = exec.LookPath(command)
		if err != nil {
			return "", err
		}
	}
	return filepath.Abs(command)
}
