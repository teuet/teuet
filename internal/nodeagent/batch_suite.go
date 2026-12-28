package nodeagent

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// goLandingBase records module ranges after publication, without running Go in the merge lease.
func goLandingBase(ctx context.Context, head string) string {
	root, delivery := merge.PublicationCheckout(ctx)
	if root == "" || delivery == head {
		return ""
	}
	raw, err := merge.RunGit(ctx, root, "ls-tree", "-rz", "--name-only", head)
	if err != nil {
		return ""
	}
	files := strings.Split(raw, "\x00")
	if !slices.Contains(files, "go.mod") {
		return ""
	}
	// Only files belonging to the root module can make the short pass due.
	packages, _ := changedFilePackages("", files)
	for _, file := range files {
		if dir, ok := strings.CutSuffix(file, "/go.mod"); ok {
			prefix := "/" + dir
			maps.DeleteFunc(packages, func(pkg string, _ bool) bool {
				return pkg == prefix || strings.HasPrefix(pkg, prefix+"/")
			})
		}
	}
	maps.DeleteFunc(packages, func(pkg string, _ bool) bool {
		return pkg == "/vendor" || strings.HasPrefix(pkg, "/vendor/")
	})
	if len(packages) == 0 {
		return ""
	}
	base, _ := gitLine(ctx, root, "merge-base", head, delivery)
	return base
}

func shortBatchChecks(ctx context.Context, checkout string, payload verifyBriefPayload) ([]domain.Check, error) {
	// Go still links every test binary when an executor is supplied. The
	// executor exits successfully without starting the binaries.
	checks := []domain.Check{{ID: kernel.BatchGoBuild, Kind: domain.CheckProbe, Required: true,
		Spec: "go test -exec=true ./..."}}
	bases := slices.Compact(slices.Sorted(slices.Values(payload.BatchBases)))
	if len(bases) == 0 {
		return checks, nil
	}
	base := bases[0]
	var err error
	if len(bases) > 1 {
		base, err = gitLine(ctx, checkout, append([]string{"merge-base", "--octopus"}, bases...)...)
		if err != nil {
			return nil, err
		}
	}
	raw, err := merge.RunGit(ctx, checkout, "diff", "--name-only", "-z", "--no-renames", "--diff-filter=AMT", base, payload.BatchHead)
	if err != nil {
		return nil, err
	}
	files := slices.DeleteFunc(strings.Split(raw, "\x00"), func(file string) bool {
		return !strings.HasSuffix(file, "_test.go")
	})
	if len(files) == 0 {
		return checks, nil
	}
	module, err := readModulePath(checkout)
	if err != nil {
		return checks, nil // the compile check reports module errors
	}
	const testFiles = `{{range .TestGoFiles}}{{$.ImportPath}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$.ImportPath}}/{{.}}{{"\n"}}{{end}}`
	active, err := goList(ctx, checkout, "-f", testFiles, "./...")
	if err != nil {
		return nil, err
	}
	slices.Sort(active)
	tests := map[string][]string{}
	for _, file := range files {
		name := module + "/" + file
		if _, ok := slices.BinarySearch(active, name); !ok {
			continue
		}
		pkg := name[:strings.LastIndexByte(name, '/')]
		before, _ := merge.RunGit(ctx, checkout, "show", base+":"+file)
		after, err := merge.RunGit(ctx, checkout, "show", payload.BatchHead+":"+file)
		if err != nil {
			return nil, err
		}
		old := batchTestDeclarations(before)
		for name, text := range batchTestDeclarations(after) {
			if old[name] != text {
				tests[pkg] = append(tests[pkg], name)
			}
		}
	}
	if len(tests) > 0 {
		spec := plugin.NarrowGoTest("go test ./...", tests, false)
		if spec != "" {
			checks = append(checks, domain.Check{ID: kernel.BatchGoTests, Kind: domain.CheckProbe, Required: true, Spec: spec})
		}
	}
	return checks, nil
}

func batchTestDeclarations(source string) map[string]string {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "", source, parser.SkipObjectResolution)
	tests := map[string]string{}
	if err != nil {
		return tests // the module compile reports malformed source
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		for _, prefix := range []string{"Test", "Example", "Fuzz"} {
			if suffix, ok := strings.CutPrefix(fn.Name.Name, prefix); ok {
				first, _ := utf8.DecodeRuneInString(suffix)
				if !unicode.IsLower(first) && fn.Name.Name != "TestMain" {
					tests[fn.Name.Name] = source[files.Position(fn.Pos()).Offset:files.Position(fn.End()).Offset]
				}
			}
		}
	}
	return tests
}

func (a *agent) traceBatchFailures(ctx context.Context, payload verifyBriefPayload, head, checkout string, run domain.Run, checks []domain.Check, probes []kernel.ProbeEvidence, failedTests map[domain.ID]map[string][]string, addEvidence func(plugin.VerifyResult) domain.Hash) {
	type search struct {
		probe   *kernel.ProbeEvidence
		failure *kernel.BatchFailure
		trial   func(string) domain.VerificationResult
	}
	var searches []search
	for i := range probes {
		probe := &probes[i]
		if probe.Result != domain.VerificationFail {
			continue
		}
		failure := &kernel.BatchFailure{Reason: kernel.BatchUnconfirmed}
		probe.BatchFailure = failure
		req := plugin.VerifyRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, IntentRev: run.IntentRev,
			Fresh:    true,
			OnOutput: func() { a.touchLastEvent(run.ID, run.LeaseEpoch, a.now()) },
		}
		for _, check := range checks {
			if check.ID == probe.CheckID {
				req.Check = check
				break
			}
		}
		spec, tests := req.Check.Spec, failedTests[probe.CheckID]
		if probe.CheckID == kernel.BatchGoTests {
			spec = "go test ./..."
		}
		packages := len(tests)
		dropUnnamedTests(tests)
		var narrowed string
		if len(tests) == packages {
			narrowed = plugin.NarrowGoTest(spec, tests, true)
		}
		if narrowed != "" {
			req.Check.Spec = narrowed
		} else {
			tests = nil
		}
		retry, repeated, diagnostics := a.batchTrial(ctx, checkout, head, head, run, req, tests, addEvidence)
		failure.Trials = append(failure.Trials, retry)
		switch retry.Result {
		case domain.VerificationPass:
			probe.Result = domain.VerificationPass
			failure.Reason = kernel.BatchFlaky
			continue
		case domain.VerificationFail:
		default:
			probe.Result = domain.VerificationInconclusive
			continue
		}
		failure.Reason = kernel.BatchKnown
		addSearch := func(target map[string][]string) {
			failure.Reason = kernel.BatchUnconfirmed
			request := req
			if len(target) != 0 {
				request.Check.Spec = plugin.NarrowGoTest(spec, target, true)
			}
			trace := &kernel.BatchFailure{Trials: []kernel.BatchTrial{retry}}
			trial := func(commit string) domain.VerificationResult {
				result, _, _ := a.batchTrial(ctx, checkout, head, commit, run, request, target, addEvidence)
				trace.Trials = append(trace.Trials, result)
				return result.Result
			}
			searches = append(searches, search{probe: probe, failure: trace, trial: trial})
		}
		if len(repeated) == 0 {
			for _, line := range diagnostics {
				if !kernel.BatchFailureKnown(payload.BatchKnownTests, probe.CheckID, "# "+line) {
					failure.Diagnostics = append(failure.Diagnostics, line)
				}
			}
			if len(failure.Diagnostics) > 0 || len(diagnostics) == 0 &&
				!kernel.BatchFailureKnown(payload.BatchKnownTests, probe.CheckID, "") {
				addSearch(nil)
			}
			continue
		}
		for _, pkg := range slices.Sorted(maps.Keys(repeated)) {
			for _, name := range slices.Compact(slices.Sorted(slices.Values(repeated[pkg]))) {
				test := strings.TrimSpace(pkg + " " + name)
				if kernel.BatchFailureKnown(payload.BatchKnownTests, probe.CheckID, test) {
					continue
				}
				failure.Tests = append(failure.Tests, test)
				if len(tests) > 0 {
					addSearch(map[string][]string{pkg: {name}})
				}
			}
		}
		if len(tests) == 0 && len(failure.Tests) > 0 {
			addSearch(nil)
		}
	}
	if len(searches) == 0 {
		return
	}
	commits, reason := batchHistory(ctx, checkout, payload.BatchGreenCommit, head, payload.BatchMergeCommits)
	parent := func(commit string) (string, error) {
		return gitLine(ctx, checkout, "rev-parse", "--verify", commit+"^1")
	}
	for _, s := range searches {
		// The existing receipt names one boundary per check. Try each reproduced
		// test independently until a boundary is verified.
		if s.probe.BatchFailure.Culprit != "" {
			continue
		}
		s.failure.Reason = traceBatchFailure(s.failure, commits, reason, head, s.trial, parent)
		if s.failure.Culprit != "" || len(s.probe.BatchFailure.Trials) == 1 {
			s.failure.Tests = s.probe.BatchFailure.Tests
			s.failure.Diagnostics = s.probe.BatchFailure.Diagnostics
			s.probe.BatchFailure = s.failure
		}
	}
}

func (a *agent) batchTrial(ctx context.Context, checkout, head, commit string, run domain.Run, req plugin.VerifyRequest, tests map[string][]string, addEvidence func(plugin.VerifyResult) domain.Hash) (kernel.BatchTrial, map[string][]string, []string) {
	trial := kernel.BatchTrial{Commit: commit, Result: domain.VerificationInconclusive}
	res, err := a.verifyBatchTrial(ctx, checkout, commit, run, req)
	if err != nil || res.ReusedFrom != "" {
		return trial, nil, nil
	}
	trial.Result, trial.Evidence = res.Result, addEvidence(res)
	if len(tests) == 0 {
		dropUnnamedTests(res.FailedTests)
		return trial, res.FailedTests, res.CompilerDiagnostics
	}
	if commit != head && (len(tests[res.MissingTestPackage]) != 0 ||
		res.Result == domain.VerificationInconclusive && res.Execution != nil && res.Execution.ExitCode == 0) {
		// A historical checkout may predate the selected test or its package.
		trial.Result = domain.VerificationPass
		return trial, nil, nil
	}
	if res.Result != domain.VerificationFail {
		return trial, nil, nil
	}
	dropUnnamedTests(res.FailedTests)
	repeated := repeatedBatchTests(tests, res.FailedTests)
	switch {
	case len(res.FailedTests) == 0:
		trial.Result = domain.VerificationInconclusive
	case len(repeated) == 0:
		trial.Result = domain.VerificationPass
	}
	return trial, repeated, nil
}

func (a *agent) verifyBatchTrial(ctx context.Context, checkout, commit string, run domain.Run, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	ctx, path, cleanup, err := merge.CheckoutScratch(ctx, checkout, commit, "teuet-replay-")
	if err != nil {
		return plugin.VerifyResult{}, err
	}
	defer cleanup()
	req.Worktree, req.Commit = path, commit
	return a.verifyCheck(ctx, run, req)
}

func dropUnnamedTests(tests map[string][]string) {
	maps.DeleteFunc(tests, func(_ string, names []string) bool { return len(names) == 0 })
}

func repeatedBatchTests(first, second map[string][]string) map[string][]string {
	matches := make(map[string][]string)
	for pkg, tests := range first {
		if tests := plugin.MatchingTests(tests, second[pkg]); len(tests) > 0 {
			matches[pkg] = tests
		}
	}
	return matches
}

// batchHistory orders the recorded merges by Git history between green and the tested head.
func batchHistory(ctx context.Context, checkout, green, head string, merges []string) ([]string, string) {
	if !domain.ValidOID(green) {
		return nil, kernel.BatchNoGreen
	}
	if green == head {
		return []string{green}, ""
	}
	raw, err := merge.RunGit(ctx, checkout, "rev-list", "--first-parent", "--reverse", green+".."+head)
	commits := strings.Fields(raw)
	if err != nil || len(commits) == 0 {
		return nil, kernel.BatchHistoryLost
	}
	parent, err := gitLine(ctx, checkout, "rev-parse", commits[0]+"^1")
	if err != nil || parent != green {
		return nil, kernel.BatchHistoryLost
	}
	landed := make(map[string]bool, len(merges))
	for _, commit := range merges {
		landed[commit] = true
	}
	landed[head] = true // the tested head can include commits outside the ledger
	commits = slices.DeleteFunc(commits, func(commit string) bool { return !landed[commit] })
	return append([]string{green}, commits...), ""
}

func traceBatchFailure(failure *kernel.BatchFailure, history []string, historyReason, head string, trial func(string) domain.VerificationResult, parent func(string) (string, error)) string {
	if historyReason != "" {
		return historyReason
	}
	if len(history) == 1 {
		return kernel.BatchAlreadyRed
	}
	switch trial(history[0]) {
	case domain.VerificationFail:
		return kernel.BatchAlreadyRed
	case domain.VerificationPass:
	default:
		return kernel.BatchUnconfirmed
	}

	good, bad := 0, len(history)-1
	for bad-good > 1 {
		mid := good + (bad-good)/2
		switch trial(history[mid]) {
		case domain.VerificationPass:
			good = mid
		case domain.VerificationFail:
			bad = mid
		default:
			return kernel.BatchUnconfirmed
		}
	}
	// The failing observation is the head retry or a midpoint. Repeat the midpoint
	// and check its actual parent again, even when that parent passed in the search.
	if history[bad] != head {
		switch trial(history[bad]) {
		case domain.VerificationPass:
			return kernel.BatchFlaky
		case domain.VerificationFail:
		default:
			return kernel.BatchUnconfirmed
		}
	}
	previous, err := parent(history[bad])
	if err != nil {
		return kernel.BatchHistoryLost
	}
	switch trial(previous) {
	case domain.VerificationPass:
		failure.Culprit = history[bad]
		return ""
	case domain.VerificationFail:
		return kernel.BatchParentRed
	default:
		return kernel.BatchUnconfirmed
	}
}
