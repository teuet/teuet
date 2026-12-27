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
	repo domain.ID,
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
			width := a.admitChecks(count-next, running, parallel, repo)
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
				a.releaseCheckSlots(1)
			}
			stopped = stopped || stop != nil && stop(done.checkCompletion)
		case <-changed:
		}
	}
}

func (a *agent) admitChecks(pending, running int, parallel bool, repo domain.ID) int {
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
	_, room := a.capacityForRepoLocked(repo)
	free := room.Verifiers
	if free > 0 && a.machine.MemoryTotal > 0 && (a.machine.runMemory == nil || a.memoryError != nil) {
		free = CheckRunCapacity(RunCapacityInput{
			Configured: a.activeVerifiers + free, Active: a.activeVerifiers,
			Machine: a.machine, Starting: a.activeVerifiers,
		}).More
	}
	extra := min(pending-base, free, checkDirSlots-running-base)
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

func (a *agent) releaseCheckSlots(extra int) {
	if extra == 0 {
		return
	}
	a.mu.Lock()
	a.activeVerifiers -= extra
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
	dir, err := makeCheckDir(filepath.Dir(merge.TempDir(ctx)))
	if err != nil {
		return plugin.VerifyResult{}, err
	}
	defer removeTree(dir)
	ctx = merge.WithTempDir(ctx, dir)
	req.Worktree, err = prepare(ctx, dir)
	if err != nil {
		return plugin.VerifyResult{}, err
	}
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

func (a *agent) prepareCheckWorkspace(source string, bundle domain.Hash, commits map[domain.ID]string) func(context.Context, string) (string, error) {
	return func(ctx context.Context, dir string) (string, error) {
		path := filepath.Join(dir, "checkout")
		if bundle != "" {
			_, err := a.unpackBundle(ctx, bundle, path)
			return path, err
		}
		// Use independent Git metadata and object files as well as checkout files.
		ctx = context.WithValue(ctx, copyWorkspaceKey{}, true)
		if len(commits) <= 1 {
			oid, err := resolveLocalRef(ctx, source, "HEAD")
			if err != nil {
				return "", err
			}
			return path, checkoutCheckCommit(ctx, source, path, oid)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			return "", err
		}
		for _, id := range slices.Sorted(maps.Keys(commits)) {
			name := domain.FleetPathSegment(string(id))
			if err := checkoutCheckCommit(ctx, filepath.Join(source, name), filepath.Join(path, name), commits[id]); err != nil {
				return "", err
			}
		}
		return path, nil
	}
}

func checkoutCheckCommit(ctx context.Context, source, path, oid string) error {
	if err := checkoutPublished(ctx, source, path, oid); err != nil {
		return err
	}
	// A local clone of a detached checkout loses its branch names when origin is removed.
	_, err := merge.RunGit(ctx, path, "fetch", "--no-tags", "--no-write-fetch-head", "--", source, "+refs/heads/*:refs/heads/*")
	return err
}
