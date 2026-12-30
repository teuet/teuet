package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// Three base-36 digits fit in the space of "tmp". Reserve the name "tmp" itself.
const checkDirSlots = 36*36*36 - 1

type checkCompletion struct {
	result plugin.VerifyResult
	err    error
}

// runChecks fills free verifier places while collecting receipts in check order.
func (a *agent) runChecks(ctx context.Context, count int, parallel bool,
	run domain.Run,
	verify func(context.Context, int) (plugin.VerifyResult, error), stop func(checkCompletion) bool,
) ([]checkCompletion, error) {
	type completion struct {
		index int
		checkCompletion
	}
	results := make([]checkCompletion, count)
	completed := make(chan completion, count)
	next, running := 0, 0
	stopped := false
	for {
		var changed <-chan struct{}
		if !stopped && ctx.Err() == nil && next < count {
			if parallel {
				changed = a.checkCapacityChanges()
			}
			width := a.admitChecks(count-next, running, parallel, run)
			for i := next; i < next+width; i++ {
				go func() {
					done := completion{index: i}
					defer func() { completed <- done }()
					done.result, done.err = verify(ctx, i)
				}()
			}
			next += width
			running += width
		}
		if running == 0 {
			return results[:next], ctx.Err()
		}
		select {
		case done := <-completed:
			results[done.index] = done.checkCompletion
			running--
			// The last command uses the lease's own place.
			if running > 0 {
				a.releaseCheckSlot()
			}
			stopped = stopped || stop != nil && stop(done.checkCompletion)
		case <-changed:
		}
	}
}

func (a *agent) admitChecks(pending, running int, parallel bool, run domain.Run) int {
	base := 1 - min(1, running)
	if !parallel {
		return base
	}
	machine := a.readMachine()
	if machine.memoryStalled() || machine.cpuStalled() || !a.checkAdmission.TryLock() {
		return base
	}
	defer a.checkAdmission.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	_, room := a.capacityForRepoLocked(run.MemoryRepo)
	extra := min(pending-base, room.Verifiers, checkDirSlots-running-base)
	a.activeVerifiers += extra
	return base + extra
}

func (a *agent) checkCapacityChanges() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.checkCapacityChanged == nil {
		a.checkCapacityChanged = make(chan struct{})
	}
	return a.checkCapacityChanged
}

func (a *agent) notifyCheckCapacityLocked() {
	if a.checkCapacityChanged != nil {
		close(a.checkCapacityChanged)
		a.checkCapacityChanged = nil
	}
}

func (a *agent) releaseCheckSlot() {
	a.mu.Lock()
	a.activeVerifiers--
	a.notifyCheckCapacityLocked()
	a.mu.Unlock()
	a.wakePoll()
}

// Each isolated check also gets a private temporary directory for the files
// that commands and their children write outside the checkout.
func (a *agent) verifyInCheckWorkspace(ctx context.Context, run domain.Run, req plugin.VerifyRequest,
	prepare func(context.Context, string) (string, error),
) (plugin.VerifyResult, error) {
	if prepare == nil {
		return a.verifyCheck(ctx, run, req)
	}
	var dir string
	var checkCtx context.Context
	err := merge.PrepareCheckout(ctx, func(ctx context.Context) (err error) {
		dir, err = makeCheckDir(filepath.Dir(merge.TempDir(ctx)))
		if err != nil {
			return err
		}
		checkCtx = merge.WithTempDir(ctx, dir)
		req.Worktree, err = prepare(checkCtx, dir)
		if err != nil {
			_ = removeTree(dir)
		}
		return err
	})
	if err != nil {
		return plugin.VerifyResult{}, err
	}
	defer removeTree(dir)
	return a.verifyCheck(checkCtx, run, req)
}

// scopedBaseAdvanced requires both Git objects and a strict fast-forward.
func scopedBaseAdvanced(ctx context.Context, root, base, tip string) bool {
	if !domain.ValidOID(base) || !domain.ValidOID(tip) || base == tip {
		return false
	}
	_, err := merge.RunGit(ctx, root, "merge-base", "--is-ancestor", base, tip)
	return err == nil
}

func (a *agent) readScopedTips(ctx context.Context, watches []kernel.ScopedWatch) map[domain.ID]string {
	roots := a.repoRoots()
	tips := make(map[domain.RepoBranch]string)
	moved := make(map[domain.ID]string)
	for _, watch := range watches {
		root := roots[watch.RepoID]
		if root == "" {
			continue
		}
		branch := domain.RepoBranch{RepoID: watch.RepoID, Branch: watch.Ref}
		tip, read := tips[branch]
		if !read {
			if url, remote, shared := domain.ParseSharedGit(watch.PublishTo); shared {
				tip, _, _ = merge.FetchSharedBranch(ctx, root, url, remote, "")
			} else {
				tip, _ = resolveLocalRef(ctx, root, watch.Ref+"^{commit}")
			}
			tips[branch] = tip
		}
		if tip != watch.Tried && scopedBaseAdvanced(ctx, root, watch.Base, tip) &&
			(watch.Floor == "" || watch.Floor == tip || scopedBaseAdvanced(ctx, root, watch.Floor, tip)) {
			moved[watch.ProbeID] = tip
		}
	}
	return moved
}

// verifyOnMovedBase checks the delivery merged with req.BaseOID, so that a failure it
// inherited from its old base is not taken for its own.
func (a *agent) verifyOnMovedBase(ctx context.Context, run domain.Run, req plugin.VerifyRequest, writtenOn string) (plugin.VerifyResult, error) {
	head, err := resolveLocalRef(ctx, req.Worktree, "HEAD")
	if err != nil {
		return plugin.VerifyResult{}, err
	}
	ctx, path, cleanup, err := merge.CheckoutScratch(ctx, req.Worktree, head, "teuet-moved-base-")
	if err != nil {
		return plugin.VerifyResult{}, err
	}
	defer cleanup()
	if err := mergeUncommitted(ctx, path, req.BaseOID); err != nil {
		return plugin.VerifyResult{}, err
	}
	if out, err := merge.RunGit(ctx, path, "diff", "--name-only", req.BaseOID, "--"); err != nil {
		return plugin.VerifyResult{}, err
	} else if out == "" {
		// The newer base holds the delivery itself, so it excuses none of its failures.
		req.BaseOID = writtenOn
	}
	req.Worktree = path
	return a.verifyCheck(ctx, run, req)
}

// Keep the check beside tmp, under the same run directory (or its short alias).
// Reuse the lowest free name so Go can reuse its test cache across runs.
func makeCheckDir(runDir string) (string, error) {
	for n := range checkDirSlots + 1 {
		name := strconv.FormatInt(int64(n), 36)
		if name == runTempName {
			continue
		}
		dir := filepath.Join(runDir, name)
		if err := os.Mkdir(dir, 0o700); !errors.Is(err, os.ErrExist) {
			return dir, err
		}
	}
	return "", fmt.Errorf("no free check directory under %q", runDir)
}

func (a *agent) prepareCheckWorkspace(source string, bundle domain.Hash, commits map[domain.ID]string, base string) func(context.Context, string) (string, error) {
	return func(ctx context.Context, dir string) (string, error) {
		path := filepath.Join(dir, "checkout")
		if bundle != "" {
			_, err := a.unpackBundle(ctx, bundle, path)
			return path, err
		}
		if len(commits) <= 1 {
			oid, err := resolveLocalRef(ctx, source, "HEAD")
			if err != nil {
				return "", err
			}
			return path, merge.CheckoutCommit(ctx, source, path, oid, base)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			return "", err
		}
		for _, id := range slices.Sorted(maps.Keys(commits)) {
			name := domain.FleetPathSegment(string(id))
			if err := merge.CheckoutCommit(ctx, filepath.Join(source, name), filepath.Join(path, name), commits[id], ""); err != nil {
				return "", err
			}
		}
		return path, nil
	}
}
