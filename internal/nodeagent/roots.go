package nodeagent

import (
	"os"
	"path/filepath"
)

// RootProcess identifies a process holding a node-owned path.
type RootProcess struct {
	PID  int    `json:"pid"`
	Path string `json:"path"`
}

// RootReport describes node-owned disk usage and processes. Unavailable fields carry a reason.
type RootReport struct {
	Bytes       map[string]int64 `json:"bytes"`
	Processes   []RootProcess    `json:"processes"`
	Unavailable string           `json:"unavailable,omitempty"`
}

// InspectRoots reports apparent file bytes without following symlinks and processes under roots.
func InspectRoots(roots ...string) RootReport {
	r := RootReport{Bytes: make(map[string]int64)}
	for _, root := range roots {
		if root == "" {
			continue
		}
		var size int64
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				size += info.Size()
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			r.Unavailable = err.Error()
		} else {
			r.Bytes[root] = size
		}
	}
	var err error
	r.Processes, err = rootProcesses(roots)
	if err != nil {
		r.Unavailable = err.Error()
	}
	return r
}
