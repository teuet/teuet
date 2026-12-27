package nodeagent

import (
	"context"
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
