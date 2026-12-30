package nodeagent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"runtime"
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

type confinementKey struct{}

// Stock bundled adapters disable their own permission gates and rely on host
// isolation outside the adapter; custom commands and wrappers can confine the
// CLI more narrowly than the node. They share object files only with runs of the same command.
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
	return context.WithValue(ctx, confinementKey{}, "\x00"+strings.Join(append([]string{spec.Command}, spec.Args...), "\x00"))
}

// NewGitWorktreeManager constructs a local Git worktree manager that isolates worker/reviewer
// sandboxes under baseDir without contacting any remote (SPEC §9.4, §9.6).
func NewGitWorktreeManager(baseDir string) WorktreeManager {
	return &gitWorktreeManager{
		baseDir: baseDir,
		baseOID: make(map[string]string),
	}
}

// WorktreeRoot returns where the working copies under dir lie, for a link its target. It makes
// dir when nothing is there, but never the target of a link: that disk may only be missing.
func WorktreeRoot(dir string) (string, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		err = os.MkdirAll(root, 0o700)
	} else if err == nil && info.Mode()&fs.ModeSymlink != 0 {
		if target, linkErr := os.Readlink(root); linkErr == nil {
			dir = root + " -> " + target
		}
		root, err = filepath.EvalSymlinks(root)
	} else if err == nil && info.Mode()&fs.ModeIrregular != 0 {
		err = errors.New("a Windows junction is not supported, use a symbolic link")
	}
	if err == nil {
		info, err = os.Stat(root)
	}
	if err == nil && !info.IsDir() {
		err = errors.New("not a directory")
	}
	if err == nil {
		err = checkWritable(root)
	}
	if err != nil {
		return "", fmt.Errorf("the directory of the working copies %s cannot be used: %w", filepath.ToSlash(dir), err)
	}
	return root, nil
}

// makeBelow makes dir and its parents up to root. Unlike os.MkdirAll it fails when root is gone.
func makeBelow(root, dir string) error {
	if dir == root {
		return nil
	}
	if !pathWithinDir(dir, root) {
		return errors.New("worktree path escapes base directory")
	}
	if err := makeBelow(root, filepath.Dir(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// root returns where the working copies of absRepo lie.
func (m *gitWorktreeManager) root(absRepo string) (string, error) {
	return WorktreeRoot(cmp.Or(m.baseDir, filepath.Join(absRepo, ".teuet-worktrees")))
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
// touching refs, index or files. If the fetch fails, the caller prepares a fresh worktree.
func (m *gitWorktreeManager) resume(ctx context.Context, repoRoot string, dossierID, priorRunID domain.ID, baseRef string) (Worktree, bool) {
	absRepo, err := filepath.Abs(repoRoot)
	if err != nil {
		return Worktree{}, false
	}
	absBase, err := m.root(absRepo)
	if err != nil {
		return Worktree{}, false
	}
	wtDir := worktreeDir(absBase, absRepo, dossierID, priorRunID)
	if info, err := os.Stat(wtDir); err != nil || !info.IsDir() {
		return Worktree{}, false
	}
	commonDir, err := merge.GitCommonDir(ctx, wtDir)
	if err != nil {
		return Worktree{}, false
	}
	if confinement(ctx) != "" {
		if err := merge.PrivatizeWorkspace(ctx, commonDir, keptRepository(ctx, absBase, absRepo)); err != nil {
			return Worktree{}, false
		}
	}
	if _, err := merge.RunGit(ctx, wtDir, "fetch", "--no-tags", "--no-write-fetch-head", "--", absRepo, cmp.Or(strings.TrimSpace(baseRef), "HEAD")); err != nil {
		return Worktree{}, false
	}
	return Worktree{Path: filepath.ToSlash(wtDir), CommonGitDir: filepath.ToSlash(commonDir)}, true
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
	absBase, err := m.root(absRepo)
	if err != nil {
		return Worktree{}, err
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
	if err := makeBelow(absBase, filepath.Dir(wtDir)); err != nil {
		return Worktree{}, fmt.Errorf("create worktree parent directory: %w", err)
	}

	if err := cloneWorkspace(ctx, absRepo, absBase, wtDir, strings.TrimSpace(baseOID)); err != nil {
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
	}

	commonDir, err := merge.GitCommonDir(ctx, wtDir)
	if err != nil {
		return Worktree{}, fmt.Errorf("resolve git common dir: %w", err)
	}

	m.mu.Lock()
	m.baseOID[worktreePathKey(wtDir)] = strings.TrimSpace(baseOID)
	m.mu.Unlock()
	return Worktree{Path: filepath.ToSlash(wtDir), CommonGitDir: filepath.ToSlash(commonDir), Branch: branch}, nil
}

// dossierDirs lists the dossiers that currently own worktrees under the base directory.
func (m *gitWorktreeManager) dossierDirs() []domain.ID {
	entries, _ := os.ReadDir(m.baseDir)
	var ids []domain.ID
	for _, e := range entries {
		// No item starts with a dot; the node's own directories do.
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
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

const repositoriesDir = ".repositories"

func confinement(ctx context.Context) string {
	command, _ := ctx.Value(confinementKey{}).(string)
	return command
}

// keptRepository is the bare repository that base keeps of source for the runs of ctx. Each custom
// command has its own, so a confined runtime reaches no object file of a run outside its command.
func keptRepository(ctx context.Context, base, source string) string {
	return filepath.Join(base, repositoriesDir, fmt.Sprintf("%x", sha256.Sum256([]byte(source+confinement(ctx)))))
}

// cloneWorkspace makes the clone of a run at path below base. When it cannot or must not hard-link
// the source's objects, it links those of the kept repository.
func cloneWorkspace(ctx context.Context, source, base, path, oid string) error {
	if runtime.GOOS != "windows" && (confinement(ctx) != "" || !canLink(ctx, source, path+".link")) {
		kept := keptRepository(ctx, base, source)
		if err := makeBelow(base, filepath.Dir(kept)); err != nil {
			return err
		}
		// One lock for update and clone: a run never sees the repository half written or repacked.
		unlock, err := lockFile(kept + ".lock")
		if err != nil {
			return err
		}
		defer unlock()
		if err := updateKept(ctx, source, kept, oid); err != nil {
			// A killed node or a full disk can leave it broken. Everything in it can be fetched again.
			if ctx.Err() != nil {
				return err
			}
			if err := errors.Join(removeTree(kept), updateKept(ctx, source, kept, oid)); err != nil {
				return err
			}
		}
		source = kept
	}
	return merge.CloneWorkspace(ctx, source, path, true, cloneConfig...)
}

func canLink(ctx context.Context, source, probe string) bool {
	head, err := merge.RunGit(ctx, source, "rev-parse", "--path-format=absolute", "--git-path", "HEAD")
	if err != nil || os.Link(strings.TrimSpace(head), probe) != nil {
		return false
	}
	return os.Remove(probe) == nil
}

// updateKept brings the refs of source and oid into the bare repository kept. It has its own
// object files, so no cleanup in source reaches them; its own cleanup only drops names, and
// the clones hold links of their own.
func updateKept(ctx context.Context, source, kept, oid string) error {
	if _, err := os.Stat(kept); errors.Is(err, fs.ErrNotExist) {
		if _, err := merge.RunGit(ctx, source, "clone", "--mirror", "--no-local", "--", source, kept); err != nil {
			return err
		}
	}
	if _, err := merge.RunGit(ctx, kept, "-c", "gc.autoDetach=false", "fetch", "--prune", "--update-shallow",
		"--no-write-fetch-head", "--", source, "+refs/*:refs/*"); err != nil {
		return err
	}
	return fetchCommit(merge.WithoutAutoMaintenance(ctx), kept, source, oid)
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

// Git can expand a symlink or a Windows short name in the common directory.
func (wt Worktree) externalCommonGitDir() bool {
	if wt.CommonGitDir == "" || pathWithinDir(wt.CommonGitDir, wt.Path) {
		return false
	}
	common, commonErr := filepath.EvalSymlinks(wt.CommonGitDir)
	root, rootErr := filepath.EvalSymlinks(wt.Path)
	return commonErr != nil || rootErr != nil || !pathWithinDir(common, root)
}

// Worktree containment accepts relative paths, while CLI repository selection requires absolute paths.
func pathWithinDir(child, parent string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
