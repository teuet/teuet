package cli

import (
	"errors"
	"os"
	"os/exec"
	_ "time/tzdata" // Windows has no system IANA time zone database.

	"github.com/teuet/teuet/internal/plugin"
	"golang.org/x/sys/windows"
)

func quoteJoinHome(home string) string { return quotePowerShell(home) }

func freeDiskBytes(path string) (uint64, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var available uint64
	err = windows.GetDiskFreeSpaceEx(name, &available, nil, nil)
	return available, err
}

func projectFileID(path string) (device, inode uint64, err error) {
	dir, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer dir.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(dir.Fd()), &info); err != nil {
		return 0, 0, err
	}
	return uint64(info.VolumeSerialNumber), uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow), nil
}

// The demo server is unavailable on Windows.
func statFileID(os.FileInfo) (device, inode uint64) { return 0, 0 }

func resolveExecutable(cmd string) (string, error) {
	if cmd == "sh" {
		return plugin.ShellPath()
	}
	return exec.LookPath(cmd)
}

func tempPathTooLong(string) bool { return false }

func nodeOptionsSupported(host, tmux bool) error {
	if host {
		return errors.New("The hosted supervisor does not run on Windows.")
	}
	if tmux {
		return errors.New("The tmux options do not run on Windows.")
	}
	return nil
}

// hideTerminalInput turns off the echo of the console on stdin until restore runs.
func setupTerminal(input *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(input.Fd()), &mode) == nil
}

func hideTerminalInput() (restore func(), err error) {
	console := windows.Handle(os.Stdin.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(console, &mode); err != nil {
		return nil, errNoTerminal
	}
	if err := windows.SetConsoleMode(console, mode&^windows.ENABLE_ECHO_INPUT); err != nil {
		return nil, errors.New("could not turn off terminal echo")
	}
	return func() { windows.SetConsoleMode(console, mode) }, nil
}
