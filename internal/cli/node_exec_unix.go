//go:build unix

package cli

import (
	"context"
	"os"
	"syscall"

	"github.com/teuet/teuet/internal/nodeagent"
)

func configureNodeUpgrade(u *nodeagent.Upgrader, cfg nodeRunConfig) {
	u.CheckProcess = func(ctx context.Context, path string) error {
		return checkNodeProcess(ctx, path, cfg)
	}
	u.Exec = execNodeProcess
}

func execNodeProcess(path, handover string) error {
	env := os.Environ()
	if handover != "" {
		env = append(env, hostHandoverEnv+"="+handover)
	}
	return syscall.Exec(path, os.Args, env)
}
