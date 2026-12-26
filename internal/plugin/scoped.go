package plugin

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// scopedEvidence records how a failed scoped go test check was judged package by
// package (SPEC §4.11, requirement 1).
type scopedEvidence struct {
	Failed            []string         `json:"failed_packages"`
	Rerun             *commandEvidence `json:"rerun,omitempty"`
	Regressions       []string         `json:"regressions,omitempty"`
	Unstable          []string         `json:"unstable,omitempty"`
	SkippedBrokenBase []string         `json:"skipped_broken_base,omitempty"`
	Reason            string           `json:"reason"`
}

var goTestFailLine = regexp.MustCompile(`(?m)^FAIL[ \t]+(\S+)`)

// failedPackages names the packages of spec's `go test` command that output reports as
// failed, including those that did not build or load.
func failedPackages(spec string, outputs ...string) []string {
	inScope := map[string]bool{}
	for _, f := range strings.Fields(spec) {
		inScope[f] = true
	}
	var failed []string
	for _, out := range outputs {
		for _, m := range goTestFailLine.FindAllStringSubmatch(out, -1) {
			if inScope[m[1]] && !slices.Contains(failed, m[1]) {
				failed = append(failed, m[1])
			}
		}
	}
	return failed
}

var (
	failedTestLine = regexp.MustCompile(`^--- FAIL: (\S+)`)
	packageResult  = regexp.MustCompile(`^(?:FAIL|ok)\s+(\S+)`)
)

// FailingTests maps each package to the top-level tests `go test` printed as failed. The
// output of one package is printed together and ends with its FAIL or ok line.
func FailingTests(output string) map[string][]string {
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

// unstable reports whether both runs of a package named failing tests and share none. A run
// that failed without naming a test (build failure, panic, timeout) is never unstable.
func unstable(first, second []string) bool {
	return len(first) > 0 && len(second) > 0 &&
		!slices.ContainsFunc(first, func(name string) bool { return slices.Contains(second, name) })
}

func goTestCommand(pkgs ...string) string {
	return "go test -count=1 " + strings.Join(pkgs, " ")
}

// Unrunnable reports whether an exit code says that the command itself could not run.
func Unrunnable(code int) bool { return code == 126 || code == 127 || code < 0 }

// judgeScoped decides whether a failed scoped check holds a regression: a package that
// fails again on a second delivery run, in the same test or without naming one, and passes
// on the base. A package whose two runs name different tests is unstable, not a regression.
// A package that also fails on the base is skipped; a pass on the second run, a base that
// cannot be obtained or run, and a failure naming no package stay evidence. A package with
// no base counts as a regression once it fails twice. Reruns call runCommand directly, so
// no cached result can stand in for them.
func (v *commandVerifier) judgeScoped(ctx context.Context, req VerifyRequest, env []string, first RunCommandResult) (*scopedEvidence, bool) {
	e := &scopedEvidence{Failed: failedPackages(req.Check.Spec, first.Stdout, first.Stderr)}
	if len(e.Failed) == 0 {
		e.Reason = "the failed command names no package"
		return e, false
	}
	spec := goTestCommand(e.Failed...)
	rerun, err := req.runCommand(ctx, req.Worktree, env, spec)
	e.Rerun = &commandEvidence{ExitCode: rerun.ExitCode, Stdout: rerun.Stdout, Stderr: rerun.Stderr}
	if err != nil {
		e.Rerun.Error = err.Error()
	}
	if ctx.Err() != nil || Unrunnable(rerun.ExitCode) {
		e.Reason = "the second run could not complete"
		return e, false
	}
	repeated := failedPackages(spec, rerun.Stdout, rerun.Stderr)
	if rerun.ExitCode == 0 || len(repeated) == 0 {
		e.Reason = "no package failed on the second run"
		return e, false
	}
	firstTests := FailingTests(first.Stdout + first.Stderr)
	rerunTests := FailingTests(rerun.Stdout + rerun.Stderr)
	for _, pkg := range repeated {
		if unstable(firstTests[pkg], rerunTests[pkg]) {
			e.Unstable = append(e.Unstable, pkg)
		}
	}
	if !domain.ValidOID(req.BaseOID) {
		e.Reason = "no base commit to compare against"
		return e, false
	}
	scratch, cleanup, err := checkoutBase(ctx, req)
	if err != nil {
		e.Reason = "base unavailable: " + err.Error()
		return e, false
	}
	defer cleanup()
	module, _ := req.runCommand(ctx, req.Worktree, env, "go list -m")
	if module.ExitCode != 0 {
		e.Reason = "module path unavailable"
		return e, false
	}
	modulePath := strings.TrimSpace(module.Stdout)
	for _, pkg := range repeated {
		var base RunCommandResult // a package new in the delivery counts as passing
		if PackageExists(scratch, modulePath, pkg) {
			base, _ = req.runCommand(ctx, scratch, env, goTestCommand(pkg))
		}
		switch {
		case ctx.Err() != nil || Unrunnable(base.ExitCode):
			// The base could not be run for this package: evidence only.
		case base.ExitCode != 0:
			e.SkippedBrokenBase = append(e.SkippedBrokenBase, pkg)
		case !slices.Contains(e.Unstable, pkg):
			e.Regressions = append(e.Regressions, pkg)
		}
	}
	e.Reason = fmt.Sprintf("%d regression(s), %d unstable package(s), %d package(s) skipped because the base is broken", len(e.Regressions), len(e.Unstable), len(e.SkippedBrokenBase))
	return e, len(e.Regressions) > 0
}

// JudgeScoped applies judgeScoped to a failed `go test` run the caller made itself in
// worktree, against baseOID: it returns the packages judged a regression, so a caller
// outside the verifier judges failures the same way. runnable is false when the command
// could not run at all.
func JudgeScoped(ctx context.Context, worktree, baseOID, spec string, env []string, first RunCommandResult) (regressions []string, runnable bool) {
	if Unrunnable(first.ExitCode) {
		return nil, false
	}
	req := VerifyRequest{Worktree: worktree, BaseOID: baseOID, Check: domain.Check{ID: domain.ScopedCheckID, Spec: spec}}
	e, _ := (&commandVerifier{}).judgeScoped(ctx, req, env, first)
	return e.Regressions, true
}

// PackageExists reports whether the package's directory holds Go files in the checkout of
// its module at root. A package outside the module path is assumed to exist.
func PackageExists(root, modulePath, pkg string) bool {
	rel, ok := strings.CutPrefix(pkg, modulePath)
	if !ok {
		return true
	}
	files, _ := filepath.Glob(filepath.Join(root, strings.TrimPrefix(rel, "/"), "*.go"))
	return len(files) > 0
}
