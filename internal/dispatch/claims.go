package dispatch

import (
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

// MergeHold names the active leased merge run holding a repository, so an item's wait can
// name the item whose merge is running (SPEC §4.9, §1.3 K7).
type MergeHold struct {
	DossierID domain.ID
	RunID     domain.ID
	RepoID    domain.ID
}

// activeMergeRunIDs returns the set of leased merge run IDs that have not ended. A queued run
// (LeaseEpoch == 0) or an ended run (succeeded, failed, cancelled, lease_lost, outcome_unknown)
// is never active here even if a PathClaim row has not yet been released.
func activeMergeRunIDs(allRuns []domain.Run) map[domain.ID]bool {
	out := make(map[domain.ID]bool, len(allRuns))
	for _, r := range allRuns {
		if r.Role == domain.RunMerge && r.LeaseEpoch > 0 && r.EndedAt == nil {
			out[r.ID] = true
		}
	}
	return out
}

// ActiveRepoMerge reports the active leased merge run holding any of dossier's target
// repositories, if one is running (SPEC §4.9). PullLease uses it to allow at most one merge
// run per repository at a time; the wait projection uses the same function to name the item
// whose merge is running (SPEC §1.3 K7).
func ActiveRepoMerge(dossier domain.Dossier, runID domain.ID, allClaims []domain.PathClaim, allRuns []domain.Run) *MergeHold {
	activeMerge := activeMergeRunIDs(allRuns)
	for _, target := range dossier.RepoTargets {
		for _, claim := range allClaims {
			if claim.ReleasedAt != nil || claim.RepoID != target.RepoID || claim.RunID == runID || !activeMerge[claim.RunID] {
				continue
			}
			return &MergeHold{DossierID: claim.DossierID, RunID: claim.RunID, RepoID: claim.RepoID}
		}
	}
	return nil
}
