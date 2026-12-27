package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

type combinedCacheKey struct{}

type combinedCache struct {
	observe   func(context.Context, domain.ID) (context.Context, func())
	has       func(ctx context.Context, repoRoot, ref string, check domain.Check) bool
	env       func(check domain.Check) []string
	record    func(ctx context.Context, dir string, check domain.Check, result plugin.RunCommandResult)
	failure   func(ctx context.Context, ref string, check domain.Check, result plugin.RunCommandResult) domain.Hash
	artifacts *[]domain.Artifact
}

func (cache combinedCache) observeCheck(ctx context.Context, id domain.ID) (context.Context, func()) {
	if cache.observe == nil {
		return ctx, func() {}
	}
	return cache.observe(ctx, id)
}

func (cache combinedCache) commandEnv(check domain.Check) []string {
	if cache.env != nil {
		return cache.env(check)
	}
	return plugin.MergeEnv(verifierEnv(), map[string]string{"TEUET_CHECK_ID": string(check.ID)})
}

func (cache combinedCache) failedCheck(ctx context.Context, ref string, check domain.Check, res plugin.RunCommandResult) merge.BatchCheck {
	row := merge.BatchCheck{Check: check, Result: domain.VerificationFail,
		Execution: &domain.CheckExecution{ExitCode: res.ExitCode, Duration: res.Duration, TimeLimit: res.TimeLimit}}
	if cache.failure != nil {
		row.Evidence = cache.failure(ctx, ref, check, res)
	}
	return row
}

// testCombined tests a delivery replayed onto a tip that moved past its base (SPEC §4.9): with
// the command checks of the item, and with go test in a Go module when the item declares the
// scoped check or has no other. A repository with neither is not tested, and the landing says so.
func testCombined(ctx context.Context, repoRoot, tempRef, tip, commit string, checks []domain.Check) error {
	ctx = merge.WithoutAutoMaintenance(ctx)
	commands := slices.DeleteFunc(slices.Clone(checks), isScopedCheck)
	if len(commands) > 0 {
		err := testChecks(ctx, repoRoot, tempRef, tip, commands)
		if err != nil || len(commands) == len(checks) {
			return err
		}
	}
	if _, err := merge.RunGit(ctx, repoRoot, "cat-file", "-e", tempRef+":go.mod"); err == nil {
		return testGoPackages(ctx, repoRoot, tempRef, tip, commit, len(commands) < len(checks))
	}
	if len(commands) == 0 {
		merge.Tested(ctx).Skipped = "no Go module and no command check of the item"
	}
	return nil
}

// testChecks runs each check on the replayed tree. One that fails twice there and passes on the
// tip rejects the delivery, with *merge.CombinedFailure.
func testChecks(ctx context.Context, repoRoot, tempRef, tip string, checks []domain.Check) error {
	cache, _ := ctx.Value(combinedCacheKey{}).(combinedCache)
	run := func(oid string, check domain.Check) (plugin.RunCommandResult, error) {
		if cache.has != nil && cache.has(ctx, repoRoot, oid, check) {
			return plugin.RunCommandResult{}, nil
		}
		scratch, remove, err := scratchWorktree(ctx, repoRoot, oid)
		if err != nil {
			return plugin.RunCommandResult{}, fmt.Errorf("%w: %w", merge.ErrEnvironment, err)
		}
		defer remove()
		ctx, done := cache.observeCheck(ctx, check.ID)
		defer done()
		res, err := plugin.RunShellCommand(ctx, scratch, cache.commandEnv(check), 0, check.Spec)
		if errors.Is(err, plugin.ErrShellUnsupported) {
			return res, fmt.Errorf("%w: %w", merge.ErrEnvironment, err)
		}
		if ctx.Err() == nil && res.ExitCode == 0 && cache.record != nil {
			cache.record(ctx, scratch, check, res)
		}
		return res, ctx.Err()
	}
	combined := merge.CombinedFailure{Tip: tip}
	for _, check := range checks {
		res, err := run(tempRef, check)
		if err == nil && res.ExitCode != 0 {
			res, err = run(tempRef, check)
		}
		if err != nil {
			if res.TimeLimit == 0 {
				return err
			}
			combined.Checks = append(combined.Checks, cache.failedCheck(ctx, tempRef, check, res))
			return &combined
		}
		if plugin.Unrunnable(res.ExitCode) {
			return fmt.Errorf("%w: combined test %s could not run (exit %d)", merge.ErrEnvironment, check.ID, res.ExitCode)
		}
		if res.ExitCode == 0 {
			continue
		}
		base, err := run(tip, check)
		if err != nil {
			return err
		}
		if base.ExitCode == 0 {
			combined.Checks = append(combined.Checks, cache.failedCheck(ctx, tempRef, check, res))
		}
	}
	if len(combined.Checks) > 0 {
		return &combined
	}
	return nil
}

// testGoPackages runs go test for the packages the delivery affects, on the replayed tree, but
// only when main's own commits since the merge base affect one of them too: two changes that
// share no package cannot fail together through a test. A failure is judged like a scoped
// verifier run (plugin.JudgeScoped): only a package that fails twice here in the same test,
// or without naming one, and passes on the tip rejects the delivery, with
// *merge.CombinedFailure. A delivery without Go changes or a tip with only documentation changes runs nothing.
func testGoPackages(ctx context.Context, repoRoot, tempRef, tip, commit string, declared bool) error {
	base, err := merge.RunGit(ctx, repoRoot, "merge-base", tip, commit)
	if err != nil {
		return fmt.Errorf("%w: merge base of delivery and tip: %w", merge.ErrEnvironment, err)
	}
	base = strings.TrimSpace(base)
	delivery, err := changedFiles(ctx, repoRoot, base, commit)
	if err != nil {
		return fmt.Errorf("%w: read delivery diff: %w", merge.ErrEnvironment, err)
	}
	moved, err := changedFiles(ctx, repoRoot, base, tip)
	if err != nil {
		return fmt.Errorf("%w: read main diff: %w", merge.ErrEnvironment, err)
	}
	if !hasGoFile(delivery) || documentationOnly(moved) {
		return nil
	}
	scratch, remove, err := scratchWorktree(ctx, repoRoot, tempRef)
	if err != nil {
		return fmt.Errorf("%w: %w", merge.ErrEnvironment, err)
	}
	defer remove()

	deliveryPkgs, err := ScopedTestPackages(ctx, scratch, delivery)
	if err != nil {
		return fmt.Errorf("%w: delivery packages: %w", merge.ErrEnvironment, err)
	}
	common, err := overlappingPackages(ctx, scratch, deliveryPkgs, moved)
	if err != nil {
		return fmt.Errorf("%w: main packages: %w", merge.ErrEnvironment, err)
	}
	if len(common) == 0 {
		return nil
	}
	// A rebuild after main moved during a passing test retests only if the new commits
	// touch the overlap.
	tested := merge.Tested(ctx)
	if tested.Tip != "" {
		if tested.Tip == tip {
			return nil
		}
		since, err := changedFiles(ctx, repoRoot, tested.Tip, tip)
		if err != nil {
			return fmt.Errorf("%w: read diff since tested tip: %w", merge.ErrEnvironment, err)
		}
		overlap, err := overlappingPackages(ctx, scratch, common, since)
		if err != nil {
			return fmt.Errorf("%w: packages since tested tip: %w", merge.ErrEnvironment, err)
		}
		if len(overlap) == 0 {
			tested.Tip = tip
			return nil
		}
	}

	spec := "go test -count=1 " + strings.Join(deliveryPkgs, " ")
	check := domain.Check{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: spec}
	cache, _ := ctx.Value(combinedCacheKey{}).(combinedCache)
	ctx, done := cache.observeCheck(ctx, check.ID)
	defer done()
	env := cache.commandEnv(check)
	res, err := plugin.RunScopedGoTest(ctx, scratch, env, spec, nil)
	if errors.Is(err, plugin.ErrShellUnsupported) {
		return fmt.Errorf("%w: %w", merge.ErrEnvironment, err)
	}
	if ctx.Err() != nil {
		if res.TimeLimit > 0 {
			row := cache.failedCheck(ctx, tempRef, check, res)
			return &merge.CombinedTimeout{Tip: tip, Check: row.FailureReason()}
		}
		return ctx.Err()
	}
	if res.ExitCode == 0 && err == nil {
		if declared && cache.record != nil {
			cache.record(ctx, scratch, check, res)
		}
		tested.Tip = tip
		return nil
	}
	if timeout := plugin.ScopedGoTimeout(res); timeout != nil {
		return &merge.CombinedTimeout{Tip: tip, Timeout: *timeout, Check: cache.failedCheck(ctx, tempRef, check, res).FailureReason()}
	}
	regressions, runnable := plugin.JudgeScoped(ctx, scratch, tip, spec, env, res)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !runnable {
		return fmt.Errorf("%w: combined test could not run (exit %d)", merge.ErrEnvironment, res.ExitCode)
	}
	if len(regressions) == 0 {
		return nil
	}
	tests := plugin.FailingTests(res.Stdout + res.Stderr)
	failures := make([]string, 0, len(regressions))
	for _, pkg := range regressions {
		if names := tests[pkg]; len(names) > 0 {
			pkg += ": " + strings.Join(names, ", ")
		}
		failures = append(failures, pkg)
	}
	return &merge.CombinedFailure{Tip: tip, Failures: failures, Checks: []merge.BatchCheck{cache.failedCheck(ctx, tempRef, check, res)}}
}

// verifierEnv is the environment of a verifier run: the node's CPU share per verifier run.
func verifierEnv() []string {
	cores := CurrentMachine().UsableCores()
	cpu := map[string]string{}
	plugin.CapCPU(cpu, cores, max(1, cores/8))
	return plugin.MergeEnv(nil, cpu)
}

func hasGoFile(files []string) bool {
	return slices.ContainsFunc(files, func(f string) bool { return strings.HasSuffix(f, ".go") })
}

func isScopedCheck(check domain.Check) bool {
	return check.ID == domain.ScopedCheckID && check.Spec == domain.ScopedCheckSpec
}

func documentationOnly(paths []string) bool {
	return !slices.ContainsFunc(paths, func(path string) bool { return !domain.IsDocFile(path) })
}

// overlappingPackages uses the same reverse dependencies as the scoped verifier.
// Changes besides Go and documentation files may affect any package.
func overlappingPackages(ctx context.Context, dir string, scope, paths []string) ([]string, error) {
	paths = slices.DeleteFunc(slices.Clone(paths), domain.IsDocFile)
	if slices.ContainsFunc(paths, func(path string) bool { return !strings.HasSuffix(path, ".go") }) {
		return scope, nil
	}
	if len(paths) == 0 || len(scope) == 0 {
		return nil, nil
	}
	packages, err := ScopedTestPackages(ctx, dir, paths)
	return slices.DeleteFunc(slices.Clone(scope), func(pkg string) bool { return !slices.Contains(packages, pkg) }), err
}
