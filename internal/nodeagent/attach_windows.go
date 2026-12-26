package nodeagent

import (
	"os"
	"path/filepath"
)

// Root opens the stream with delete sharing so the node can retire it while a follower drains it.
func openRunStreamReader(path string) (*os.File, error) {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Open(filepath.Base(path))
}
