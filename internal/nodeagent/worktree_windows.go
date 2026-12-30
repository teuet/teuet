package nodeagent

import (
	"path/filepath"
	"strings"
)

func worktreePathKey(path string) string { return strings.ToLower(filepath.ToSlash(path)) }

// An isolated clone can persist its settings without changing the user's config.
// Windows cannot infer executable bits from the filesystem. The index retains them.
var scratchConfig = []string{"-c", "core.autocrlf=false", "-c", "core.longpaths=true", "-c", "core.fileMode=false"}
var cloneConfig = append([]string{"-c", "maintenance.auto=false"}, scratchConfig...)

// Windows decides by access lists, which only a write can test.
func checkWritable(string) error { return nil }
