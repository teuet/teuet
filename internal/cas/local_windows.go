package cas

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// OpenNoFollow opens a file without following a reparse point at name.
func OpenNoFollow(root *os.Root, name string) (*os.File, error) {
	file, err := root.OpenFile(name, os.O_RDONLY|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	err = windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	if err == nil && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		err = &os.PathError{Op: "open", Path: name, Err: syscall.ELOOP}
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func SyncDir(string) error {
	return errors.New("directory sync is not yet supported on Windows")
}
