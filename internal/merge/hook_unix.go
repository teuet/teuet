//go:build unix

package merge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
)

const verifyHookParent = `        [ "$pid" = "$PPID" ] || reject "$ref"`
const hookAbsolutePattern = "/*"
const normalizeHookDirectory = ""

func samePath(a, b string) bool            { return filepath.Clean(a) == filepath.Clean(b) }
func hookExecutable(info os.FileInfo) bool { return info.Mode()&0o100 != 0 }

func usePermitGit(context.Context, *exec.Cmd) error { return nil }

func tempEnv(dir string) []string { return []string{"TMPDIR=" + dir, "GOTMPDIR=" + dir} }

func gitDirectoryArgs(dir string) []string { return []string{"--no-pager", "-C", dir} }
