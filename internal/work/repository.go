package work

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var externalRoot = regexp.MustCompile(`^` + domain.ExternalRootPrefix + `[A-Za-z0-9][A-Za-z0-9._-]*$`)

type processor struct {
	ids domain.IDGenerator
}

func (p processor) RegisterWithOptions(ctx context.Context, tx store.Tx, actor domain.Principal, req RegisterRequest, now time.Time) (domain.Repository, error) {
	if actor.Kind != domain.PrincipalHuman || actor.ID == "" {
		return domain.Repository{}, fmt.Errorf("repository registration requires a local human")
	}
	// The observer has already discovered the canonical checkout. L0 does
	// not resolve symlinks or run Git during the transaction.
	external := externalRoot.MatchString(req.Root)
	if !external && !filepath.IsAbs(req.Root) || filepath.Clean(req.Root) != req.Root || strings.ContainsRune(req.Root, 0) {
		return domain.Repository{}, fmt.Errorf("repository root must be a canonical local path or external:<name>")
	}
	specifiers := 0
	if req.All {
		specifiers++
	}
	if req.Since != nil {
		specifiers++
	}
	if req.SinceDuration != nil {
		specifiers++
	}
	if specifiers > 1 {
		return domain.Repository{}, fmt.Errorf("retro-registration options --since and --all are mutually exclusive")
	}
	if req.SinceDuration != nil && *req.SinceDuration < 0 {
		return domain.Repository{}, fmt.Errorf("retro-registration window duration must be nonnegative")
	}
	if req.Since != nil && req.Since.IsZero() {
		return domain.Repository{}, fmt.Errorf("retro-registration window timestamp must not be zero")
	}
	repos, err := tx.Repositories(ctx)
	if err != nil {
		return domain.Repository{}, err
	}
	for _, repo := range repos {
		if repo.Root == req.Root {
			return repo, nil
		}
	}

	now = domain.UTC(now)
	var retroSince *time.Time
	switch {
	case req.All || external:
		retroSince = nil
	case req.Since != nil:
		t := domain.UTC(*req.Since)
		retroSince = &t
	case req.SinceDuration != nil:
		t := domain.UTC(now.Add(-*req.SinceDuration))
		retroSince = &t
	default:
		t := domain.UTC(now.Add(-UnclaimedTTL))
		retroSince = &t
	}
	repo := domain.Repository{
		ID: p.ids.NewID(), Root: req.Root, Rev: 1, RegisteredAt: now, RetroSince: retroSince,
		RefTips: []domain.GitTip{}, Bindings: []domain.RefBinding{},
	}
	if err := tx.InsertRepository(ctx, repo, p.event(actor, now, domain.EventRepoRegistered, domain.EntityRepository, repo.ID)); err != nil {
		return domain.Repository{}, err
	}
	return repo, nil
}

func (p processor) Bind(ctx context.Context, tx store.Tx, actor domain.Principal, req BindRequest, now time.Time) (domain.Repository, error) {
	if actor.Kind != domain.PrincipalHuman || actor.ID == "" {
		return domain.Repository{}, fmt.Errorf("ref binding requires a local human")
	}
	if !localRef(req.Ref) || (req.BaseOID != "" && !domain.ValidOID(req.BaseOID)) {
		return domain.Repository{}, fmt.Errorf("binding requires a local ref and a valid anchor")
	}
	repo, err := tx.Repository(ctx, req.RepoID)
	if err != nil {
		return domain.Repository{}, err
	}
	if repo.Rev != req.RepoRev {
		return domain.Repository{}, fmt.Errorf("stale repository revision: %w", store.ErrConflict)
	}
	dossier, err := tx.Dossier(ctx, req.DossierID)
	if err != nil {
		return domain.Repository{}, err
	}
	if dossier.Rev != req.BaseRev {
		return domain.Repository{}, store.StaleRevision(dossier.ID, dossier.Rev)
	}
	if domain.TerminalState(dossier.State) {
		return domain.Repository{}, fmt.Errorf("cannot bind a terminal dossier: %w", store.ErrConflict)
	}

	now = domain.UTC(now)
	bindings := slices.Clone(repo.Bindings)
	binding := domain.RefBinding{
		Ref: req.Ref, BaseOID: req.BaseOID, DossierID: dossier.ID, IntentRev: dossier.Intent.Rev, BoundAt: now,
	}
	i := slices.IndexFunc(bindings, func(b domain.RefBinding) bool { return b.Ref == req.Ref })
	if i == -1 {
		bindings = append(bindings, binding)
	} else {
		current := bindings[i]
		if !current.Suspended() && current.BaseOID == binding.BaseOID && current.DossierID == binding.DossierID && current.IntentRev == binding.IntentRev {
			return repo, nil
		}
		if current.DossierID != dossier.ID {
			holder, err := tx.Dossier(ctx, current.DossierID)
			if err != nil {
				return domain.Repository{}, err
			}
			if !domain.TerminalState(holder.State) {
				return domain.Repository{}, fmt.Errorf("branch %s is bound to item %s, which is still open; to land another item on it, name the branch in its repo target: %w", req.Ref, holder.ID, store.ErrConflict)
			}
		}
		bindings[i] = binding
	}
	slices.SortFunc(bindings, func(a, b domain.RefBinding) int { return strings.Compare(a.Ref, b.Ref) })
	repo.Bindings = bindings
	repo.Rev++
	event := p.event(actor, now, domain.EventRepoBound, domain.EntityRepository, repo.ID)
	event.DossierID = &dossier.ID
	if err := tx.UpdateRepository(ctx, req.RepoRev, repo, event); err != nil {
		return domain.Repository{}, err
	}
	return repo, nil
}

func localRef(ref string) bool {
	if ref == "HEAD" {
		return true
	}
	if !strings.HasPrefix(ref, "refs/heads/") || strings.HasSuffix(ref, ".") ||
		strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.ContainsAny(ref, " ~^:?*[\\") {
		return false
	}
	for part := range strings.SplitSeq(ref, "/") {
		if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return strings.IndexFunc(ref, func(r rune) bool { return r < ' ' || r == 0x7f }) == -1
}

func (p processor) event(actor domain.Principal, at time.Time, kind domain.EventKind, entity domain.EntityKind, id domain.ID) domain.AuditRow {
	return domain.AuditRow{
		EventID: p.ids.NewID(), Kind: kind, EntityKind: entity, EntityID: id, Actor: actor, At: at,
	}
}

func kernelActor() domain.Principal {
	return domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}
}
