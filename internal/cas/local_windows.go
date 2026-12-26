package cas

import (
	"errors"
	"os"
	"syscall"
	"time"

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
	return nil // The closed, flushed file is published by a same-volume hard link.
}

// RetrySharing retries a filesystem operation while another Windows handle
// temporarily prevents access or deletion.
func RetrySharing(fn func() error) error {
	for attempt := 0; ; attempt++ {
		err := fn()
		if attempt == 5 || !(errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
			errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}
