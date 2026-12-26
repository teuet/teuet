//go:build !windows

package nodeagent

import "os"

func makeDirectoryReadOnly(path string) error { return os.Chmod(path, 0o500) }
