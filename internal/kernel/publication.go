package kernel

import (
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// authorizePublish decides, from ledger state alone, whether a branch
// merge may proceed. It performs no Git or filesystem work: the node that ran
// the merge applies the ref under the lease fence and reports the outcome
// via RecordSideEffect, exactly like every other irreversible side effect
// (SPEC §4.10, §9.7). Keeping the kernel free of filesystem I/O both honors K2
// and lets a node on a different machine than L0 complete the merge.
func (c command) authorizePublish(d domain.Dossier, run domain.Run, req CheckSideEffectRequest) error {
	// Resolve the target repository by identity — the repository whose canonical
	// publication target is req.Target — not by the node's checkout path.
	repo, entry, ok, err := c.resolvePublicationRepo(d, req.Target)
	if err != nil {
		return err
	}
	if !ok {
		return merge.ErrPushRejected
	}
	if _, external := repo.ExternalTarget(req.Target); external {
		// This branch is published through its publisher, never merged locally.
		return fmt.Errorf("%w: invalid_merge_target", merge.ErrPushRejected)
	}
	if req.Publish.PublishTo != entry.PublishTo {
		return merge.ErrTargetChanged
	}
	if req.Publish.CheckedOID != req.Publish.NewOID && slices.ContainsFunc(d.Intent.Acceptance, func(check domain.Check) bool {
		return check.BeforeLanding
	}) {
		return fmt.Errorf("%w: missing before-landing checks for candidate", merge.ErrPushRejected)
	}
	return nil
}

// publicationMatch counts canonical matches and reports whether any repository
// could name a target ref. Only a unique match binds the target to a repository and branch entry.
func (c command) publicationMatch(d domain.Dossier, target string, repos []domain.Repository) (matchedRepo domain.Repository, entry domain.PublicationTarget, matches int, hasProtectedRef bool, err error) {
	for _, repo := range repos {
		if !slices.ContainsFunc(d.RepoTargets, func(t domain.RepoTarget) bool { return t.RepoID == repo.ID }) {
			continue
		}
		hasProtectedRef = hasProtectedRef || len(repo.Targets) > 0
		ref, err := dispatch.ProtectedRef(repo, d)
		if err != nil {
			continue
		}
		hasProtectedRef = true
		branch, err := repo.Target(ref)
		if err != nil {
			continue // an unlisted branch
		}
		scoped, err := dispatch.PublicationTarget(c.ctx, c.tx, d, repo, ref)
		if err != nil {
			return domain.Repository{}, domain.PublicationTarget{}, 0, false, err
		}
		if scoped == target {
			matches++
			matchedRepo, entry = repo, branch
		}
	}
	if matches != 1 {
		return domain.Repository{}, domain.PublicationTarget{}, matches, hasProtectedRef, nil
	}
	return matchedRepo, entry, matches, hasProtectedRef, nil
}

// earlierNotLanded reports whether a repository before the one that target names still has to land.
func (c command) earlierNotLanded(d domain.Dossier, target string) (bool, error) {
	landed, err := dispatch.Landed(c.ctx, c.tx, d)
	if err != nil || len(d.RepoTargets) <= 1 {
		return false, err
	}
	repo, _, _, err := c.resolvePublicationRepo(d, target)
	for _, prior := range d.RepoTargets {
		if err != nil || prior.RepoID == repo.ID {
			break
		}
		if _, done := landed[prior.RepoID]; !done {
			return true, nil
		}
	}
	return false, err
}

// resolvePublicationRepo returns the unique repository and branch entry for a canonical target.
func (c command) resolvePublicationRepo(d domain.Dossier, target string) (domain.Repository, domain.PublicationTarget, bool, error) {
	repos, err := c.tx.Repositories(c.ctx)
	if err != nil {
		return domain.Repository{}, domain.PublicationTarget{}, false, err
	}
	repo, entry, matched, _, err := c.publicationMatch(d, target, repos)
	return repo, entry, matched == 1, err
}

// invalidMergeTarget rejects a merge target that publication would not accept,
// before a grant or an authorization Ask is written. An item without a repository
// has none; publication reports a missing main branch itself.
func (c command) invalidMergeTarget(d domain.Dossier, target string) (string, error) {
	if len(d.RepoTargets) == 0 {
		return "invalid_merge_target", nil
	}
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
	_, _, matched, hasProtectedRef, err := c.publicationMatch(d, target, repos)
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
