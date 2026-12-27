//go:build unix

package merge

import (
	"path/filepath"
)

func samePath(a, b string) bool   { return filepath.Clean(a) == filepath.Clean(b) }
func tempEnv(dir string) []string { return []string{"TMPDIR=" + dir, "GOTMPDIR=" + dir} }

func gitDirectoryArgs(dir string) []string { return []string{"--no-pager", "-C", dir} }
