package merge

import (
	"path/filepath"
	"strings"
)

func samePath(a, b string) bool { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }
func tempEnv(dir string) []string {
	return []string{"TMPDIR=" + dir, "GOTMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir}
}

func gitDirectoryArgs(dir string) []string {
	return []string{"--no-pager", "-c", "core.longpaths=true", "-C", filepath.ToSlash(dir)}
}
