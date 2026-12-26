package cli

import (
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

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

func resolveExecutable(cmd string) (string, error) { return exec.LookPath(cmd) }

func tempPathTooLong(string) bool { return false }
