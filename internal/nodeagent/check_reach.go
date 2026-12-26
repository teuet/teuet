package nodeagent

import (
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

func declaredRead(check domain.Check, file string) bool {
	for pattern := range strings.SplitSeq(check.Reads, "\n") {
		if match, err := path.Match(pattern, file); match || err != nil {
			return true
		}
	}
	return false
}

const unaffectedChecks = "no changed check inputs or shared Go packages"

// changedCheckInput judges actual Git paths against the checked snapshot.
func changedCheckInput(ctx context.Context, root, checked string, delivery, moved []string, checks []domain.Check) string {
	// An explicit scoped check owns its declaration. The implicit check uses
	// the command declarations together for reads outside Go's package graph.
	scopedReads := len(checks) > 0 && !slices.ContainsFunc(checks, func(check domain.Check) bool {
		return check.Reads == ""
	})
	var worktree string
	var cleanup func() error
	defer func() {
		if cleanup != nil {
			_ = cleanup()
		}
	}()
	checkout := func() bool {
		if worktree != "" {
			return true
		}
		var err error
		worktree, cleanup, err = scratchWorktree(ctx, root, checked)
		return err == nil
	}
	for _, check := range checks {
		id := string(check.ID)
		if check.Kind != domain.CheckProbe || check.FailOnBase {
			return id + " needs fresh evidence on the new base"
		}
		if check.Reads != "" && slices.ContainsFunc(moved, func(file string) bool { return declaredRead(check, file) }) {
			return "the replay changes declared inputs of " + id
		}
		if isScopedCheck(check) {
			scopedReads = check.Reads != ""
			continue
		}
		env, flags, packages := domain.NamedGoTest(check.Spec)
		if len(packages) == 0 {
			if check.Reads == "" {
				return "the inputs of " + id + " are unknown"
			}
			continue
		}
		if slices.ContainsFunc(moved, goBuildInput) || check.Reads == "" && slices.ContainsFunc(moved, func(file string) bool {
			return !strings.HasSuffix(file, ".go")
		}) {
			return "a changed file could affect " + id
		}
		if len(moved) > 0 && (!checkout() || goTestAffected(ctx, worktree, env, flags, packages, moved)) {
			return "the replay could affect Go packages tested by " + id
		}
	}
	if len(moved) == 0 || !scopedReads && documentationOnly(moved) || !hasGoFile(delivery) {
		return ""
	}
	if _, err := merge.RunGit(ctx, root, "cat-file", "-e", checked+":go.mod"); err != nil {
		return ""
	}
	const scoped = "the replay could affect the scoped Go tests"
	if !checkout() {
		return scoped
	}
	scope, err := ScopedTestPackages(ctx, worktree, delivery)
	if err != nil || slices.ContainsFunc(moved, goBuildInput) {
		return scoped
	}
	if scopedReads {
		if len(scope) > 0 && goTestAffected(ctx, worktree, nil, nil, scope, moved) {
			return scoped
		}
		return ""
	}
	overlap, err := overlappingPackages(ctx, worktree, scope, moved)
	if err != nil || len(overlap) > 0 {
		return scoped
	}
	return ""
}

func goBuildInput(file string) bool {
	switch path.Base(file) {
	case "go.mod", "go.sum", "go.work", "go.work.sum", "modules.txt":
		return true
	}
	return false
}

func goTestAffected(ctx context.Context, dir string, env, flags, packages, moved []string) bool {
	// Dependency directories include test-only imports and local replacements.
	// Embed patterns also cover files read as data outside those directories.
	args := slices.Concat([]string{"list", "-deps", "-test", "-json=Dir,EmbedPatterns,TestEmbedPatterns,XTestEmbedPatterns"}, flags, packages)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(append(cmd.Environ(), merge.CommandEnv(ctx)...), env...)
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for {
		var dep struct {
			Dir                                                  string
			EmbedPatterns, TestEmbedPatterns, XTestEmbedPatterns []string
		}
		if err := dec.Decode(&dep); err != nil {
			return err != io.EOF
		}
		if dep.Dir == "" {
			continue
		}
		rel, err := filepath.Rel(dir, dep.Dir)
		if err != nil {
			return true
		}
		rel = filepath.ToSlash(rel)
		patterns := slices.Concat(dep.EmbedPatterns, dep.TestEmbedPatterns, dep.XTestEmbedPatterns)
		for _, file := range moved {
			parent := path.Dir(file)
			fixtures := path.Join(rel, "testdata")
			if parent == rel && goPackageSource(file) ||
				strings.HasSuffix(file, ".go") && (parent == fixtures || strings.HasPrefix(parent, fixtures+"/")) {
				return true
			}
			for _, pattern := range patterns {
				glob := path.Join(rel, strings.TrimPrefix(pattern, "all:"))
				for candidate := file; candidate != "."; candidate = path.Dir(candidate) {
					if match, err := path.Match(glob, candidate); match || err != nil {
						return true
					}
				}
			}
		}
	}
}

func goPackageSource(file string) bool {
	switch path.Ext(file) {
	case ".go", ".c", ".cc", ".cpp", ".cxx", ".m", ".h", ".hh", ".hpp", ".hxx", ".f", ".F", ".for", ".f90", ".s", ".S", ".sx", ".swig", ".swigcxx", ".syso":
		return true
	}
	return false
}

func checkReplay(ctx context.Context, root, checked string, basis domain.ReplayBasis, replayed, tip string, checks []domain.Check) *domain.CheckReplay {
	if _, err := merge.RunGit(ctx, root, "merge-base", "--is-ancestor", basis.Base, tip); err != nil {
		return nil
	}
	if replayCheckChange(ctx, root, checked, basis.Base, replayed, tip, checks) != "" {
		return nil
	}
	commits, err := merge.RunGit(ctx, root, "rev-list", "--reverse", "--topo-order", basis.Base+".."+tip)
	if err != nil {
		return nil
	}
	return &domain.CheckReplay{Checked: basis, Commits: strings.Fields(commits), Reason: unaffectedChecks}
}

// roundCheckChange compares the checked deliveries replayed with and without the
// proposed branch update. Each replay is private to this node.
func roundCheckChange(ctx context.Context, root, base, tip string, members []merge.Candidate) string {
	checked, replayed := base, tip
	var checks []domain.Check
	for _, member := range members {
		if !domain.ValidOID(member.CommitOID) {
			return "the checking delivery is unavailable for comparison"
		}
		var err error
		checked, err = replayedDelivery(ctx, root, checked, member.CommitOID)
		if err != nil {
			return "the checking delivery could not be replayed"
		}
		replayed, err = replayedDelivery(ctx, root, replayed, member.CommitOID)
		if err != nil {
			return "the checking delivery could not be replayed over this update"
		}
		checks = append(checks, member.Checks...)
	}
	return replayCheckChange(ctx, root, checked, base, replayed, tip, checks)
}

func replayCheckChange(ctx context.Context, root, checked, base, replayed, tip string, checks []domain.Check) string {
	delivery, err := changedFiles(ctx, root, base, checked)
	if err != nil {
		return "the checked delivery could not be compared"
	}
	applied, err := changedFiles(ctx, root, tip, replayed)
	if err != nil || !slices.Equal(delivery, applied) {
		return "the update could change the paths in the checked delivery"
	}
	moved, err := changedFiles(ctx, root, checked, replayed)
	if err != nil {
		return "the replayed tree could not be compared"
	}
	return changedCheckInput(ctx, root, checked, delivery, moved, checks)
}
