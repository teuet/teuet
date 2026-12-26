//go:build unix

package nodeagent

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"time"
)

func isolateHostedChild(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func stopHostedGroup(ctx context.Context, pid int) error {
	pgid, err := syscall.Getpgid(pid)
	if err == nil && pgid != pid {
		return errors.New("hosted process has no dedicated process group")
	}
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	grace, cancel := context.WithTimeout(ctx, time.Second)
	err = waitHostedGroup(grace, pid)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		return err
	}
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return waitHostedGroup(ctx, pid)
}

func waitHostedGroup(ctx context.Context, pid int) error {
	for processGroupAlive(pid) {
		live, err := hostedGroupRunning(ctx, pid)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !live {
			return err
		}
		if err := sleepCtx(ctx, reapPollInterval); err != nil {
			return err
		}
	}
	return nil
}
