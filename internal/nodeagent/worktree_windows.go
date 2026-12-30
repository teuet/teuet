package nodeagent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"golang.org/x/sys/windows"
)

func worktreePathKey(path string) string { return strings.ToLower(filepath.ToSlash(path)) }

// An isolated clone can persist its settings without changing the user's config.
// Windows cannot infer executable bits from the filesystem. The index retains them.
var scratchConfig = []string{"-c", "core.autocrlf=false", "-c", "core.longpaths=true", "-c", "core.fileMode=false"}
var cloneConfig = append([]string{"-c", "maintenance.auto=false"}, scratchConfig...)

// checkWritable opens dir with the rights a start needs: to add files and directories, and to
// restrict the access to it (cas.RestrictAccess). An elevated process can pass that without being
// granted them: opening a directory needs FILE_FLAG_BACKUP_SEMANTICS, which skips the access list
// when the backup and restore privileges are enabled. Making a directory does the same, so an
// ordinary file is made as well, and removed.
func checkWritable(dir string) error {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(name, windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA|windows.WRITE_DAC|windows.WRITE_OWNER,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	if err := windows.CloseHandle(h); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".writable-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), cas.RetrySharing(func() error { return os.Remove(f.Name()) }))
}
