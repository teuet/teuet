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
	verify func(context.Context, int, map[string]string) (plugin.VerifyResult, error),
	before func() error, stop func(checkCompletion) bool,
) ([]checkCompletion, error) {
	type completion struct {
		index, cpus int
		checkCompletion
	}
	results := make([]checkCompletion, count)
	completed := make(chan completion, count)
	next, running, usedCPUs := 0, 0, 0
	stopped := false
	var err error
	for {
		var changed <-chan struct{}
		if !stopped && ctx.Err() == nil && next < count {
			if parallel {
				changed = a.checkCapacityChanges()
			}
			width, cpus := a.admitChecks(count-next, running, usedCPUs, parallel)
			if width > 0 && before != nil {
				if err = before(); err != nil {
					a.releaseCheckSlots(width - 1 + min(1, running))
					stopped = true
					width = 0
				}
			}
			if width > 0 {
				env := map[string]string{}
				plugin.CapCheckCPU(env, cpus, 1)
				for i := next; i < next+width; i++ {
					go func() {
						done := completion{index: i, cpus: cpus}
						defer func() { completed <- done }()
						done.result, done.err = verify(ctx, i, env)
					}()
				}
				next += width
				running += width
				usedCPUs += width * cpus
			}
		}
		if running == 0 {
			if err == nil {
				err = ctx.Err()
			}
			return results[:next], err
		}
		select {
		case done := <-completed:
			results[done.index] = done.checkCompletion
			running--
			usedCPUs -= done.cpus
			// The last command uses the lease's own place.
			if running > 0 {
				a.releaseCheckSlots(1)
			}
			stopped = stopped || stop != nil && stop(done.checkCompletion)
		case <-changed:
		}
	}
}

func (a *agent) admitChecks(pending, running, usedCPUs int, parallel bool) (width, cpus int) {
	machine := a.readMachine()
	cores := machine.UsableCores()
	admitting := parallel && !machine.cpuStalled() && !machine.memoryStalled() && a.checkAdmission.TryLock()
	if admitting {
		defer a.checkAdmission.Unlock()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	share := a.checkCPUShareLocked(cores)
	base := 1 - min(1, running)
	width = base
	if admitting {
		_, room := a.capacityLocked()
		free := room.Verifiers
		if free > 0 && a.machine.MemoryTotal > 0 && (a.machine.runMemory == nil || a.memoryError != nil) {
			free = CheckRunCapacity(RunCapacityInput{
				Configured: a.activeVerifiers + free, Active: a.activeVerifiers,
				Machine: a.machine, Starting: a.activeVerifiers,
			}).More
		}
		extra := min(pending-base, free, max(0, share-usedCPUs-base), checkDirSlots-running-base)
		a.activeVerifiers += extra
		a.extraChecks += extra
		width += extra
	}
	// Keep CPU headroom for pending checks that can join as verifier places open.
	// An already running Go process keeps the CPU cap it started with.
	lanes := 1
	if parallel {
		lanes = max(1, min(pending, effectiveVerifierLimit(a.verifierConfigured, cores)-running))
	}
	return width, max(1, (share-usedCPUs)/max(width, lanes))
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
	a.extraChecks -= extra
	a.notifyCheckCapacityLocked()
	a.mu.Unlock()
	a.wakePoll()
}

func (a *agent) checkCPUShareLocked(cores int) int {
	runs := max(1, a.inFlightWorkers+a.activeVerifiers-a.extraChecks, len(a.activeRuntimes))
	return max(1, cores/runs)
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
