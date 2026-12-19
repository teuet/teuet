package dispatch

import (
	"path"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// normalizePath canonicalizes a repository-relative path for deterministic overlap checks.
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

func isGlob(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

func globBasePrefix(pattern string) string {
	idx := strings.IndexAny(pattern, "*?[")
	prefix := pattern[:idx]
	if slash := strings.LastIndex(prefix, "/"); slash >= 0 {
		return prefix[:slash]
	}
	return ""
}

func singlePathOverlaps(a, b string) bool {
	aGlob, bGlob := isGlob(a), isGlob(b)
	switch {
	case aGlob && bGlob:
		// Glob pairs conservatively overlap when their literal prefixes overlap.
		a, b = globBasePrefix(a), globBasePrefix(b)
	case aGlob || bGlob:
		if bGlob {
			a, b = b, a
		}
		if matched, err := path.Match(a, b); err == nil && matched {
			return true
		}
		a = globBasePrefix(a)
	}
	return a == "" || b == "" || a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// overlappingPaths finds the first pair of normalized paths in a and b that intersect (SPEC §4.9),
// naming the more specific (longer) one; "" names a whole-repository claim. ok is false when the
// sets are disjoint.
func overlappingPaths(a, b []string) (path string, ok bool) {
	na := normalizePaths(a)
	nb := normalizePaths(b)
	if len(na) == 0 || len(nb) == 0 {
		return "", true
	}
	for _, pa := range na {
		for _, pb := range nb {
			if singlePathOverlaps(pa, pb) {
				if len(pa) >= len(pb) {
					return pa, true
				}
				return pb, true
			}
		}
	}
	return "", false
}

// pathsOverlap reports whether two path sets in the same repository intersect (SPEC §4.9).
// An empty slice claims the whole repository and therefore overlaps with any other claim in that repo.
func pathsOverlap(a, b []string) bool {
	_, ok := overlappingPaths(a, b)
	return ok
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

// PathConflict names the active claim that blocks leasing a write run, so a dossier's wait can
// say which other dossier and path it is held on (SPEC §4.9, §1.3 K7).
type PathConflict struct {
	DossierID domain.ID
	RunID     domain.ID
	Path      string
}

// activeMergeRunIDs returns the set of run IDs with role merge that have not ended. A run whose
// outcome ended it — succeeded, failed, cancelled, or lease_lost — is never active here even if
// its PathClaim row has not yet been released: the claim release is expected to follow in the
// same transaction (SPEC §1.3 K3), but a merge's wait must not depend on that ordering.
func activeMergeRunIDs(allRuns []domain.Run) map[domain.ID]bool {
	out := make(map[domain.ID]bool, len(allRuns))
	for _, r := range allRuns {
		if r.Role == domain.RunMerge && r.EndedAt == nil {
			out[r.ID] = true
		}
	}
	return out
}

// ActivePathConflict reports the active PathClaim held by another ACTIVE MERGE run that would
// intersect leasing a merge run for dossier, if any (SPEC §4.9). PullLease uses it to order
// merge runs; the merge wait projection uses the same function to explain the wait, so the
// explanation cannot drift from the actual rule (SPEC §1.3 K7). Only claims held by another
// running merge serialize a merge: a worker's predicted (often whole-repository) claim is a
// guess made against an isolated worktree, and reviewer/verifier claims never touch main, so
// none of those block a merge lease — only an overlapping merge's exact delivered paths do.
// A claim whose owning run has already ended (any outcome, whether or not its claim row is
// released yet) is never treated as active.
func ActivePathConflict(dossier domain.Dossier, runID domain.ID, allClaims []domain.PathClaim, changed []string, allRuns []domain.Run) *PathConflict {
	mergeRunIDs := MergeRunIDs(allRuns)
	activeMerge := activeMergeRunIDs(allRuns)
	for _, target := range dossier.RepoTargets {
		want := predictedPaths(dossier.ID, target, allClaims, changed, mergeRunIDs)
		for _, claim := range allClaims {
			if claim.ReleasedAt != nil || claim.RepoID != target.RepoID || claim.RunID == runID || !activeMerge[claim.RunID] {
				continue
			}
			if path, ok := overlappingPaths(want, claim.Paths); ok {
				return &PathConflict{DossierID: claim.DossierID, RunID: claim.RunID, Path: path}
			}
		}
	}
	return nil
}

// hasActivePathConflict checks whether leasing a merge run for dossier would intersect any
// claim held by another ACTIVE MERGE run in the same repository (SPEC §4.9).
func hasActivePathConflict(dossier domain.Dossier, runID domain.ID, allClaims []domain.PathClaim, changed []string, allRuns []domain.Run) bool {
	return ActivePathConflict(dossier, runID, allClaims, changed, allRuns) != nil
}
