package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

// notFound names the entity and ID a lookup was for: store.ErrNotFound alone reads as
// "record not found", with no hint of what was missing, confusing past the very first
// lookup in a command. Call it right where the ID is still in scope, immediately after
// the lookup that might return it.
func notFound(kind domain.EntityKind, id domain.ID, err error) error {
	if err != nil && errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%s %s not found: %w", kind, id, err)
	}
	return err
}

const shortIDLen = 8

func shortID(id domain.ID) string {
	s := string(id)
	if len(s) <= shortIDLen {
		return s
	}
	return s[len(s)-shortIDLen:]
}

// generatedIDPrefix marks opaque, system-generated IDs (see domain.IDGenerator).
// Node and pool IDs are the only ones a human can choose directly (--id,
// PoolID), never carrying it, so nodeDisplayID is the one place that checks for
// it before shortening: every other entity's ID is always system-generated.
const generatedIDPrefix = "id-"

func nodeDisplayID(id domain.ID) string {
	if !strings.HasPrefix(string(id), generatedIDPrefix) {
		return string(id)
	}
	return shortID(id)
}

func shortHash(h domain.Hash) string {
	s := string(h)
	if len(s) <= 12 {
		return s
	}
	return s[:12]
}

func matchID(kind domain.EntityKind, raw domain.ID, candidates []domain.ID) (domain.ID, error) {
	if raw == "" || len(raw) != shortIDLen {
		return raw, nil
	}
	var matches []domain.ID
	for _, candidate := range candidates {
		if candidate == raw {
			return raw, nil
		}
		if len(candidate) > shortIDLen && shortID(candidate) == string(raw) {
			matches = append(matches, candidate)
		}
	}
	switch len(matches) {
	case 0:
		return raw, nil
	case 1:
		return matches[0], nil
	default:
		slices.Sort(matches)
		return "", fmt.Errorf("ambiguous %s ID %q matches %s; pass the full ID", kind, raw, domain.JoinIDs(matches))
	}
}

// resolveHandle maps a handle (O1.KR2.W3) or alias to its raw ID. Handles are case-insensitive;
// aliases are lowercase. ok is false when raw names neither.
func resolveHandle(ctx context.Context, s *operator, kind domain.EntityKind, raw domain.ID) (domain.ID, bool, error) {
	if raw == "" || strings.HasPrefix(string(raw), generatedIDPrefix) {
		return raw, false, nil
	}
	view, err := s.l0.GoalsView(ctx)
	if err != nil {
		return "", false, err
	}
	want := strings.ToLower(string(raw))
	match := func(id domain.ID, h domain.Handle) (domain.ID, bool) {
		return id, strings.ToLower(h.Handle) == want || (h.Alias != "" && h.Alias == want)
	}
	for _, h := range view.FormerHandles {
		if h.Kind == kind && strings.ToLower(h.Handle) == want {
			return h.ID, true, nil
		}
	}
	for _, o := range slices.Concat(view.Objectives, view.Closed) {
		if kind == domain.EntityObjective {
			if id, ok := match(o.Objective.ID, o.Objective.Handle); ok {
				return id, true, nil
			}
		}
		for _, kr := range o.KeyResults {
			if kind == domain.EntityKeyResult {
				if id, ok := match(kr.KeyResult.ID, kr.KeyResult.Handle); ok {
					return id, true, nil
				}
			}
		}
	}
	if kind == domain.EntityDossier {
		for _, n := range view.DAG {
			if id, ok := match(n.DossierID, domain.Handle{Handle: n.Handle, Alias: n.Alias}); ok {
				return id, true, nil
			}
		}
	}
	return raw, false, nil
}

func resolveID(ctx context.Context, s *operator, kind domain.EntityKind, raw domain.ID) (domain.ID, error) {
	switch kind {
	case domain.EntityObjective, domain.EntityKeyResult, domain.EntityDossier:
		if id, ok, err := resolveHandle(ctx, s, kind, raw); err != nil || ok {
			return id, err
		}
	}
	if raw == "" || len(raw) != shortIDLen {
		return raw, nil
	}
	candidates, err := candidateIDs(ctx, s, kind)
	if err != nil {
		return "", err
	}
	return matchID(kind, raw, candidates)
}

func resolveOptID(ctx context.Context, s *operator, kind domain.EntityKind, raw *domain.ID) (*domain.ID, error) {
	if raw == nil {
		return nil, nil
	}
	resolved, err := resolveID(ctx, s, kind, *raw)
	if err != nil {
		return nil, err
	}
	return &resolved, nil
}

func resolveIDs(ctx context.Context, s *operator, kind domain.EntityKind, raw []domain.ID) ([]domain.ID, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	out := make([]domain.ID, len(raw))
	for i, id := range raw {
		resolved, err := resolveID(ctx, s, kind, id)
		if err != nil {
			return nil, err
		}
		out[i] = resolved
	}
	return out, nil
}

var entityEventKinds = map[domain.EntityKind][]domain.EventKind{
	domain.EntityObjective:   {domain.EventOKREntered},
	domain.EntityKeyResult:   {domain.EventOKREntered},
	domain.EntityDossier:     {domain.EventDossierCreated},
	domain.EntityAsk:         {domain.EventAskOpened},
	domain.EntityVerdict:     {domain.EventVerdictRecorded},
	domain.EntitySteer:       {domain.EventSteerApplied, domain.EventSteerDissentRecorded, domain.EventSteerOverrideNotified},
	domain.EntityConflict:    {domain.EventSteerContested, domain.EventSteerResolved},
	domain.EntityUnclaimed:   {domain.EventUnclaimedDetected},
	domain.EntityFinding:     {domain.EventFindingOpened},
	domain.EntityBlindSample: {domain.EventBlindSampleSelected},
	domain.EntityProposal:    {domain.EventProposalCreated},
	domain.EntityRepository:  {domain.EventRepoRegistered},
	domain.EntityToken:       {domain.EventTokenIssued},
	domain.EntityNode:        {domain.EventNodeRegistered},
	domain.EntityGrant:       {domain.EventGrantCreated},
	domain.EntityMember:      {domain.EventMemberJoined, domain.EventMemberUpdated},
}

func candidateIDs(ctx context.Context, s *operator, kind domain.EntityKind) ([]domain.ID, error) {
	if local, ok := s.l0.(kernel.Service); ok && kind == domain.EntityRepository {
		repos, err := local.Repositories(ctx)
		if err != nil {
			return nil, err
		}
		return domain.OrderedIDs(mapList(repos, func(r domain.Repository) domain.ID { return r.ID })), nil
	}
	kinds := entityEventKinds[kind]
	if len(kinds) == 0 {
		return nil, nil
	}
	rows, err := s.l0.Audit(ctx, store.AuditFilter{Kinds: kinds})
	if err != nil {
		return nil, err
	}
	ids := make([]domain.ID, 0, len(rows))
	for _, row := range rows {
		if row.EntityKind == kind && row.EntityID != "" {
			ids = append(ids, row.EntityID)
		}
	}
	return domain.OrderedIDs(ids), nil
}

func matchRepo(repos []domain.Repository, raw domain.ID) (domain.Repository, error) {
	ids := domain.OrderedIDs(mapList(repos, func(r domain.Repository) domain.ID { return r.ID }))
	resolved, err := matchID(domain.EntityRepository, raw, ids)
	if err != nil {
		return domain.Repository{}, err
	}
	i := slices.IndexFunc(repos, func(r domain.Repository) bool { return r.ID == resolved })
	if i < 0 {
		return domain.Repository{}, fmt.Errorf("repository: %w", store.ErrNotFound)
	}
	return repos[i], nil
}

func inferRepo(ctx context.Context, s *operator, repos []domain.Repository, cwd string) (domain.Repository, error) {
	if cwd != "" {
		if repo, ok := repoContaining(repos, cwd); ok {
			return repo, nil
		}
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil && resolved != cwd {
			if repo, ok := repoContaining(repos, resolved); ok {
				return repo, nil
			}
		}
		if s.git != nil {
			if canonical, err := s.git.Discover(ctx, cwd); err == nil {
				if i := slices.IndexFunc(repos, func(r domain.Repository) bool { return r.Root == canonical }); i >= 0 {
					return repos[i], nil
				}
			}
		}
	}
	return domain.Repository{}, errors.New("no registered repository contains the current directory; pass --repo")
}

func repoContaining(repos []domain.Repository, dir string) (domain.Repository, bool) {
	var best domain.Repository
	bestLen := -1
	for _, r := range repos {
		root := r.Root
		matched := pathWithin(dir, root)
		if !matched {
			if evalRoot, err := filepath.EvalSymlinks(root); err == nil && evalRoot != root {
				matched = pathWithin(dir, evalRoot)
			}
		}
		if matched && len(root) > bestLen {
			best = r
			bestLen = len(root)
		}
	}
	return best, bestLen >= 0
}

// Repository selection requires absolute paths, while node worktree containment accepts relative paths.
func pathWithin(child, parent string) bool {
	if child == "" || parent == "" || !filepath.IsAbs(child) || !filepath.IsAbs(parent) {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func gitCurrentBranch(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "--no-pager", "-C", dir, "symbolic-ref", "--quiet", "HEAD")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool { return strings.HasPrefix(entry, "GIT_") })
	cmd.Env = append(cmd.Env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
	)
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", errors.New("HEAD is detached; pass --ref explicitly")
		}
		return "", fmt.Errorf("detect current Git branch: %w", err)
	}
	ref := strings.TrimSuffix(string(out), "\n")
	if !strings.HasPrefix(ref, "refs/heads/") {
		return "", fmt.Errorf("HEAD does not point to a local branch (%q); pass --ref explicitly", ref)
	}
	return ref, nil
}

// autoVerdictKey identifies one intended verdict. The same arguments retry as the
// same key. A different reason, revision, artifact, or decision is a different request.
// The principal is not hashed: the ledger looks the key up under the calling actor.
func autoVerdictKey(dossierID domain.ID, intentRev domain.Revision, artifact domain.Hash, decision domain.Decision, reason, severity, scenario string, provenance ...string) string {
	fields := append([]string{
		string(dossierID),
		strconv.FormatInt(int64(intentRev), 10),
		string(artifact),
		string(decision),
		reason,
		severity,
		scenario,
	}, provenance...)
	sum := sha256.Sum256([]byte(strings.Join(fields, "\x00")))
	return fmt.Sprintf("auto:%x", sum[:16])
}
