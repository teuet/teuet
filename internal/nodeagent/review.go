package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
)

// reviewCheckout is what a reviewer needs of one repository of the delivery. dir is its
// directory in the workspace, empty when the delivery has one repository.
type reviewCheckout struct {
	repoID               domain.ID
	root, dir, oid       string
	targetRef, targetOID string
}

// reviewCheckouts resolves every repository of a reviewer lease before anything is prepared.
func (a *agent) reviewCheckouts(ctx context.Context, pull kernel.PullLeaseResult, roots map[domain.ID]string) ([]reviewCheckout, error) {
	several := len(pull.RepoDirs) > 0
	if pull.ReviewArtifact == "" || len(pull.DeliverySHA256s) != max(1, len(pull.RepoDirs)) || len(pull.RepoIDs) > len(pull.DeliverySHA256s) {
		return nil, errors.New("reviewer lease requires one delivered commit for each repository")
	}
	var out []reviewCheckout
	for _, id := range slices.Sorted(maps.Keys(pull.DeliverySHA256s)) {
		digest := pull.DeliverySHA256s[id]
		r := reviewCheckout{repoID: id, root: roots[id], dir: pull.RepoDirs[id]}
		if !several && digest != pull.ReviewArtifact || several && r.dir == "" ||
			len(pull.RepoIDs) > 0 && !slices.Contains(pull.RepoIDs, id) {
			return nil, errors.New("reviewer delivery does not match the leased artifact and repository")
		}
		if a.worktrees == nil || r.root == "" {
			return nil, fmt.Errorf("reviewer checkout unavailable for repository %s", id)
		}
		var err error
		if r.oid, err = a.readCommit(ctx, digest); err != nil {
			return nil, fmt.Errorf("read reviewer delivery commit: %w", err)
		}
		if ref := strings.TrimSpace(pull.BaseRefs[id]); ref != "" {
			if raw, ok := pull.SharedTargets[id]; ok {
				if url, branch, ok := domain.ParseSharedGit(raw); ok {
					oid, _, err := merge.FetchSharedBranch(ctx, r.root, url, branch, ref)
					if err != nil {
						return nil, fmt.Errorf("fetch shared branch: %w", err)
					}
					r.targetRef, r.targetOID = ref, oid
				}
			}
			if r.targetOID == "" {
				if r.targetRef, r.targetOID, err = resolveMergeTarget(ctx, r.root, ref); err != nil {
					return nil, fmt.Errorf("resolve merge target %q: %w", ref, err)
				}
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// prepareReview clones each repository at its delivered commit. Several clones share one
// workspace, and bases then names the commit each delivery starts from, for the prompt.
func (a *agent) prepareReview(ctx context.Context, run domain.Run, reviews []reviewCheckout) (wt Worktree, bases string, err error) {
	var workspace string
	if len(reviews) > 1 {
		if workspace, err = a.workspace(run); err != nil {
			return Worktree{}, "", fmt.Errorf("prepare workspace: %w", err)
		}
		bases = "\nBase commit of each directory:\n"
	}
	for _, r := range reviews {
		if wt, err = a.worktrees.Prepare(ctx, r.root, worktreeOwner(run), run.ID, true, r.oid); err != nil {
			a.stopServingUnprotected(ctx, r.repoID, r.root, err)
			return Worktree{}, "", fmt.Errorf("prepare worktree: %w", err)
		}
		if wt.Path == "" {
			return Worktree{}, "", errors.New("prepared reviewer checkout has no path")
		}
		if workspace != "" {
			dir := filepath.Join(workspace, r.dir)
			if err := os.Rename(wt.Path, dir); err != nil {
				return Worktree{}, "", fmt.Errorf("prepare workspace: %w", err)
			}
			wt.Path = dir
		}
		if r.targetRef != "" {
			if _, err := merge.RunGit(ctx, wt.Path, "update-ref", r.targetRef, r.targetOID); err != nil {
				return Worktree{}, "", fmt.Errorf("create merge target ref %q: %w", r.targetRef, err)
			}
		}
		head, err := merge.RunGit(ctx, wt.Path, "rev-parse", "--verify", "HEAD")
		if err != nil || strings.TrimSpace(head) != r.oid {
			return Worktree{}, "", errors.New("reviewer checkout is not at the leased delivery commit")
		}
		if workspace != "" {
			base := "unavailable: no common commit with the merge target"
			if out, err := merge.RunGit(ctx, wt.Path, "merge-base", "HEAD", r.targetOID); err == nil {
				base = strings.TrimSpace(out)
			}
			if base == r.oid {
				base = "landed: the merge target already contains this commit, so take its changes from its history"
			}
			bases += "- " + r.dir + ": " + base + "\n"
		}
	}
	if workspace != "" {
		wt = Worktree{Path: workspace}
	}
	return wt, bases, nil
}

// worktreeOwner is the item whose worktrees a run belongs to, or the run itself without one.
func worktreeOwner(run domain.Run) domain.ID {
	if run.DossierID != nil {
		return *run.DossierID
	}
	return run.ID
}
