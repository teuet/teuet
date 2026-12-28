//go:build unix

package cli

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

var resourceSignals = []os.Signal{
	os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2,
}

func inheritResourcePipe(cmd *exec.Cmd, file *os.File) error {
	cmd.ExtraFiles = []*os.File{file}
	cmd.Args[2] = "3"
	return nil
}

func openResourcePipe(arg string) (*os.File, error) {
	fd, err := strconv.Atoi(arg)
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "teuet use lifetime"), nil
}

func forwardResourceSignal(cmd *exec.Cmd, sig os.Signal) {
	_ = cmd.Process.Signal(sig)
}

func resourceSignalStatus(sig os.Signal) int { return 128 + int(sig.(syscall.Signal)) }

func resourceProcessStatus(state *os.ProcessState) int {
	if status := state.Sys().(syscall.WaitStatus); status.Signaled() {
		return resourceSignalStatus(status.Signal())
	}
	return state.ExitCode()
}
