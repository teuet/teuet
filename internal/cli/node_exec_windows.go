package cli

import (
	"os"
	"os/exec"
	"syscall"

	"github.com/teuet/teuet/internal/nodeagent"
	"golang.org/x/sys/windows"
)

func startNodeProcess(path string) (func(), error) {
	cmd := exec.Command(path, os.Args[1:]...)
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = cmd.Wait() }()
	return func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}, nil
}

func configureNodeUpgrade(u *nodeagent.Upgrader, cfg nodeRunConfig) {
	if !cfg.Hosting {
		u.Start = startNodeProcess
	}
}
