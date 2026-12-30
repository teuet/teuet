//go:build unix

package cli

import (
	"os"
	"os/exec"
	"syscall"
)

func startNodeProcess(path string) (func(), error) {
	cmd := exec.Command(path, os.Args[1:]...)
	cmd.Env = append(os.Environ(), workerHandoverEnv+"=1")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = cmd.Wait() }()
	return func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
	}, nil
}

func execHostProcess(path, handover string) error {
	return syscall.Exec(path, os.Args, append(os.Environ(), hostHandoverEnv+"="+handover))
}
