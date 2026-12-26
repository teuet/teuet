package cli

import (
	"errors"
	"fmt"
	"net"
	"os"
	"unsafe"

	"github.com/teuet/teuet/internal/cas"
	"golang.org/x/sys/windows"
)

func privateDirectory(path string) error {
	dir, err := os.OpenFile(path, os.O_RDONLY|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	return checkPrivateHandle(dir, windows.FILE_ATTRIBUTE_DIRECTORY)
}

func openPrivate(path string, flags int) (*os.File, error) {
	flags |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	var file *os.File
	var err error
	if flags&os.O_CREATE != 0 {
		file, err = os.OpenFile(path, flags|os.O_EXCL, 0o600)
		if err == nil {
			if err := cas.RestrictAccess(path); err != nil {
				file.Close()
				return nil, err
			}
		} else if errors.Is(err, os.ErrExist) && flags&os.O_EXCL == 0 {
			file, err = os.OpenFile(path, flags&^os.O_CREATE, 0o600)
		}
	} else {
		file, err = os.OpenFile(path, flags, 0o600)
	}
	if err != nil {
		return nil, err
	}
	if err := checkPrivateHandle(file, 0); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// Windows uses inherited ACLs. Verify the owner and file attributes on the opened handle.
func checkPrivateHandle(file *os.File, directoryAttribute uint32) error {
	handle := windows.Handle(file.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s must not be a reparse point", file.Name())
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != directoryAttribute {
		return fmt.Errorf("%s has the wrong file type", file.Name())
	}
	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := descriptor.Owner()
	if err != nil {
		return err
	}
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	if owner.Equals(user.User.Sid) {
		return cas.CheckPrivateACL(file)
	}
	// An elevated token can create objects owned by its default owner group.
	defaultOwner, err := tokenDefaultOwner(token)
	if err != nil {
		return err
	}
	if owner.Equals(defaultOwner) {
		return cas.CheckPrivateACL(file)
	}
	return fmt.Errorf("%s must be owned by the current user or the token's default owner", file.Name())
}

func tokenDefaultOwner(token windows.Token) (*windows.SID, error) {
	var size uint32
	if err := windows.GetTokenInformation(token, windows.TokenOwner, nil, 0, &size); !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
		return nil, fmt.Errorf("size token owner: %v", err)
	}
	data := make([]byte, size)
	if err := windows.GetTokenInformation(token, windows.TokenOwner, &data[0], uint32(len(data)), &size); err != nil {
		return nil, fmt.Errorf("read token owner: %w", err)
	}
	// TOKEN_OWNER points into data. Copy the SID before that buffer goes out of scope.
	return (*(**windows.SID)(unsafe.Pointer(&data[0]))).Copy()
}

func lockHandle(file *os.File, exclusive bool) error {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if exclusive {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	err := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return errWriterActive
	}
	return err
}

func serverSupported() error { return errors.New("The teuet server does not run on Windows.") }

func listenLocked(string) (*net.UnixListener, error) { return nil, serverSupported() }
