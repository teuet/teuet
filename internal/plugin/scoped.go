package plugin

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type scopedEvidence struct {
	Failed            []string         `json:"failed_packages"`
	Rerun             *commandEvidence `json:"rerun,omitempty"`
	WaveringTests     []string         `json:"wavering_tests,omitempty"`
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
	failedTestLine = regexp.MustCompile(`^([ \t]*)--- FAIL: (\S+)`)
	packageResult  = regexp.MustCompile(`^(?:FAIL|ok|\?)\s+(\S+)`)
)

// FailingTests maps each package to the top-level tests `go test` printed as failed. The
// output of one package is printed together and ends with its result line.
func FailingTests(output string) map[string][]string {
	return failingTests(output, false)
}

func failingTests(output string, subtests bool) map[string][]string {
	byPkg := map[string][]string{}
	var pending []string
	for line := range strings.SplitSeq(output, "\n") {
		if m := failedTestLine.FindStringSubmatch(line); m != nil && (subtests || m[1] == "") {
			pending = append(pending, m[2])
		} else if m := packageResult.FindStringSubmatch(line); m != nil {
			byPkg[m[1]] = append(byPkg[m[1]], pending...)
			pending = nil
		}
	}
	return byPkg
}

// MatchingTests returns the failures common to two runs of a package.
func MatchingTests(first, second []string) []string {
	return slices.DeleteFunc(slices.Clone(first), func(name string) bool {
		return !slices.Contains(second, name)
	})
}

// GoTestFailures reads failed packages and their test names from text or JSON output.
func GoTestFailures(res RunCommandResult) map[string][]string {
	output := res.Stdout + "\n" + res.Stderr
	reported := FailingTests(output)
	tests := make(map[string][]string)
	for _, line := range goTestFailLine.FindAllStringSubmatch(output, -1) {
		tests[line[1]] = reported[line[1]]
	}
	for event := range goTestEvents(output) {
		name, _, _ := strings.Cut(event.Test, "/")
		if event.Action == "fail" && event.Package != "" {
			names := tests[event.Package]
			if name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
			tests[event.Package] = names
		}
	}
	if timeout := ScopedGoTimeout(res); timeout != nil {
		for _, test := range timeout.Tests {
			pkg, name, _ := strings.Cut(test, ": ")
			name, _, _ = strings.Cut(name, "/")
			tests[pkg] = append(tests[pkg], name)
		}
	}
	return tests
}

// GoTestPasses names tests observed passing, including in a failing package.
func GoTestPasses(output string) map[string][]string {
	passes := make(map[string][]string)
	failed := GoTestFailures(RunCommandResult{Stdout: output})
	var pending []string
	for line := range strings.SplitSeq(output, "\n") {
		if name, ok := strings.CutPrefix(line, "--- PASS: "); ok {
			name, _, _ = strings.Cut(name, " ")
			pending = append(pending, name)
		} else if m := packageResult.FindStringSubmatch(line); m != nil {
			passes[m[1]] = append(passes[m[1]], pending...)
			pending = nil
		}
	}
	for event := range goTestEvents(output) {
		if event.Action == "pass" && event.Test != "" && event.Package != "" {
			passes[event.Package] = append(passes[event.Package], event.Test)
		}
	}
	for pkg, names := range passes {
		passes[pkg] = slices.DeleteFunc(names, func(name string) bool {
			return slices.Contains(failed[pkg], name)
		})
	}
	return passes
}

// GoCompilerDiagnostics names build errors even when no test can run.
func GoCompilerDiagnostics(output string) []string {
	var lines []string
	for event := range goTestEvents(output) {
		if event.Action == "build-output" {
			output += "\n" + event.Output
		}
	}
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if GoSourceErrorLine.MatchString(line) || strings.HasPrefix(line, "go: ") {
			line, _ = domain.RedactText(line)
			redacted, _ := scanAndRedactSecrets([]byte(line))
			lines = append(lines, string(redacted))
		}
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

var GoSourceErrorLine = regexp.MustCompile(`^\S+\.go:\d+:`)

func missingGoTestPackage(pkg, output string) bool {
	missing := func(line string) bool {
		return strings.HasPrefix(line, "no required module provides package "+pkg+";") ||
			strings.HasPrefix(line, "package "+pkg+" is not in std (")
	}
	for line := range strings.SplitSeq(output, "\n") {
		if missing(line) {
			return true
		}
	}
	for event := range goTestEvents(output) {
		if (event.Package == pkg || event.ImportPath == pkg) && missing(event.Output) {
			return true
		}
	}
	return false
}

func (req VerifyRequest) runScopedRetry(ctx context.Context, dir string, env []string, tests map[string][]string) (RunCommandResult, error) {
	limit := scopedGoTimeout(ctx, env, time.Now())
	spec := NarrowGoTest(req.Check.Spec, tests, false, "-timeout="+limit.String(), "-json=false")
	if spec == "" {
		return req.runCommand(ctx, dir, env, req.Check.Spec)
	}
	return runScopedGoCommand(ctx, dir, env, spec, req.OnOutput, limit)
}

// Unrunnable reports whether an exit code says that the command itself could not run.
func Unrunnable(code int) bool { return code == 126 || code == 127 || code < 0 }

// judgeScoped reruns failed packages without reuse and compares reproduced failures with the base.
func (v *commandVerifier) judgeScoped(ctx context.Context, req VerifyRequest, env []string, first RunCommandResult) (*scopedEvidence, domain.VerificationResult) {
	e := &scopedEvidence{Failed: failedPackages(req.Check.Spec, first.Stdout, first.Stderr)}
	incomplete := incompleteGoOutput(first.Stdout, first.Stderr)
	if len(e.Failed) == 0 && !incomplete {
		e.Reason = "the failed command names no package"
		return e, domain.VerificationFail
	}
	firstTests := failingTests(first.Stdout+"\n"+first.Stderr, true)
	retryTests := make(map[string][]string, len(e.Failed))
	if incomplete {
		// Even a package result may have been lost. Retry the full scope without selectors.
		if cmd, ok := domain.ParseGoTestForRetry(req.Check.Spec); ok {
			for _, pkg := range cmd.Packages {
				retryTests[pkg] = nil
			}
		}
	} else {
		for _, pkg := range e.Failed {
			retryTests[pkg] = firstTests[pkg]
		}
	}
	rerun, err := req.runScopedRetry(ctx, req.Worktree, env, retryTests)
	e.Rerun = capturedCommand(rerun)
	if err != nil {
		e.Rerun.Error = err.Error()
	}
	rerunTests := failingTests(rerun.Stdout+"\n"+rerun.Stderr, true)
	if ctx.Err() != nil || Unrunnable(rerun.ExitCode) || err != nil && rerun.ExitCode == 0 ||
		slices.ContainsFunc(e.Failed, func(pkg string) bool { _, ok := rerunTests[pkg]; return !ok }) {
		e.Reason = "the second run could not complete"
		return e, domain.VerificationInconclusive
	}
	if incompleteGoOutput(rerun.Stdout, rerun.Stderr) {
		e.Reason = "the second run omitted Go test failures"
		return e, domain.VerificationInconclusive
	}
	repeated := failedPackages(req.Check.Spec, rerun.Stdout, rerun.Stderr)
	if rerun.ExitCode != 0 && len(repeated) == 0 {
		e.Reason = "the second run failed without naming a package"
		return e, domain.VerificationFail
	}
	if incomplete {
		for _, pkg := range repeated {
			if !slices.Contains(e.Failed, pkg) {
				e.Failed = append(e.Failed, pkg)
			}
		}
		// The complete retry supplies the names to compare with the base.
		firstTests = rerunTests
	}
	for _, pkg := range e.Failed {
		a, b := firstTests[pkg], rerunTests[pkg]
		failed := slices.Contains(repeated, pkg)
		if !failed || len(b) > 0 {
			for _, name := range a {
				if !failed || !slices.Contains(b, name) {
					e.WaveringTests = append(e.WaveringTests, name)
				}
			}
		}
		if !failed || len(a) > 0 && len(b) > 0 && len(MatchingTests(a, b)) == 0 {
			e.Unstable = append(e.Unstable, pkg)
		}
	}
	if len(e.Unstable) == len(e.Failed) {
		e.Reason = "no package reproduced its failure"
		return e, domain.VerificationPass
	}
	if !domain.ValidOID(req.BaseOID) {
		e.Reason = "no base commit to compare against"
		return e, domain.VerificationFail
	}
	ctx, scratch, cleanup, err := checkoutBase(ctx, req)
	if err != nil {
		e.Reason = "base unavailable: " + err.Error()
		return e, domain.VerificationFail
	}
	defer cleanup()
	module, _ := req.runCommand(ctx, req.Worktree, env, "go list -m")
	if module.ExitCode != 0 {
		e.Reason = "module path unavailable"
		return e, domain.VerificationFail
	}
	modulePath := strings.TrimSpace(module.Stdout)
	repeated = slices.DeleteFunc(repeated, func(pkg string) bool { return slices.Contains(e.Unstable, pkg) })
	baseTargets := make(map[string][]string, len(repeated))
	for _, pkg := range repeated {
		if PackageExists(scratch, modulePath, pkg) {
			names := MatchingTests(firstTests[pkg], rerunTests[pkg])
			if len(names) == 0 {
				names = firstTests[pkg]
			}
			baseTargets[pkg] = names
		}
	}
	var base RunCommandResult
	var baseErr error
	if len(baseTargets) > 0 {
		base, baseErr = req.runScopedRetry(ctx, scratch, env, baseTargets)
	}
	output := base.Stdout + "\n" + base.Stderr
	baseTests := failingTests(output, true)
	baseFailed := failedPackages(req.Check.Spec, output)
	var skipped, unavailable []string
	unverified := false
	for _, pkg := range repeated {
		names := MatchingTests(firstTests[pkg], rerunTests[pkg])
		_, ran := baseTargets[pkg]
		_, reported := baseTests[pkg]
		if ran && (ctx.Err() != nil || Unrunnable(base.ExitCode) || baseErr != nil && base.ExitCode == 0 || !reported ||
			incompleteGoOutput(base.Stdout, base.Stderr)) {
			unavailable = append(unavailable, pkg+" (base run could not complete)")
			continue
		}
		failed := ran && slices.Contains(baseFailed, pkg)
		if !failed && len(names) == 0 {
			e.Regressions = append(e.Regressions, pkg)
			continue
		}
		var baseNames []string
		if failed {
			baseNames = baseTests[pkg]
			e.SkippedBrokenBase = append(e.SkippedBrokenBase, pkg)
			var reason string
			switch {
			case strings.Contains(output, "FAIL\t"+pkg+" [build failed]") || strings.Contains(output, "FAIL\t"+pkg+" [setup failed]"):
				reason = "base did not build"
			case len(baseNames) == 0:
				reason = "base named no failing tests"
			case len(names) == 0:
				reason = "delivery named no failing tests in one run"
			}
			if reason != "" {
				label := pkg
				if len(names) > 0 {
					label += " (" + strings.Join(names, ", ") + ")"
				}
				skipped = append(skipped, label+" (no verdict: "+reason+")")
				unverified = true
				continue
			}
		}
		for _, name := range names {
			if slices.Contains(baseNames, name) {
				skipped = append(skipped, pkg+"."+name)
			} else {
				e.Regressions = append(e.Regressions, pkg+"."+name)
			}
		}
	}
	var reasons []string
	if len(e.Regressions) > 0 {
		reasons = append(reasons, "regressions: "+strings.Join(e.Regressions, ", "))
	}
	if len(skipped) > 0 {
		reasons = append(reasons, "red on the base already, skipped: "+strings.Join(skipped, ", "))
	}
	if len(unavailable) > 0 {
		reasons = append(reasons, "no verdict: "+strings.Join(unavailable, ", "))
	}
	e.Reason = strings.Join(reasons, "\n")
	switch {
	case len(e.Regressions) > 0:
		return e, domain.VerificationFail
	case unverified || len(unavailable) > 0:
		return e, domain.VerificationInconclusive
	default:
		return e, domain.VerificationPass
	}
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
