package merge

import (
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// validRef rejects empty names and names that Git treats as revisions or options.
// The runner never shells out, but adapters receive these strings as Git arguments.
func validRef(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".lock") {
		return false
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.Contains(ref, "//") {
		return false
	}
	for _, r := range ref {
		switch {
		case r < 0x20 || r == 0x7f:
			return false
		case strings.ContainsRune(" \t\\^~:?*[", r):
			return false
		}
	}
	return true
}

// RepositoryTarget qualifies a protected ref for a multi-repository operation ID.
func RepositoryTarget(repoID domain.ID, ref string) string {
	return string(repoID) + ":" + ref
}
