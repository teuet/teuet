package audit

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ScanTrackedFilesForNames walks the tracked files of the git repository at root and
// returns the repo-relative paths of files whose content contains any of names,
// case-insensitively. Blank names are ignored. It never fails on a path git lists but no
// longer has on disk (a stale index entry): that file is just skipped. Both
// TestNameDenylistGuard subtests call this, so the guard it backs and the test proving
// the guard works share one scan (AGENTS.md: "Set TEUET_NAME_DENYLIST_FILE ... to check
// tracked files for private names").
func ScanTrackedFilesForNames(root string, names []string) ([]string, error) {
	var needles []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			needles = append(needles, strings.ToLower(name))
		}
	}
	if len(needles) == 0 {
		return nil, nil
	}
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	files, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var hits []string
	for _, file := range bytes.Split(files, []byte{0}) {
		if len(file) == 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, string(file)))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		content := strings.ToLower(string(data))
		for _, needle := range needles {
			if strings.Contains(content, needle) {
				hits = append(hits, string(file))
				break
			}
		}
	}
	return hits, nil
}
