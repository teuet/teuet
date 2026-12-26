//go:build !windows

package nodeagent

import "os"

func openRunStreamReader(path string) (*os.File, error) { return os.Open(path) }
