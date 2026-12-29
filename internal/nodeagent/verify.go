package nodeagent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// ScopedTestPackages computes the Go package set a scoped verifier run tests for a
// delivery: the packages whose files changed plus every package that depends on one
// of them, forward or transitively (including test-only imports), discovered by
// running `go list -deps -test` package by package across the module (SPEC §4,
// requirement 1: verification that scales). A node that scoped every delivery to the
// whole suite re-ran it on every verifier lease regardless of size; this bounds each
// run to the packages the change could actually affect.
//
// changedFiles are repository-relative paths (forward slashes); non-Go files are
// ignored. Changed Go fixtures select their nearest enclosing package above testdata.
// A package left without Go files is not returned, but what still depends on it
// is; a package that dropped its import has a changed file itself. A delivery that touches
// no Go file, or leaves nothing to test, returns no packages, so the caller falls back to
// the dossier's own required probes alone.
func ScopedTestPackages(ctx context.Context, moduleDir string, changedFiles []string) ([]string, error) {
	modulePath, err := readModulePath(moduleDir)
	if err != nil {
		return nil, err
	}
	changed, fixtures := changedFilePackages(modulePath, changedFiles)
	if len(changed) == 0 && len(fixtures) == 0 {
		return nil, nil
	}
	all, err := goList(ctx, moduleDir, "./...")
	if err != nil {
		return nil, fmt.Errorf("list module packages: %w", err)
	}
	scope := make(map[string]bool, len(changed))
	for pkg := range changed {
		if plugin.PackageExists(moduleDir, modulePath, pkg) {
			scope[pkg] = true
		}
	}
	for dir := range fixtures {
		for {
			pkg := path.Join(modulePath, dir)
			if slices.Contains(all, pkg) {
				scope[pkg] = true
				break
			}
			if dir == "." {
				break
			}
			dir = path.Dir(dir)
		}
	}
	// The runtime suite builds adapter commands, which cannot be imported by Go tests.
	runtimeSuite := modulePath + "/plugins/runtime"
	if slices.Contains(all, runtimeSuite) {
		for pkg := range scope {
			if strings.HasPrefix(pkg, runtimeSuite+"/") {
				scope[runtimeSuite] = true
				break
			}
		}
	}
	for _, pkg := range all {
		if len(changed) == 0 || scope[pkg] {
			continue
		}
		deps, err := goList(ctx, moduleDir, "-deps", "-test", pkg)
		if err != nil {
			return nil, fmt.Errorf("list test deps of %s: %w", pkg, err)
		}
		for _, dep := range deps {
			if changed[dep] {
				scope[pkg] = true
				break
			}
		}
	}
	out := make([]string, 0, len(scope))
	for pkg := range scope {
		out = append(out, pkg)
	}
	sort.Strings(out)
	return out, nil
}

// changedFilePackages returns changed package paths and directories to search for fixture owners.
// The first directory Go skips determines whether a path belongs to a fixture tree.
func changedFilePackages(modulePath string, changedFiles []string) (packages, fixtures map[string]bool) {
	packages = make(map[string]bool)
	fixtures = make(map[string]bool)
files:
	for _, f := range changedFiles {
		f = filepath.ToSlash(f)
		if !strings.HasSuffix(f, ".go") {
			continue
		}
		dir := path.Dir(f)
		if dir == "." {
			packages[modulePath] = true
			continue
		}
		parts := strings.Split(dir, "/")
		for i, part := range parts {
			switch {
			case part == "testdata":
				fixtures[path.Clean(strings.Join(parts[:i], "/"))] = true
				continue files
			case strings.HasPrefix(part, "_") || strings.HasPrefix(part, "."):
				continue files
			}
		}
		packages[modulePath+"/"+dir] = true
	}
	return packages, fixtures
}

// readModulePath reads the module directive from moduleDir's go.mod: the minimal
// parse this package needs, so it does not take on a new dependency for it (the
// contributor guide keeps this module's dependencies to the standard library plus
// the two drivers it ships with).
func readModulePath(moduleDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(moduleDir, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(rest), nil
		}
	}
	return "", fmt.Errorf("go.mod in %s has no module directive", moduleDir)
}

// goList runs go list with -e: a package that does not load, such as one importing a
// removed package, is still listed, so go test reports it instead of the scoping failing.
func goList(ctx context.Context, dir string, args ...string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "go", append([]string{"list", "-e"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), merge.CommandEnv(ctx)...)
	out, err := cmd.Output()
	merge.ObserveProcess(ctx, cmd.ProcessState, ctx.Err() != nil)
	if err != nil {
		return nil, err
	}
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			lines = append(lines, l)
		}
	}
	return lines, nil
}

// changedFiles lists the paths that differ between two commits of dir's repository.
// An empty to compares against the working files, including untracked files Git would add.
func changedFiles(ctx context.Context, dir, from, to string) ([]string, error) {
	args := []string{"diff", "--name-only", "--no-renames", "-z", from}
	if to != "" {
		args = append(args, to)
	}
	diff, err := merge.RunGit(ctx, dir, append(args, "--")...)
	if err != nil {
		return nil, err
	}
	if to == "" {
		untracked, err := merge.RunGit(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
		if err != nil {
			return nil, err
		}
		diff += untracked
	}
	var files []string
	for _, f := range strings.Split(strings.TrimSuffix(diff, "\x00"), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

// ScopedVerifyCheck builds the additional probe a scoped verifier run adds on top of
// the dossier's own required checks: `go test` over the packages the delivery
// touched and their reverse dependencies (SPEC §4, requirement 1), computed from the
// files changed between baseOID and the worktree's current HEAD. It returns nil when
// there is no base to diff against, the worktree is not a Go module, or the delivery
// touched no Go file or left no package to test -- the caller then runs only its own required probes, same as
// before this existed.
func ScopedVerifyCheck(ctx context.Context, worktree, baseOID string) (*domain.Check, error) {
	return scopedCheck(ctx, worktree, baseOID, "HEAD")
}

// ScopedWorktreeCheck selects the same packages as the verifier would for a commit
// of the worker's current files, using the target commit or ref in this checkout.
func ScopedWorktreeCheck(ctx context.Context, worktree, target string) (*domain.Check, error) {
	base, err := scopedVerifyBase(ctx, worktree, target, "HEAD")
	if err != nil {
		return nil, fmt.Errorf("resolve scoped merge base: %w", err)
	}
	return scopedCheck(ctx, worktree, base, "")
}

func hasRootGoModule(worktree string) bool {
	info, err := os.Stat(filepath.Join(worktree, "go.mod"))
	return err == nil && !info.IsDir()
}

func workerScopedCheckLine(ctx context.Context, worktree, source, target string) string {
	if target == "" || !hasRootGoModule(worktree) {
		return ""
	}
	tip, err := resolveLocalRef(ctx, source, target+"^{commit}")
	if err != nil {
		return ""
	}
	base, err := scopedVerifyBase(ctx, worktree, tip, "HEAD")
	if err != nil || base == "" {
		return ""
	}
	return "- [required] " + string(domain.ScopedCheckID) + " (probe): added before merge when there are affected Go packages. Run from the checkout root: teuet scoped-test " + tip + "\n"
}

func scopedCheck(ctx context.Context, worktree, baseOID, to string) (*domain.Check, error) {
	if worktree == "" || !domain.ValidOID(baseOID) {
		return nil, nil
	}
	if _, err := os.Stat(filepath.Join(worktree, "go.mod")); err != nil {
		return nil, nil
	}
	changed, err := changedFiles(ctx, worktree, baseOID, to)
	if err != nil {
		return nil, fmt.Errorf("read delivery diff for scoped verify: %w", err)
	}
	pkgs, err := ScopedTestPackages(ctx, worktree, changed)
	if err != nil {
		return nil, err
	}
	if len(pkgs) == 0 {
		return nil, nil
	}
	return &domain.Check{
		ID:       domain.ScopedCheckID,
		Kind:     domain.CheckProbe,
		Required: true,
		Spec:     "go test " + strings.Join(pkgs, " "),
	}, nil
}

// scopedVerifyBase returns the merge base of protectedTip and head for a pre-merge
// scoped check (SPEC §4.11, requirement 1). Using the merge base keeps changes made
// on main since the delivery's fork point out of scope and out of base comparisons.
// When there is no merge base, it returns empty so the scoped check has no base.
func scopedVerifyBase(ctx context.Context, worktree, protectedTip, head string) (string, error) {
	if worktree == "" || protectedTip == "" {
		return "", nil
	}
	out, err := merge.RunGit(ctx, worktree, "merge-base", "--end-of-options", protectedTip, head)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	oid := strings.TrimSpace(out)
	if !domain.ValidOID(oid) {
		return "", nil
	}
	return oid, nil
}

// checkVerdict omits an undeclared scoped failure when the package comparison
// found no regression. The command's raw result remains in its evidence.
func checkVerdict(check domain.Check, res plugin.VerifyResult, declared bool) (result domain.VerificationResult, report bool) {
	if check.ID == domain.ScopedCheckID && !declared && res.Result == domain.VerificationFail && !res.Regression {
		return domain.VerificationPass, false
	}
	return res.Result, true
}

// coveredGoPackages resolves the canonical Go import paths tested by a plain
// declared `go test` check on worktree. Commands with environment overrides,
// filters, or options that change what is tested cover nothing.
func coveredGoPackages(ctx context.Context, worktree string, check domain.Check) []string {
	if worktree == "" || check.Kind == domain.CheckMutation || check.ID == domain.ScopedCheckID {
		return nil
	}
	cmd, ok := domain.ParseGoTest(check.Spec)
	if !ok || !cmd.Plain {
		return nil
	}
	pkgs, err := goList(ctx, worktree, cmd.Packages...)
	if err != nil {
		return nil
	}
	return pkgs
}

// omitCoveredScopedPackages removes packages already passed on this tree by plain
// declared `go test` checks from an undeclared scoped check's spec.
func omitCoveredScopedPackages(check domain.Check, covered map[string]domain.ID) (domain.Check, map[string]domain.ID) {
	if len(covered) == 0 || check.ID != domain.ScopedCheckID || !strings.HasPrefix(check.Spec, "go test ") {
		return check, nil
	}
	var remaining []string
	var omitted map[string]domain.ID
	for _, pkg := range strings.Fields(strings.TrimPrefix(check.Spec, "go test ")) {
		if by, ok := covered[pkg]; ok {
			if omitted == nil {
				omitted = make(map[string]domain.ID)
			}
			omitted[pkg] = by
		} else {
			remaining = append(remaining, pkg)
		}
	}
	if len(omitted) == 0 {
		return check, nil
	}
	if len(remaining) == 0 {
		check.Spec = domain.ScopedCheckSpec
	} else {
		check.Spec = "go test " + strings.Join(remaining, " ")
	}
	return check, omitted
}
