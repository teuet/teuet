package kernel

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/store"
)

// authorizePublish decides, from ledger state alone, whether a protected-ref
// merge may proceed. It performs no Git or filesystem work: the node that ran
// the merge applies the ref under its own permit fence and reports the outcome
// via RecordSideEffect, exactly like every other irreversible side effect
// (SPEC §4.10, §9.7). Keeping the kernel free of filesystem I/O both honors K2
// and lets a node on a different machine than L0 complete the merge.
func (c command) authorizePublish(d domain.Dossier, run domain.Run, req CheckSideEffectRequest) error {
	// Resolve the target repository by identity — the repository whose canonical
	// publication target is req.Target — not by the node's checkout path.
	id, ok, err := c.resolvePublicationRepo(d, run, req.Target)
	if err != nil {
		return err
	}
	if !ok {
		return merge.ErrPushRejected
	}
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(repos, func(repo domain.Repository) bool { return repo.ID == id })
	if idx < 0 {
		return merge.ErrPushRejected
	}
	repo := repos[idx]
	if _, external := repo.ExternalTarget(req.Target); external {
		// This branch is published through its publisher, never merged locally.
		return fmt.Errorf("%w: invalid_merge_target", merge.ErrPushRejected)
	}
	if len(d.RepoTargets) > 1 {
		matches, err := dispatch.DeliveryRuns(c.ctx, c.tx, d)
		if err != nil {
			return err
		}
		published, err := dispatch.PublishedTargets(c.ctx, c.tx, d, matches)
		if err != nil {
			return err
		}
		for _, prior := range d.RepoTargets {
			if prior.RepoID == repo.ID {
				break
			}
			if published[prior.RepoID] == "" {
				return merge.ErrPushRejected
			}
		}
	}
	if reason, err := c.invalidMergeTarget(d, run, req.Target); err != nil {
		return err
	} else if reason != "" {
		return fmt.Errorf("%w: %s", merge.ErrPushRejected, reason)
	}
	return nil
}

// publicationMatch counts canonical matches and reports whether any repository
// could name a protected ref. Only a unique match binds the target to an ID.
func (c command) publicationMatch(d domain.Dossier, run domain.Run, target string, repos []domain.Repository) (id domain.ID, matches int, hasProtectedRef bool, err error) {
	considered, err := c.consideredPublicationRepos(d, run, repos)
	if err != nil {
		return "", 0, false, err
	}
	for _, repo := range considered {
		hasProtectedRef = hasProtectedRef || len(repo.Targets) > 0
		ref, err := dispatch.ProtectedRef(repo, d.ID)
		if err != nil {
			continue
		}
		hasProtectedRef = true
		entry, err := repo.Target(ref)
		if err != nil || entry.PublishTo != "" && len(d.RepoTargets) > 1 {
			continue // an unlisted branch, or a publisher: its contract covers one repository per item
		}
		scoped, err := dispatch.PublicationTarget(c.ctx, c.tx, d, repo, ref)
		if err != nil {
			return "", 0, false, err
		}
		if scoped == target {
			matches++
			id = repo.ID
		}
	}
	if matches != 1 {
		id = ""
	}
	return id, matches, hasProtectedRef, nil
}

// resolvePublicationRepo returns the single repository whose canonical publication
// target is target. Zero or several matches are not a binding.
func (c command) resolvePublicationRepo(d domain.Dossier, run domain.Run, target string) (domain.ID, bool, error) {
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return "", false, err
	}
	id, matched, _, err := c.publicationMatch(d, run, target, repos)
	if err != nil || matched != 1 {
		return "", false, err
	}
	return id, true, nil
}

func (c command) consideredPublicationRepos(d domain.Dossier, run domain.Run, repos []domain.Repository) ([]domain.Repository, error) {
	if len(d.RepoTargets) > 0 {
		var out []domain.Repository
		for _, repo := range repos {
			if slices.ContainsFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return t.RepoID == repo.ID }) {
				out = append(out, repo)
			}
		}
		return out, nil
	}
	if run.NodeID != "" {
		node, err := c.tx.Node(c.ctx, run.NodeID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			var ids []domain.ID
			for _, id := range node.Repos {
				if id != "" && id != "*" {
					ids = append(ids, id)
				}
			}
			if len(ids) == 1 {
				for _, repo := range repos {
					if repo.ID == ids[0] {
						return []domain.Repository{repo}, nil
					}
				}
				return nil, nil
			}
		}
	}
	return repos, nil
}

// invalidMergeTarget rejects a merge target that publication would not accept,
// before a grant or an authorization Ask is written. refs/heads/main with no
// registered repository stays valid: existing grants authorize that name and
// publication reports a missing main branch itself.
func (c command) invalidMergeTarget(d domain.Dossier, run domain.Run, target string) (string, error) {
	repo, suffix, split := strings.Cut(target, ":")
	qualified := split && repo != "" && strings.HasPrefix(suffix, "refs/")
	ref := target
	if qualified {
		ref = suffix
	}
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return "", err
	}
	external := slices.ContainsFunc(repos, func(repo domain.Repository) bool { _, ok := repo.ExternalTarget(target); return ok })
	if !external && (!strings.HasPrefix(ref, "refs/heads/") || domain.IsFleetBranch(ref)) {
		return "invalid_merge_target", nil
	}
	if len(repos) == 0 && len(d.RepoTargets) == 0 {
		if qualified {
			return "invalid_merge_target", nil
		}
		return "", nil
	}
	_, matched, hasProtectedRef, err := c.publicationMatch(d, run, target, repos)
	if err != nil {
		return "", err
	}
	// A name several repositories share is still a grant. Recovery leaves it
	// unbound so one repository cannot prove another one's marker absent.
	if matched > 0 {
		return "", nil
	}
	// No repository could name a ref (main is absent from the recorded tips).
	// Leave that readable rejection to publication instead of refusing the name
	// refs/heads/main here.
	if !hasProtectedRef && target == "refs/heads/main" {
		return "", nil
	}
	return "invalid_merge_target", nil
}
