package nodeagent

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func worktreePathKey(path string) string { return strings.ToLower(filepath.ToSlash(path)) }

// An isolated clone can persist its settings without changing the user's config.
// Windows cannot infer executable bits from the filesystem. The index retains them.
var scratchConfig = []string{"-c", "core.autocrlf=false", "-c", "core.longpaths=true", "-c", "core.fileMode=false"}
var cloneConfig = append([]string{"-c", "maintenance.auto=false"}, scratchConfig...)

// checkWritable opens dir with the rights a start needs: to add files and directories, and to
// restrict the access to it (cas.RestrictAccess). It writes nothing.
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
	return windows.CloseHandle(h)
}
