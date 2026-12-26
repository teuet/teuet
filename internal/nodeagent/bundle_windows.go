package nodeagent

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// The Windows read-only attribute protects files. Directories need a DACL
// entry to prevent the reviewer from adding files and subdirectories.
func makeDirectoryReadOnly(path string) error {
	err := denyDirectoryWrites(path)
	if err != nil {
		return &os.PathError{Op: "make directory read-only", Path: path, Err: err}
	}
	return nil
}

func denyDirectoryWrites(path string) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// The security APIs also need extended-length names for deep bundles.
	switch {
	case strings.HasPrefix(path, `\\?\`):
	case strings.HasPrefix(path, `\\`):
		path = `\\?\UNC\` + path[2:]
	default:
		path = `\\?\` + path
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	// On directories, FILE_WRITE_DATA and FILE_APPEND_DATA grant creation
	// of files and subdirectories, respectively.
	dacl, err = windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA,
		AccessMode:        windows.DENY_ACCESS,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
		},
	}}, dacl)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}
