package nodeagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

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
	ctx, path, cleanup, err := merge.CheckoutScratch(ctx, req.Worktree, head, "teuet-moved-base-", req.ItemBase)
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

func (a *agent) prepareCheckWorkspace(source string, bundle domain.Hash, commits map[domain.ID]string, base, itemBase string) func(context.Context, string) (string, error) {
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
			return path, merge.CheckoutCommit(ctx, source, path, oid, base, itemBase)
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

func (a *agent) runDeliveryChecks(ctx context.Context, run domain.Run, payload verifyBriefPayload, request plugin.VerifyRequest, baseOID, testedCommit, deliveredCommit, commit string, prepare func(context.Context, string) (string, error)) (receipt kernel.RunReceipt, err error) {
	worktreePath, checks := request.Worktree, payload.Checks
	batchSuite := run.Kind == domain.KindBatchSuite
	request.BaseOID = baseOID
	hasScope := slices.ContainsFunc(checks, func(c domain.Check) bool { return c.ID == domain.ScopedCheckID })
	retry := payload.ScopedRetry
	// On the branch tip a check runs for itself, and the scope still covers only the delivery.
	onTip := deliveredCommit != "" && testedCommit != deliveredCommit
	declaredScope := hasScope && (retry == nil || !retry.Implicit)
	request.ReuseScoped, request.Fresh, request.Bundle, request.Commit = declaredScope, batchSuite || onTip, payload.BundleSHA256 != "", commit
	if scoped, err := scopedCheck(ctx, worktreePath, baseOID, cmp.Or(deliveredCommit, "HEAD")); err != nil {
		return receipt, fmt.Errorf("compute scoped verify packages: %v", err)
	} else if hasScope {
		for i, check := range checks {
			if check.ID == domain.ScopedCheckID && scoped != nil {
				resolved := *scoped
				resolved.Final = check.Final
				checks[i] = resolved
			}
		}
	} else if scoped != nil && !onTip {
		index := slices.IndexFunc(checks, func(c domain.Check) bool { return c.Kind == domain.CheckMutation })
		if index < 0 {
			index = len(checks)
		}
		checks = slices.Insert(checks, index, *scoped)
	}

	seenArtifacts := make(map[domain.Hash]bool)
	receipt.Probes = make([]kernel.ProbeEvidence, 0, len(checks))
	batchTests := make(map[domain.ID]map[string][]string)
	probesPassed := true
	var brokenOnBase []string
	addEvidence := func(res plugin.VerifyResult) domain.Hash {
		for _, art := range res.Evidence {
			if !seenArtifacts[art.SHA256] {
				seenArtifacts[art.SHA256] = true
				receipt.Artifacts = append(receipt.Artifacts, art)
			}
		}
		if len(res.Evidence) > 0 {
			return res.Evidence[0].SHA256
		}
		return ""
	}
	var probesToRun, deferredScoped, afterProbes []plugin.VerifyRequest
	hasUndeclaredScoped := !hasScope && payload.BundleSHA256 == "" && worktreePath != "" &&
		slices.ContainsFunc(checks, func(c domain.Check) bool {
			return c.ID == domain.ScopedCheckID && strings.HasPrefix(c.Spec, "go test ")
		})
	hasPlainGoProbe := false
	coveredPackages := make(map[string]domain.ID)
	for _, check := range checks {
		if declaredScope && retry == nil && check.ID == domain.ScopedCheckID && check.Spec == domain.ScopedCheckSpec &&
			(worktreePath == "" || !domain.ValidOID(baseOID)) {
			return receipt, fmt.Errorf("cannot identify the delivery base for scoped Go tests")
		}
		req := request
		req.Check = check
		if retry != nil && check.ID == domain.ScopedCheckID {
			req.Fresh = true
			if check.Spec == domain.ScopedCheckSpec {
				req.Unavailable = "cannot identify affected Go packages for the scoped retry"
			}
			if retry.PreviousBase != "" || retry.BaseOID != "" {
				previous := cmp.Or(retry.PreviousBase, baseOID)
				if scopedBaseAdvanced(ctx, worktreePath, previous, retry.BaseOID) {
					// Package selection still uses the delivery's merge base.
					req.BaseOID = retry.BaseOID
				} else {
					req.BaseOID = previous
					req.Unavailable = domain.ScopedMoveUnavailable
				}
			}
		}
		if check.FailOnBase && payload.BaseRef != "" && baseOID == "" {
			req.Unavailable = "cannot identify the delivery merge base for fail_on_base"
		}
		if check.Kind == domain.CheckMutation || run.ShortBatch() && check.ID == kernel.BatchGoTests {
			afterProbes = append(afterProbes, req)
		} else if hasUndeclaredScoped && check.ID == domain.ScopedCheckID && hasPlainGoProbe {
			deferredScoped = append(deferredScoped, req)
		} else {
			if hasUndeclaredScoped && check.ID != domain.ScopedCheckID {
				if cmd, ok := domain.ParseGoTest(check.Spec); ok && cmd.Plain {
					hasPlainGoProbe = true
				}
			}
			probesToRun = append(probesToRun, req)
		}
	}
	if len(checks) <= 1 && run.Role != domain.RunMerge {
		prepare = nil
	}
	type checkWave struct {
		requests      []plugin.VerifyRequest
		requireProbes bool
		narrowScoped  bool
	}
	for _, wave := range []checkWave{
		{requests: probesToRun},
		{requests: deferredScoped, narrowScoped: true},
		{requests: afterProbes, requireProbes: true},
	} {
		if len(wave.requests) == 0 || wave.requireProbes && !probesPassed {
			continue
		}
		if wave.narrowScoped {
			for i := range wave.requests {
				wave.requests[i].Check, wave.requests[i].CoveredBy = omitCoveredScopedPackages(wave.requests[i].Check, coveredPackages)
			}
		}
		results, err := a.runChecks(ctx, len(wave.requests), prepare != nil, run, func(ctx context.Context, i int) (plugin.VerifyResult, error) {
			req := wave.requests[i]
			if retry != nil && retry.BaseOID != "" && req.Check.ID == domain.ScopedCheckID && req.Unavailable == "" {
				return a.verifyOnMovedBase(ctx, run, req, baseOID)
			}
			result, err := a.verifyInCheckWorkspace(ctx, run, req, prepare)
			if err != nil && run.Role == domain.RunMerge && ctx.Err() == nil {
				// A checkout or command that could not start still owes an
				// inconclusive receipt, with the same retry policy as a verifier.
				req.Unavailable = err.Error()
				return a.verifyCheck(ctx, run, req)
			}
			return result, err
		}, func(done checkCompletion) bool { return !batchSuite && done.err != nil })
		if err != nil {
			return receipt, fmt.Errorf("verify delivery: %v", err)
		}
		if retry != nil && retry.BaseOID != "" {
			for i, done := range results {
				var conflict *merge.TextConflict
				if wave.requests[i].Check.ID == domain.ScopedCheckID && errors.As(done.err, &conflict) {
					return kernel.RunReceipt{
						Outcome: domain.RunSucceeded, WorktreePath: worktreePath,
						ScopedConflict: &kernel.ScopedConflict{
							DeliverySHA256: payload.DeliverySHA256, BaseOID: retry.BaseOID, Paths: conflict.Paths,
						},
					}, nil
				}
			}
		}
		for i, done := range results {
			check := wave.requests[i].Check
			res, err := done.result, done.err
			if err != nil {
				if !batchSuite || ctx.Err() != nil {
					return receipt, fmt.Errorf("verify check %s: %v", check.ID, err)
				}
				res.Result = domain.VerificationInconclusive
			}
			brokenOnBase = append(brokenOnBase, res.BrokenOnBase...)
			verdict, report := checkVerdict(check, res, declaredScope)
			if !report && retry != nil && check.ID == domain.ScopedCheckID {
				verdict, report = domain.VerificationInconclusive, true
			}
			if run.RepairBatch() && verdict == domain.VerificationInconclusive && res.Execution != nil && res.Execution.ExitCode == 0 {
				verdict = domain.VerificationPass // the repair removed the failed tests
			}
			if hasUndeclaredScoped && verdict == domain.VerificationPass {
				for _, pkg := range coveredGoPackages(ctx, worktreePath, check) {
					if _, exists := coveredPackages[pkg]; !exists {
						coveredPackages[pkg] = check.ID
					}
				}
			}
			if res.ScopedTimeout != nil || check.Kind != domain.CheckMutation && check.Required && verdict != domain.VerificationPass {
				probesPassed = false
			}
			evidenceHash := addEvidence(res)
			if !report {
				continue
			}
			if batchSuite && len(res.FailedTests) > 0 {
				batchTests[check.ID] = res.FailedTests
			}
			receipt.Probes = append(receipt.Probes, kernel.ProbeEvidence{
				DeliverySHA256:   payload.DeliverySHA256,
				CheckID:          check.ID,
				EvidenceSHA256:   evidenceHash,
				Result:           verdict,
				ScopedTimeout:    res.ScopedTimeout,
				ReusedFrom:       res.ReusedFrom,
				TestedCommit:     testedCommit,
				DurationMs:       res.DurationMs,
				PackageDurations: res.PackageDurations,
			})
			if check.ID == domain.ScopedCheckID {
				receipt.Probes[len(receipt.Probes)-1].ScopedBase = wave.requests[i].BaseOID
			}
			if batchSuite && verdict == domain.VerificationInconclusive && res.Execution != nil {
				switch res.Execution.ExitCode {
				case 126, 127:
					receipt.Probes[len(receipt.Probes)-1].BatchFailure = &kernel.BatchFailure{Reason: kernel.BatchCannotRun}
				}
			}
		}
	}

	if batchSuite {
		a.traceBatchFailures(ctx, payload, testedCommit, worktreePath, run, checks, receipt.Probes, batchTests, addEvidence)
	}
	receipt.Outcome, receipt.WorktreePath = domain.RunSucceeded, worktreePath
	receipt.PackagesBrokenOnBase = brokenPackages(brokenOnBase, domain.MaxPackagesBrokenOnBase)
	return receipt, nil
}

// findBrokenBases runs the scoped check in each repository of a delivery over several and reports
// the packages that also fail on that repository's base. It never judges the item, since one
// repository of a change may not build without what the others publish: what cannot be checked is
// left out (SPEC §4.11).
func (a *agent) findBrokenBases(ctx context.Context, req plugin.VerifyRequest, run domain.Run, bases map[domain.ID]string, receipt *kernel.RunReceipt) {
	root, room := req.Worktree, domain.MaxPackagesBrokenOnBase
	for _, id := range slices.Sorted(maps.Keys(bases)) {
		req.Worktree = filepath.Join(root, domain.FleetPathSegment(string(id)))
		req.BaseOID = bases[id]
		check, err := ScopedVerifyCheck(ctx, req.Worktree, req.BaseOID)
		if err != nil || check == nil {
			continue
		}
		req.Check = *check
		res, err := a.verifyCheck(ctx, run, req)
		if err != nil {
			continue
		}
		broken := brokenPackages(res.BrokenOnBase, room)
		if len(broken) == 0 {
			continue
		}
		room -= len(broken)
		if receipt.RepoPackagesBrokenOnBase == nil {
			receipt.RepoPackagesBrokenOnBase = map[domain.ID][]string{}
		}
		receipt.RepoPackagesBrokenOnBase[id] = broken
		for _, art := range res.Evidence {
			if !slices.ContainsFunc(receipt.Artifacts, func(b domain.Artifact) bool { return b.SHA256 == art.SHA256 }) {
				receipt.Artifacts = append(receipt.Artifacts, art)
			}
		}
	}
}

// brokenPackages sorts packages for the receipt and keeps at most limit.
func brokenPackages(packages []string, limit int) []string {
	packages = slices.Compact(slices.Sorted(slices.Values(packages)))
	return packages[:min(len(packages), limit)]
}
