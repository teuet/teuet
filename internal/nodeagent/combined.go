package nodeagent

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// testCombined tests a delivery replayed onto a tip that moved past its base (SPEC §4.9).
// It runs go test for the packages the delivery affects, on the replayed tree, but only
// when main's own commits since the merge base affect one of them too: two changes that
// share no package cannot fail together through a test. A failure is judged like a scoped
// verifier run (plugin.JudgeScoped): only a package that fails twice here and passes on the
// tip rejects the delivery, with *merge.CombinedFailure. A repository without a go.mod at
// its root, and a delivery or tip without Go changes, run nothing.
func (g *localMergeGit) testCombined(ctx context.Context, repoRoot, tempRef, tip, commit string) error {
	if _, err := merge.RunGit(ctx, repoRoot, "cat-file", "-e", tempRef+":go.mod"); err != nil {
		return nil
	}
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
	if !hasGoFile(delivery) || !hasGoFile(moved) {
		return nil
	}
	scratch, remove, err := scratchWorktree(ctx, repoRoot, tempRef)
	if err != nil {
		return fmt.Errorf("%w: %w", merge.ErrEnvironment, err)
	}
	defer func() { _ = remove() }()

	deliveryPkgs, err := ScopedTestPackages(ctx, scratch, delivery)
	if err != nil {
		return fmt.Errorf("%w: delivery packages: %w", merge.ErrEnvironment, err)
	}
	movedPkgs, err := ScopedTestPackages(ctx, scratch, moved)
	if err != nil {
		return fmt.Errorf("%w: main packages: %w", merge.ErrEnvironment, err)
	}
	common := slices.DeleteFunc(slices.Clone(deliveryPkgs), func(p string) bool { return !slices.Contains(movedPkgs, p) })
	if len(common) == 0 {
		return nil
	}
	// A rebuild after main moved during a passing test retests only if the new commits
	// touch the overlap.
	tested := merge.Tested(ctx)
	if tested != nil && *tested != "" {
		if *tested == tip {
			return nil
		}
		since, err := changedFiles(ctx, repoRoot, *tested, tip)
		if err != nil {
			return fmt.Errorf("%w: read diff since tested tip: %w", merge.ErrEnvironment, err)
		}
		sincePkgs, err := ScopedTestPackages(ctx, scratch, since)
		if err != nil {
			return fmt.Errorf("%w: packages since tested tip: %w", merge.ErrEnvironment, err)
		}
		if !slices.ContainsFunc(common, func(p string) bool { return slices.Contains(sincePkgs, p) }) {
			*tested = tip
			return nil
		}
	}

	spec := "go test -count=1 " + strings.Join(deliveryPkgs, " ")
	env := verifierEnv()
	res, err := plugin.RunDetachedCommand(ctx, scratch, env, nil, 0, "sh", "-c", spec)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if res.ExitCode == 0 && err == nil {
		if tested != nil {
			*tested = tip
		}
		return nil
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
	tests := failingTests(res.Stdout + res.Stderr)
	failures := make([]string, 0, len(regressions))
	for _, pkg := range regressions {
		if names := tests[pkg]; len(names) > 0 {
			pkg += ": " + strings.Join(names, ", ")
		}
		failures = append(failures, pkg)
	}
	return &merge.CombinedFailure{Tip: tip, Failures: failures}
}

// verifierEnv is the environment of a verifier run: the node's CPU share per verifier slot.
func verifierEnv() []string {
	cpu := map[string]string{}
	plugin.CapCPU(cpu, runtime.NumCPU(), max(1, runtime.NumCPU()/8))
	return plugin.MergeEnv(nil, cpu)
}

func hasGoFile(files []string) bool {
	return slices.ContainsFunc(files, func(f string) bool { return strings.HasSuffix(f, ".go") })
}

var (
	failedTestLine = regexp.MustCompile(`^--- FAIL: (\S+)`)
	packageResult  = regexp.MustCompile(`^(?:FAIL|ok)\s+(\S+)`)
)

// failingTests maps each package to the top-level tests `go test` printed as failed. The
// output of one package is printed together and ends with its FAIL or ok line.
func failingTests(output string) map[string][]string {
	byPkg := map[string][]string{}
	var pending []string
	for line := range strings.SplitSeq(output, "\n") {
		if m := failedTestLine.FindStringSubmatch(line); m != nil {
			pending = append(pending, m[1])
		} else if m := packageResult.FindStringSubmatch(line); m != nil {
			byPkg[m[1]] = pending
			pending = nil
		}
	}
	return byPkg
}
