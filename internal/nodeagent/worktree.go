package nodeagent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

type gitWorktreeManager struct {
	baseDir string

	mu             sync.Mutex
	baseOID        map[string]string
	blockedRemoval map[string]bool
}

type copyWorkspaceKey struct{}

// Stock bundled adapters disable their own permission gates and rely on host
// isolation outside the adapter; custom commands and wrappers can confine the
// CLI more narrowly than the node and keep private object copies.
func workspaceContext(ctx context.Context, spec RuntimeSpec) context.Context {
	if len(spec.Args) == 0 {
		if spec.Command == "" {
			return ctx
		}
		switch filepath.Base(spec.Command) {
		case "teuet-runtime-claude", "teuet-runtime-codex", "teuet-runtime-agy", "teuet-runtime-grok":
			return ctx
		}
	}
	return context.WithValue(ctx, copyWorkspaceKey{}, true)
}

// NewGitWorktreeManager constructs a local Git worktree manager that isolates worker/reviewer
// sandboxes under baseDir without contacting any remote (SPEC §9.4, §9.6).
func NewGitWorktreeManager(baseDir string) WorktreeManager {
	return &gitWorktreeManager{
		baseDir: baseDir,
		baseOID: make(map[string]string),
	}
}

// worktreeDir is the deterministic path Prepare and resume both use for one dossier, run,
// and repository: dossierID and runID alone decide it (SPEC K2), so a node can recompute it
// from the ledger's IDs without L0 ever learning the node-local base directory.
func worktreeDir(absBase, absRepo string, dossierID, runID domain.ID) string {
	return filepath.Join(absBase, domain.FleetPathSegment(string(dossierID)), domain.FleetPathSegment(string(runID)),
		fmt.Sprintf("%x", sha256.Sum256([]byte(worktreePathKey(absRepo)))))
}

// resume reports whether the worktree a predecessor run prepared for dossierID is still
// present on this node, and if so returns it ready to reuse in place (no clone, no
// checkout): the adapter session being resumed is tied to that working directory, so a
// fresh worktree would not let it resume anything. The clone has no remote and may predate
// the target's current commit, so resume fetches baseRef's objects from repoRoot without
// touching refs, index or files. When targetCommit is set (a check failed on the merged
// code), it also updates the worktree's targetRef (never HEAD or repoRoot) and verifies
// targetCommit is present. False means the directory was reclaimed, never existed here,
// or could not fetch the target; the caller falls back to a fresh Prepare (SPEC §8.7).
func (m *gitWorktreeManager) resume(ctx context.Context, repoRoot string, dossierID, priorRunID domain.ID, baseRef, targetRef, targetCommit, sharedURL, sharedBranch string) (Worktree, bool) {
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return Worktree{}, false
	}
	baseDir := m.baseDir
	if baseDir == "" {
		baseDir = filepath.Join(absRepo, ".teuet-worktrees")
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return Worktree{}, false
	}
	wtDir := worktreeDir(absBase, absRepo, dossierID, priorRunID)
	if info, err := os.Stat(wtDir); err != nil || !info.IsDir() {
		return Worktree{}, false
	}
	commonRaw, err := merge.RunGit(ctx, wtDir, "rev-parse", "--git-common-dir")
	if err != nil {
		return Worktree{}, false
	}
	commonDir := strings.TrimSpace(commonRaw)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(wtDir, commonDir)
	}
	if ctx.Value(copyWorkspaceKey{}) != nil {
		if err := merge.PrivatizeWorkspace(ctx, commonDir); err != nil {
			return Worktree{}, false
		}
	}
	var branch string
	if ref, err := merge.RunGit(ctx, wtDir, "symbolic-ref", "--quiet", "HEAD"); err == nil {
		branch = strings.TrimPrefix(strings.TrimSpace(ref), "refs/heads/")
	}
	if err := ensureWorktreeTarget(ctx, absRepo, wtDir, branch, baseRef, targetRef, targetCommit, sharedURL, sharedBranch); err != nil {
		return Worktree{}, false
	}
	return Worktree{Path: filepath.ToSlash(wtDir), CommonGitDir: filepath.ToSlash(commonDir), Branch: branch}, true
}

// ensureWorktreeTarget fetches sourceRef into wtDir. When targetCommit is set (a check
// failed on the merged code), it also updates targetRef inside wtDir (never HEAD, fleet
// branches, or any ref in absRepo), fetches directly from the shared remote when one is
// configured so absRepo stays untouched, and verifies targetCommit is present as an object.
func ensureWorktreeTarget(ctx context.Context, absRepo, wtDir, headBranch, sourceRef, targetRef, targetCommit, sharedURL, sharedBranch string) error {
	source := cmp.Or(strings.TrimSpace(sourceRef), "HEAD")
	targetRef = strings.TrimSpace(targetRef)
	targetCommit = strings.TrimSpace(targetCommit)
	updateRef := ""
	if targetCommit != "" && strings.HasPrefix(targetRef, "refs/heads/") &&
		targetRef != "refs/heads/"+headBranch && !merge.IsFleetBranch(targetRef) {
		updateRef = targetRef
	}
	if targetCommit != "" && sharedURL != "" && sharedBranch != "" {
		if err := merge.FetchSharedInto(ctx, wtDir, sharedURL, sharedBranch, updateRef); err != nil {
			return err
		}
	} else {
		refspec := source
		if updateRef != "" {
			refspec = "+" + source + ":" + updateRef
		}
		if _, err := merge.RunGit(ctx, wtDir, "fetch", "--no-tags", "--no-write-fetch-head", "--", absRepo, refspec); err != nil {
			return err
		}
	}
	if targetCommit == "" {
		return nil
	}
	if _, err := merge.RunGit(ctx, wtDir, "cat-file", "-e", targetCommit+"^{commit}"); err == nil {
		return nil
	}
	if _, err := merge.RunGit(ctx, wtDir, "fetch", "--no-tags", "--no-write-fetch-head",
		"--upload-pack=git -c uploadpack.allowAnySHA1InWant=true upload-pack", "--", absRepo, targetCommit); err == nil {
		if _, err := merge.RunGit(ctx, wtDir, "cat-file", "-e", targetCommit+"^{commit}"); err == nil {
			return nil
		}
	}
	if sharedURL != "" {
		_ = merge.FetchSharedInto(ctx, wtDir, sharedURL, targetCommit, "")
	}
	_, err := merge.RunGit(ctx, wtDir, "cat-file", "-e", targetCommit+"^{commit}")
	return err
}

func (m *gitWorktreeManager) Prepare(ctx context.Context, repoRoot string, dossierID, runID domain.ID, readOnly bool, baseRef string) (Worktree, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return Worktree{}, errors.New("repository root is required")
	}
	if strings.TrimSpace(string(dossierID)) == "" || strings.TrimSpace(string(runID)) == "" {
		return Worktree{}, errors.New("dossier id and run id are required")
	}
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return Worktree{}, err
	}
	baseDir := m.baseDir
	if baseDir == "" {
		baseDir = filepath.Join(absRepo, ".teuet-worktrees")
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return Worktree{}, err
	}
	if err := os.MkdirAll(absBase, 0o700); err != nil {
		return Worktree{}, fmt.Errorf("create worktree base directory: %w", err)
	}
	if err := cas.RestrictAccess(absBase); err != nil {
		return Worktree{}, err
	}

	// A worktree based on the dossier's merge target can fast-forward that target.
	resolveFrom := cmp.Or(strings.TrimSpace(baseRef), "HEAD")
	baseOID, err := merge.RunGit(ctx, absRepo, "rev-parse", "--verify", "--end-of-options", resolveFrom)
	if err != nil {
		return Worktree{}, fmt.Errorf("resolve repository base ref %q: %w", resolveFrom, err)
	}

	wtDir := worktreeDir(absBase, absRepo, dossierID, runID)
	if !pathWithinDir(wtDir, absBase) {
		return Worktree{}, errors.New("worktree path escapes base directory")
	}
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o700); err != nil {
		return Worktree{}, fmt.Errorf("create worktree parent directory: %w", err)
	}

	if err := merge.ProtectRepository(ctx, absRepo); err != nil {
		return Worktree{}, fmt.Errorf("protect repository refs: %w", err)
	}
	if err := cloneWorkspace(ctx, absRepo, wtDir); err != nil {
		return Worktree{}, fmt.Errorf("clone isolated workspace: %w", err)
	}
	var branch string
	if readOnly {
		if _, err := merge.RunGit(ctx, wtDir, "checkout", "--detach", strings.TrimSpace(baseOID), "--"); err != nil {
			return Worktree{}, fmt.Errorf("checkout isolated workspace: %w", err)
		}
	} else {
		branch = fleetBranch(dossierID, runID)
		if !merge.IsFleetBranch(branch) {
			return Worktree{}, fmt.Errorf("invalid worker branch %q", branch)
		}
		if _, err := merge.RunGit(ctx, wtDir, "checkout", "-b", branch, strings.TrimSpace(baseOID), "--"); err != nil {
			return Worktree{}, fmt.Errorf("checkout worker branch: %w", err)
		}
		// Preflight verify branch inside the prepared worktree before spawn.
		actualRef, err := merge.RunGit(ctx, wtDir, "symbolic-ref", "--quiet", "HEAD")
		if err != nil || strings.TrimSpace(actualRef) != "refs/heads/"+branch {
			return Worktree{}, fmt.Errorf("worktree HEAD %q does not match expected branch %q", actualRef, branch)
		}
	}

	commonRaw, err := merge.RunGit(ctx, wtDir, "rev-parse", "--git-common-dir")
	if err != nil {
		return Worktree{}, fmt.Errorf("resolve git common dir: %w", err)
	}
	commonDir := strings.TrimSpace(commonRaw)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(wtDir, commonDir)
	}

	m.mu.Lock()
	m.baseOID[worktreePathKey(wtDir)] = strings.TrimSpace(baseOID)
	m.mu.Unlock()
	return Worktree{Path: filepath.ToSlash(wtDir), CommonGitDir: filepath.ToSlash(commonDir), Branch: branch}, nil
}

// releaseVerifierWorktree removes an isolated checkout once its revoked lease unwinds.
func (a *agent) releaseVerifierWorktree(ctx context.Context, path string) {
	if ctx.Err() != nil {
		a.discardVerifierWorktree(path)
	}
}

func (a *agent) discardVerifierWorktree(path string) {
	if m, ok := a.worktrees.(*gitWorktreeManager); ok {
		if err := removeTree(path); err != nil {
			log.Printf("nodeagent: discard verifier checkout %s: %v", filepath.ToSlash(path), filepath.ToSlash(err.Error()))
		}
		m.mu.Lock()
		delete(m.baseOID, worktreePathKey(path))
		m.mu.Unlock()
	}
}

// dossierDirs lists the dossiers that currently own worktrees under the base directory.
func (m *gitWorktreeManager) dossierDirs() []domain.ID {
	entries, _ := os.ReadDir(m.baseDir)
	var ids []domain.ID
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, domain.ID(e.Name()))
		}
	}
	return ids
}

// reclaim removes every worktree of dossierID except those of busy runs or runs with a
// live process in their worktree, and returns the (sanitized) run
// ids whose worktree it removed, so the caller can also drop their node-local stream files.
func (m *gitWorktreeManager) reclaim(dossierID domain.ID, busy map[domain.ID]bool) []domain.ID {
	dir := filepath.Join(m.baseDir, domain.FleetPathSegment(string(dossierID)))
	runs, _ := os.ReadDir(dir)
	var removed []domain.ID
	for _, r := range runs {
		runID := domain.ID(r.Name())
		if busy[runID] {
			continue
		}
		wtPath := filepath.Join(dir, r.Name())
		if procs, err := rootProcesses([]string{wtPath}); err == nil && len(procs) > 0 {
			continue
		}
		err := removeTree(wtPath)
		m.mu.Lock()
		if err == nil {
			delete(m.blockedRemoval, wtPath)
			removed = append(removed, runID)
		} else if !m.blockedRemoval[wtPath] {
			if m.blockedRemoval == nil {
				m.blockedRemoval = make(map[string]bool)
			}
			m.blockedRemoval[wtPath] = true
			log.Printf("nodeagent: remove worktree directory %s: %v", filepath.ToSlash(wtPath), filepath.ToSlash(err.Error()))
		}
		m.mu.Unlock()
	}
	_ = os.Remove(dir) // only succeeds once empty
	return removed
}

// fleetBranch is the branch that keeps what a run of an item delivers.
func fleetBranch(dossierID, runID domain.ID) string {
	return "fleet/" + domain.FleetPathSegment(string(dossierID)) + "/" + domain.FleetPathSegment(string(runID))
}

func cloneWorkspace(ctx context.Context, source, path string) error {
	return merge.CloneWorkspace(ctx, source, path, ctx.Value(copyWorkspaceKey{}) == nil, cloneConfig...)
}

// publishWorker force-updates the worker's fleet branch from its worktree. Fleet branches are
// scratch refs owned by the fleet rather than shared history (SPEC §9.6), and a delivery is
// identified by its commit digest, not by the branch's history, so a rework/rebase-only retry
// that rewrites the branch (a rebase onto a new main) must still be able to publish over the
// prior run's tip. The merge.IsFleetBranch guard still refuses to force-update anything else.
func (m *gitWorktreeManager) publishWorker(ctx context.Context, root string, wt Worktree) error {
	if !merge.IsFleetBranch(wt.Branch) {
		return merge.ErrInvalidRef
	}
	ref := "refs/heads/" + wt.Branch
	_, err := merge.RunGit(ctx, root, "fetch", "--no-tags", "--no-write-fetch-head", "--", wt.Path, "+HEAD:"+ref)
	return err
}

func (m *gitWorktreeManager) ChangedPaths(ctx context.Context, worktreePath string) ([]string, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return nil, errors.New("worktree path is required")
	}
	absWT, err := filepath.Abs(worktreePath)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	baseOID := m.baseOID[worktreePathKey(absWT)]
	m.mu.Unlock()
	return changedPathsFrom(ctx, absWT, cmp.Or(baseOID, "HEAD~1"))
}

func changedPathsFrom(ctx context.Context, wtPath, baseOID string) ([]string, error) {
	seen := make(map[string]bool)
	addPath := func(p string) {
		if p != "" {
			seen[p] = true
		}
	}

	if out, err := merge.RunGit(ctx, wtPath, "diff", "--name-only", "-z", "--no-renames", baseOID+"..HEAD", "--"); err == nil {
		for path := range strings.SplitSeq(out, "\x00") {
			addPath(path)
		}
	}

	statusOut, err := merge.RunGit(ctx, wtPath, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all")
	if err != nil {
		return nil, fmt.Errorf("read worktree status: %w", err)
	}
	for entry := range strings.SplitSeq(statusOut, "\x00") {
		if len(entry) >= 4 {
			addPath(entry[3:])
		}
	}

	return slices.Sorted(maps.Keys(seen)), nil
}

// Worktree containment accepts relative paths, while CLI repository selection requires absolute paths.
func pathWithinDir(child, parent string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Check each checkout independently so Git cannot hold up the heartbeat or
// another checkout. An unfinished check already covers overlapping heartbeats.
func (a *agent) checkRepositoryHooks(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, root := range a.cfg.RepoRoots {
		if root == "" || a.hookChecks[id] != nil {
			continue
		}
		if a.hookChecks == nil {
			a.hookChecks = make(map[domain.ID]chan struct{})
		}
		done := make(chan struct{})
		a.hookChecks[id] = done
		go func() {
			defer func() {
				a.mu.Lock()
				delete(a.hookChecks, id)
				close(done)
				a.mu.Unlock()
			}()
			path, managed, err := merge.RepositoryHooksInForce(ctx, root)
			if managed || ctx.Err() != nil {
				return
			}
			if err == nil {
				err = merge.ProtectRepository(ctx, root)
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				a.stopServingUnprotected(ctx, id, root, fmt.Errorf("%w: effective hooks directory %q: %v", merge.ErrUnprotectedRepository, path, err))
				return
			}
			msg, _ := domain.RedactText(fmt.Sprintf("teuet node run: restored hooks for repository %s after finding %q", id, path))
			fmt.Fprintln(a.stderr(), msg)
		}()
	}
}

func (a *agent) waitHookChecks() {
	for {
		a.mu.Lock()
		var done chan struct{}
		for _, c := range a.hookChecks {
			done = c
			break
		}
		a.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}
