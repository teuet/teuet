package runtimecli

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
)

// InstructionSurfaceDigest stats the files under each candidate root — never reading their
// contents — and returns a stable digest over their paths, sizes, and modification times,
// plus the sorted list of files found, for an adapter's optional handshake report of the
// node owner's user-level instruction surface (global instructions, memory, skills, hooks,
// MCP config) it would load outside the current project (SPEC §12.2, dossier
// id-CL3YPEOZX3ADR7KV5NA67HHPIN). A root that does not exist, or is unreadable, is skipped
// silently: a node without that vendor's personal config reports an empty surface, not an
// error. roots may name files or directories; a directory's files are included recursively.
func InstructionSurfaceDigest(roots []string) (digest string, files []string) {
	var entries []string
	for _, root := range roots {
		root = filepath.Clean(root)
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			info, infoErr := d.Info()
			if infoErr != nil {
				return nil
			}
			files = append(files, path)
			entries = append(entries, fmt.Sprintf("%s\x00%d\x00%d", path, info.Size(), info.ModTime().UnixNano()))
			return nil
		})
	}
	if len(entries) == 0 {
		return "", nil
	}
	sort.Strings(entries)
	sort.Strings(files)
	h := sha256.New()
	for _, e := range entries {
		h.Write([]byte(e))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), files
}
