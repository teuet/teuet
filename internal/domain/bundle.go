package domain

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"unicode"
)

// Limits of one bundle, counted over the plain content of its files.
const (
	MaxBundleFiles = 200
	MaxBundleBytes = 64 << 20
)

// BundleFile is one file of a bundle (SPEC §2.3). SHA256 is the hash of the plain content,
// ArtifactSHA256 the content address of the stored file.
type BundleFile struct {
	Path           string `json:"path"`
	Size           int64  `json:"size"`
	SHA256         Hash   `json:"sha256"`
	ArtifactSHA256 Hash   `json:"artifact_sha256"`
}

// ErrEmptyBundle refuses a bundle without files.
var ErrEmptyBundle = errors.New("a bundle needs at least one file")

// BundleManifest returns the canonical content of the manifest artifact: its frame and the
// JSON of the list sorted by path.
func BundleManifest(files []BundleFile) ([]byte, error) {
	if len(files) == 0 {
		return nil, ErrEmptyBundle
	}
	sorted := slices.SortedFunc(slices.Values(files), func(a, b BundleFile) int { return cmp.Compare(a.Path, b.Path) })
	for i, f := range sorted {
		if !validBundlePath(f.Path) {
			return nil, fmt.Errorf("bundle path %q is not a clean relative path", f.Path)
		}
		if i > 0 && sorted[i-1].Path == f.Path {
			return nil, fmt.Errorf("bundle path %q is listed twice", f.Path)
		}
	}
	list, err := json.Marshal(sorted)
	if err != nil {
		return nil, err
	}
	return append([]byte(ArtifactBundle+"\x001\x00"), list...), nil
}

// BundleHash returns the content address of the manifest, which names the whole bundle.
func BundleHash(files []BundleFile) (Hash, error) {
	manifest, err := BundleManifest(files)
	if err != nil {
		return "", err
	}
	return SHA256Hex(manifest), nil
}

// validBundlePath relies on fs.ValidPath for absolute, unclean, ".." and non-UTF-8 paths.
func validBundlePath(p string) bool {
	return p != "." && fs.ValidPath(p) && !strings.Contains(p, `\`) && !strings.ContainsFunc(p, unicode.IsControl)
}
