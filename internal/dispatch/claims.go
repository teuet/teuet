package dispatch

import (
	"cmp"
	"path"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// normalizePath canonicalizes a repository-relative path for path claims.
// Empty string, ".", "/", or "*" represents the whole repository.
func normalizePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, "\\", "/")
	cleaned := path.Clean(trimmed)
	cleaned = strings.TrimPrefix(cleaned, "/")
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." || cleaned == "" || cleaned == "*" || cleaned == "**" {
		return ""
	}
	return cleaned
}

// normalizePaths returns a sorted, deduplicated list of normalized paths.
// An empty slice means the whole repository is claimed (SPEC §4.9).
func normalizePaths(paths []string) []string {
	if len(paths) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		n := normalizePath(p)
		if n == "" {
			// Any whole-repo entry collapses the entire claim to whole-repo.
			return []string{}
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// covers reports whether p is dir or below it. Both are normalized, and "" is the whole repository.
func covers(dir, p string) bool {
	return dir == "" || p == dir || strings.HasPrefix(p, dir+"/")
}

// SharedPath returns the first path that a and b have in common, or "". A directory covers what is
// below it, and the narrower path is the one returned.
func SharedPath(a, b []string) string {
	others := make([]string, len(b))
	for i, q := range b {
		others[i] = normalizePath(q)
	}
	for _, p := range a {
		p = normalizePath(p)
		for _, q := range others {
			if covers(p, q) {
				return cmp.Or(q, "the whole repository")
			}
			if covers(q, p) {
				return p
			}
		}
	}
	return ""
}

// MergeRunIDs returns the set of run IDs with role merge, so a rework worker's path claim can
// skip inheriting the narrow paths an earlier merge run claimed for the same dossier (SPEC §4.9):
// a merge's delivered-paths claim describes what that one delivery touched, not what the dossier
// may touch next.
func MergeRunIDs(runs []domain.Run) map[domain.ID]bool {
	out := make(map[domain.ID]bool, len(runs))
	for _, r := range runs {
		if r.Role == domain.RunMerge {
			out[r.ID] = true
		}
	}
	return out
}

// predictedPaths derives the deterministic path set for (dossier, target) from target.PathsHint
// and any prior non-empty worker path claims recorded for that dossier in the same repository
// (SPEC §4.9). An empty PathsHint claims the whole repository ([]string{}). A merge run with
// known changed paths claims exactly those instead: the delivery touches nothing else, however
// broad the hint has grown. Claims held by merge runs (mergeRunIDs) are never inherited: a rework
// claim starts from the hint again, not from what an earlier merge happened to deliver.
func predictedPaths(dossierID domain.ID, target domain.RepoTarget, allClaims []domain.PathClaim, changed []string, mergeRunIDs map[domain.ID]bool) []string {
	if len(changed) > 0 {
		return normalizePaths(changed)
	}
	hint := normalizePaths(target.PathsHint)
	if len(hint) == 0 {
		return []string{}
	}
	combined := hint
	for _, c := range allClaims {
		if c.DossierID != dossierID || c.RepoID != target.RepoID || mergeRunIDs[c.RunID] {
			continue
		}
		// Historical whole-repository claims keep the current hint.
		for _, p := range c.Paths {
			n := normalizePath(p)
			if n != "" {
				combined = append(combined, n)
			}
		}
	}
	slices.Sort(combined)
	return slices.Compact(combined)
}

// mergeOwners tracks the item holding each repository for this pass (§4.9).
// Ignore claims left behind by ended runs.
func mergeOwners(claims []domain.PathClaim, runs []domain.Run) map[domain.ID]domain.ID {
	active := map[domain.ID]bool{}
	for _, r := range runs {
		if r.Role == domain.RunMerge && r.LeaseEpoch > 0 && r.EndedAt == nil {
			active[r.ID] = true
		}
	}
	owners := map[domain.ID]domain.ID{}
	for _, c := range claims {
		if c.ReleasedAt == nil && active[c.RunID] {
			owners[c.RepoID] = c.DossierID
		}
	}
	return owners
}
