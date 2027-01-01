package nodeagent

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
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
	return "- [required] " + string(domain.ScopedCheckID) + " (probe): added when there are affected Go packages. " +
		"The node runs this check after delivery. Local command from the checkout root: teuet scoped-test " + tip + "\n"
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

// scopedVerifyBase returns the merge base of protectedTip and head for a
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

// verifyBriefPayload is the structured JSON brief accepted by RunVerifier leases.
type verifyBriefPayload struct {
	DeliverySHA256    domain.Hash               `json:"delivery_sha256"`
	CommitSHA256      domain.Hash               `json:"commit_sha256,omitempty"`
	BundleSHA256      domain.Hash               `json:"bundle_sha256,omitempty"`
	RepoID            domain.ID                 `json:"repo_id,omitempty"`
	Worktree          string                    `json:"worktree,omitempty"`
	Check             *domain.Check             `json:"check,omitempty"`
	Checks            []domain.Check            `json:"checks,omitempty"`
	Published         map[domain.ID]string      `json:"published,omitempty"`
	Deliveries        map[domain.ID]domain.Hash `json:"deliveries,omitempty"`
	BaseRef           string                    `json:"base_ref,omitempty"`
	ScopedRetry       *domain.ScopedRetry       `json:"scoped_retry,omitempty"`
	BatchHead         string                    `json:"batch_head,omitempty"`
	BatchBases        []string                  `json:"batch_bases,omitempty"`
	BatchGreenCommit  string                    `json:"batch_green_commit,omitempty"`
	BatchKnownTests   map[domain.ID][]string    `json:"batch_known_tests,omitempty"`
	BatchMergeCommits []string                  `json:"batch_merge_commits,omitempty"`
	// BaseRefs names the protected branch of each repository in Deliveries.
	BaseRefs map[domain.ID]string `json:"base_refs,omitempty"`
	// Bases names the commit each repository is compared with. The branch may hold the delivery already.
	Bases map[domain.ID]string `json:"bases,omitempty"`
	// ItemBase spans all rounds of a single-repository item.
	ItemBase string `json:"item_base,omitempty"`
	// Landed names the commit each repository got with the delivery. The checks then run on the
	// branch tip if it is a later commit that contains the landing.
	Landed map[domain.ID]string `json:"landed,omitempty"`
}

func (a *agent) verifyDelivery(ctx context.Context, run domain.Run, brief string, claims []domain.PathClaim, sharedTargets map[domain.ID]string) kernel.RunReceipt {
	if a.verifier == nil {
		return environmentFailure("verifier plugin is not configured")
	}
	roots := a.repoRoots()
	// Only the branch-wide batch suite is dossierless (SPEC §4.11).
	if run.DossierID == nil && run.Kind != domain.KindBatchSuite {
		return environmentFailure("verifier run lacks dossier id")
	}
	payload, err := decodeVerifyBrief(brief)
	if err != nil {
		return environmentFailure("%v", err)
	}
	ctx = merge.WithoutAutoMaintenance(ctx)
	var baseOID, testedCommit, deliveredCommit string
	var workspaceCommits strings.Builder
	bases := map[domain.ID]string{}
	suppliedPath := cmp.Or(payload.Worktree, run.WorktreePath)
	worktreePath := suppliedPath
	ownedCheckout := true
	commits := maps.Clone(payload.Published)
	if len(payload.Deliveries) > 1 {
		if commits == nil {
			commits = map[domain.ID]string{}
		}
		for id, hash := range payload.Deliveries {
			if commits[id] != "" {
				continue
			}
			oid, err := a.readCommit(ctx, hash)
			if err != nil {
				return environmentFailure("read delivery commit for repository %q: %v", id, err)
			}
			commits[id] = oid
		}
	}
	var root string
	var checkoutCtx context.Context
	err = merge.PrepareCheckout(ctx, func(ctx context.Context) (err error) {
		checkoutCtx = ctx
		root, err = os.MkdirTemp(merge.TempDir(ctx), "checkout-")
		if err != nil {
			return err
		}
		defer func() {
			if err != nil {
				_ = removeTree(root)
			}
		}()
		switch {
		case run.Kind == domain.KindBatchSuite:
			worktreePath, testedCommit, err = a.checkoutVerifyBranch(ctx, payload, claims, roots, sharedTargets, root)
			if err != nil {
				return fmt.Errorf("check out the branch for the batch suite: %w", err)
			}
		case payload.BundleSHA256 != "":
			if payload.BundleSHA256 != payload.DeliverySHA256 {
				return errors.New("verifier bundle differs from its delivery")
			}
			if _, err := a.unpackBundle(ctx, payload.BundleSHA256, root); err != nil {
				return fmt.Errorf("unpack verifier bundle: %w", err)
			}
			worktreePath = root
		case len(commits) > 1:
			workspaceCommits.Reset()
			for _, id := range slices.Sorted(maps.Keys(commits)) {
				if !domain.ValidOID(commits[id]) || roots[id] == "" {
					return fmt.Errorf("verifier lacks a checkout for repository %q", id)
				}
				tip, err := fetchSharedForVerify(ctx, id, roots[id], sharedTargets, "")
				if err != nil {
					return fmt.Errorf("fetch shared branch for repository %q: %w", id, err)
				}
				if later := laterTip(ctx, roots[id], cmp.Or(tip, payload.BaseRefs[id]), payload.Landed[id]); later != "" {
					commits[id] = later
				} else {
					// The comparison is optional when the protected ref is unavailable.
					bases[id], _ = scopedVerifyBase(ctx, roots[id], cmp.Or(payload.Bases[id], tip, payload.BaseRefs[id]), commits[id])
				}
				fmt.Fprintf(&workspaceCommits, "%s in %s ", commits[id], id)
				dir := filepath.Join(root, domain.FleetPathSegment(string(id)))
				if err := merge.CheckoutCommit(ctx, roots[id], dir, commits[id], bases[id]); err != nil {
					return fmt.Errorf("check out repository %q: %w", id, err)
				}
			}
			worktreePath = root
		case payload.CommitSHA256 != "" || suppliedPath == "" && a.worktrees != nil:
			worktreePath, testedCommit, deliveredCommit, baseOID, err = a.checkoutVerifyDelivery(ctx, payload, claims, roots, sharedTargets, root)
			return err
		default:
			ownedCheckout = false
		}
		return nil
	})
	if err != nil {
		return environmentFailure("prepare verifier workspace: %v", err)
	}
	if merge.TempDir(ctx) == "" {
		defer removeTree(root)
	}
	ctx = checkoutCtx
	if run.ShortBatch() {
		if !domain.ValidOID(payload.BatchHead) {
			return environmentFailure("the combined Go check lacks a recorded branch head")
		}
		payload.Checks, err = shortBatchChecks(ctx, worktreePath, payload)
		if err != nil {
			return environmentFailure("prepare combined Go checks: %v", err)
		}
	}

	request := plugin.VerifyRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, IntentRev: run.IntentRev,
		DeliverySHA256: payload.DeliverySHA256, Worktree: worktreePath, ItemBase: payload.ItemBase,
		OnOutput: func() { a.touchLastEvent(run.ID, run.LeaseEpoch, a.now()) },
	}
	if run.DossierID != nil {
		request.DossierID = *run.DossierID
	}
	commit := cmp.Or(testedCommit, strings.TrimSpace(workspaceCommits.String()))
	var prepare func(context.Context, string) (string, error)
	if ownedCheckout && worktreePath != "" {
		prepare = a.prepareCheckWorkspace(worktreePath, payload.BundleSHA256, commits, baseOID, request.ItemBase)
	}
	receipt, err := a.runDeliveryChecks(ctx, run, payload, request, baseOID, testedCommit, deliveredCommit, commit, prepare)
	if err != nil {
		return environmentFailure("%v", err)
	}
	a.findBrokenBases(ctx, request, run, bases, &receipt)
	return receipt
}

// laterTip returns the commit of ref when it is a later one that contains landed, else "".
func laterTip(ctx context.Context, root, ref, landed string) string {
	if landed == "" || ref == "" {
		return ""
	}
	tip, err := resolveLocalRef(ctx, root, ref+"^{commit}")
	if err != nil || !scopedBaseAdvanced(ctx, root, landed, tip) {
		return ""
	}
	return tip
}

func (a *agent) checkoutVerifyDelivery(ctx context.Context, payload verifyBriefPayload, claims []domain.PathClaim, roots map[domain.ID]string, sharedTargets map[domain.ID]string, root string) (path, tested, delivered, base string, err error) {
	repoID, source, ref := payload.RepoID, roots[payload.RepoID], payload.BaseRef
	if payload.CommitSHA256 != "" {
		if a.worktrees == nil || source == "" || payload.CommitSHA256 != payload.DeliverySHA256 {
			return "", "", "", "", errors.New("verifier lacks a workspace for its commit artifact")
		}
		oid, err := a.readCommit(ctx, payload.CommitSHA256)
		if err != nil {
			return "", "", "", "", fmt.Errorf("read verifier commit artifact: %w", err)
		}
		delivered = cmp.Or(payload.Published[repoID], oid)
	} else {
		repoID, source = resolveRepo(roots, claims, []domain.ID{repoID})
		ref = "refs/heads/main"
	}
	if source == "" {
		return "", "", "", "", nil
	}
	tip, err := fetchSharedForVerify(ctx, repoID, source, sharedTargets, ref)
	retry := payload.ScopedRetry
	extra := []string{payload.ItemBase}
	if retry != nil && retry.PreviousBase != "" {
		// A shared branch is read at its publication target. The queued commit is
		// the minimum advance the lease should be able to see.
		candidate := retry.BaseOID
		if _, _, shared := domain.ParseSharedGit(sharedTargets[repoID]); shared {
			candidate = tip
			if retry.BaseOID != "" && candidate != retry.BaseOID && !scopedBaseAdvanced(ctx, source, retry.BaseOID, candidate) {
				candidate = ""
			}
		}
		retry.BaseOID = ""
		if scopedBaseAdvanced(ctx, source, retry.PreviousBase, candidate) {
			retry.BaseOID = candidate
			extra = append(extra, candidate)
		}
		// The previous base may hold the delivery already.
		ref = cmp.Or(payload.Bases[repoID], retry.PreviousBase)
		if _, err := resolveLocalRef(ctx, source, ref+"^{commit}"); err != nil {
			ref = ""
		}
	} else if err != nil {
		return "", "", "", "", fmt.Errorf("fetch shared branch: %w", err)
	} else {
		ref = cmp.Or(payload.Bases[repoID], tip, ref)
	}
	if ref != "" {
		base, err = resolveLocalRef(ctx, source, ref+"^{commit}")
		if err != nil {
			return "", "", "", "", fmt.Errorf("resolve verifier base %q: %w", ref, err)
		}
		if delivered != "" {
			base, err = scopedVerifyBase(ctx, source, base, delivered)
			if err != nil {
				return "", "", "", "", fmt.Errorf("resolve verifier merge base: %w", err)
			}
		}
	}
	path = filepath.Join(root, "delivery")
	tested = delivered
	if later := laterTip(ctx, source, cmp.Or(tip, payload.BaseRef), payload.Landed[repoID]); later != "" {
		tested, extra = later, append(extra, delivered)
	}
	head := tested
	if head == "" {
		head = base
		base = ""
	}
	return path, tested, delivered, base, merge.CheckoutCommit(ctx, source, path, head, base, extra...)
}

func decodeVerifyBrief(brief string) (verifyBriefPayload, error) {
	var payload verifyBriefPayload
	if err := json.Unmarshal([]byte(brief), &payload); err != nil {
		return payload, fmt.Errorf("decode verifier brief: %v", err)
	}
	checks := payload.Checks
	// The singular Check may repeat an entry of Checks; each check runs once.
	if payload.Check != nil && !slices.ContainsFunc(checks, func(c domain.Check) bool { return c.ID == payload.Check.ID }) {
		checks = append([]domain.Check{*payload.Check}, checks...)
	}
	if len(checks) == 0 && payload.CommitSHA256 == "" && len(payload.Deliveries) < 2 && payload.BatchHead == "" {
		return payload, fmt.Errorf("verifier brief contains no acceptance checks")
	}
	// Keep probe order within each kind and run mutation after required probes.
	slices.SortStableFunc(checks, func(a, b domain.Check) int {
		if a.Kind == domain.CheckMutation && b.Kind != domain.CheckMutation {
			return 1
		}
		if b.Kind == domain.CheckMutation && a.Kind != domain.CheckMutation {
			return -1
		}
		return 0
	})
	payload.Checks = checks
	if payload.CommitSHA256 == "" || !domain.ValidOID(payload.ItemBase) {
		payload.ItemBase = ""
	}
	return payload, nil
}

// checkoutVerifyBranch prepares the branch-wide batch suite.
func (a *agent) checkoutVerifyBranch(ctx context.Context, payload verifyBriefPayload, claims []domain.PathClaim, roots map[domain.ID]string, sharedTargets map[domain.ID]string, root string) (string, string, error) {
	repoID, repoRoot := payload.RepoID, roots[payload.RepoID]
	if repoID == "" {
		repoID, repoRoot = resolveRepo(roots, claims, nil)
	}
	if repoRoot == "" {
		return "", "", fmt.Errorf("repository %q is not configured on node %s", repoID, a.cfg.NodeID)
	}
	ref := cmp.Or(payload.BaseRef, "refs/heads/main")
	head, err := fetchSharedForVerify(ctx, repoID, repoRoot, sharedTargets, ref)
	if err != nil {
		return "", "", err
	}
	if head == "" {
		head, err = resolveLocalRef(ctx, repoRoot, ref+"^{commit}")
		if err != nil {
			return "", "", err
		}
	}
	path := filepath.Join(root, "main")
	head = cmp.Or(payload.BatchHead, head)
	return path, head, merge.CheckoutCommit(ctx, repoRoot, path, head, "")
}

func fetchSharedForVerify(ctx context.Context, repoID domain.ID, repoRoot string, sharedTargets map[domain.ID]string, localRef string) (string, error) {
	url, branch, ok := domain.ParseSharedGit(sharedTargets[repoID])
	if !ok {
		return "", nil
	}
	tip, _, err := merge.FetchSharedBranch(ctx, repoRoot, url, branch, localRef)
	return tip, err
}
