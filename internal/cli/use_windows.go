package cli

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

var resourceSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

func inheritResourcePipe(cmd *exec.Cmd, file *os.File) error {
	fd := file.Fd()
	if err := windows.SetHandleInformation(windows.Handle(fd), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(fd)}}
	cmd.Args[2] = strconv.FormatUint(uint64(fd), 10)
	return nil
}

func openResourcePipe(arg string) (*os.File, error) {
	handle, err := strconv.ParseUint(arg, 10, strconv.IntSize)
	if err != nil {
		return nil, err
	}
	if err := windows.SetHandleInformation(windows.Handle(handle), windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), "teuet use lifetime"), nil
}

// The command shares the console and receives console control events directly.
func forwardResourceSignal(*exec.Cmd, os.Signal) {}

func resourceSignalStatus(sig os.Signal) int { return 128 + int(sig.(syscall.Signal)) }

func resourceProcessStatus(state *os.ProcessState) int { return state.ExitCode() }
