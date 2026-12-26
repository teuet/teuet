package nodeagent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
)

type clientFence struct {
	client KernelClient
}

type leaseNonceKey struct{}

// WithLeaseNonce carries the grant's nonce to the fence for one run.
func WithLeaseNonce(ctx context.Context, nonce string) context.Context {
	return context.WithValue(ctx, leaseNonceKey{}, nonce)
}

func leaseNonce(ctx context.Context) string {
	nonce, _ := ctx.Value(leaseNonceKey{}).(string)
	return nonce
}

// NewFence adapts a nodeagent KernelClient to the merge.Fence port (SPEC §4.10, §9.7).
func NewFence(client KernelClient) merge.Fence {
	return &clientFence{client: client}
}

func (f *clientFence) Check(ctx context.Context, req merge.FenceCheckRequest) (merge.FenceCheckResult, error) {
	return f.check(ctx, req, nil)
}

func (f *clientFence) check(ctx context.Context, req merge.FenceCheckRequest, answers *[]domain.CommentAnswer) (merge.FenceCheckResult, error) {
	if f.client == nil {
		return merge.FenceCheckResult{}, errors.New("kernel client is required")
	}
	// Nothing irreversible has happened yet, so a dropped connection (e.g. a watcher
	// restart) is resubmitted like any other kernel RPC rather than failing the run.
	var res kernel.CheckSideEffectResult
	if err := retryTransient(ctx, func() error {
		var err error
		res, err = f.client.CheckSideEffect(ctx, kernelFenceRequest(ctx, req))
		return err
	}); err != nil {
		return merge.FenceCheckResult{}, err
	}
	state := res.SideEffect.State
	if !res.Allowed && res.Reason != "already_committed" && res.Reason != "outcome_unknown" {
		state = domain.SideEffectFenceRejected
	}
	result := merge.FenceCheckResult{Allowed: res.Allowed, State: state, Reason: res.Reason}
	if domain.ValidOID(res.SideEffect.ResultRef) {
		result.PendingOID = res.SideEffect.ResultRef
	}
	if answers != nil && res.Answers != nil {
		*answers = *res.Answers
	}
	return result, nil
}

func kernelFenceRequest(ctx context.Context, req merge.FenceCheckRequest) kernel.CheckSideEffectRequest {
	return kernel.CheckSideEffectRequest{
		OpID:       req.OpID,
		DossierID:  req.DossierID,
		RunID:      req.RunID,
		LeaseEpoch: req.LeaseEpoch,
		LeaseNonce: leaseNonce(ctx),
		IntentRev:  req.IntentRev,
		Action:     req.Action,
		Target:     req.Target,
	}
}

// RecordOutcome forwards the runner’s verdict to the kernel.
func (f *clientFence) RecordOutcome(ctx context.Context, opID domain.Hash, runID domain.ID, leaseEpoch int64, state domain.SideEffectState, resultRef, reason string, conflictPaths ...string) error {
	var artifacts []domain.Artifact
	if cache, ok := ctx.Value(combinedCacheKey{}).(combinedCache); ok && cache.artifacts != nil {
		for _, art := range *cache.artifacts {
			if strings.Contains(reason, art.CASRef) {
				artifacts = append(artifacts, art)
			}
		}
	}
	return f.record(ctx, kernel.RecordSideEffectRequest{CheckArtifacts: artifacts, OpID: opID, RunID: runID, LeaseEpoch: leaseEpoch,
		LeaseNonce: leaseNonce(ctx), State: state, ResultRef: resultRef, Reason: reason, Conflict: reason == merge.ReasonRebaseConflict,
		ConflictPaths: conflictPaths})
}

func (f *clientFence) record(ctx context.Context, req kernel.RecordSideEffectRequest) error {
	if f.client == nil {
		return errors.New("kernel client is required")
	}
	if req.State == domain.SideEffectCommitted {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	// Recording a known outcome is idempotent, so a dropped connection is resubmitted.
	return retryTransient(ctx, func() error {
		_, err := f.client.RecordSideEffect(ctx, req)
		return err
	})
}

type localMergeGit struct{ client KernelClient }

// NewLocalGit constructs a deterministic local Git backend for node-side merge runs (SPEC §4.9–§4.10).
func NewLocalGit(client KernelClient) merge.Git {
	return &localMergeGit{client: client}
}

func resolveLocalRef(ctx context.Context, repoRoot, ref string) (string, error) {
	oid, err := merge.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", ref)
	return strings.TrimSpace(oid), err
}

func (g *localMergeGit) FetchRef(ctx context.Context, repoRoot, ref string) (string, error) {
	if target, ok := merge.SharedTargetFrom(ctx); ok && !strings.HasPrefix(ref, "refs/teuet-tmp/") && !merge.IsFleetBranch(ref) {
		oid, _, err := merge.FetchSharedBranch(ctx, repoRoot, target.URL, target.Branch, ref)
		return oid, err
	}
	return resolveLocalRef(ctx, repoRoot, ref)
}

func (g *localMergeGit) CreateTempRef(ctx context.Context, repoRoot, baseOID string) (string, error) {
	tempRef := "refs/teuet-tmp/" + rand.Text()
	if _, err := merge.RunGit(ctx, repoRoot, "update-ref", tempRef, baseOID, ""); err != nil {
		return "", err
	}
	return tempRef, nil
}

// ApplyCandidate fast-forwards tempRef to a delivery that descends from the tip
// without empty commits, or to the result of replaying it (SPEC §4.9).
func (g *localMergeGit) ApplyCandidate(ctx context.Context, repoRoot, tempRef string, candidate merge.Candidate) (string, error) {
	baseOID, err := resolveLocalRef(ctx, repoRoot, tempRef)
	if err != nil {
		return "", err
	}
	commitOID, err := g.candidateCommit(ctx, repoRoot, candidate)
	if err != nil {
		return "", err
	}
	if commitOID == "" {
		return "", errors.New("merge candidate lacks commit oid and branch")
	}

	fastForward, err := canFastForward(ctx, repoRoot, baseOID, commitOID)
	if err != nil {
		return "", fmt.Errorf("%w: inspect candidate %s: %w", merge.ErrEnvironment, candidate.DossierID, err)
	}
	newOID := commitOID
	if !fastForward {
		newOID, err = replay(ctx, repoRoot, baseOID, commitOID)
		if errors.Is(err, merge.ErrApplyFailed) {
			return "", err
		}
		if err != nil {
			return "", fmt.Errorf("%w: replay candidate %s onto %s: %w", merge.ErrEnvironment, candidate.DossierID, candidate.TargetRef, err)
		}
	}
	if _, err := merge.RunGit(ctx, repoRoot, "update-ref", tempRef, newOID, baseOID); err != nil {
		return "", err
	}
	return newOID, nil
}

func canFastForward(ctx context.Context, repoRoot, baseOID, commitOID string) (bool, error) {
	if _, err := merge.RunGit(ctx, repoRoot, "merge-base", "--is-ancestor", baseOID, commitOID); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return false, nil
		}
		return false, err
	}
	span := baseOID + ".." + commitOID
	all, err := merge.RunGit(ctx, repoRoot, "rev-list", "--count", span)
	if err != nil {
		return false, err
	}
	// The whole-tree pathspec makes Git omit commits that changed no paths.
	changed, err := merge.RunGit(ctx, repoRoot, "rev-list", "--count", "--full-history", span, "--", ":/")
	return all == changed, err
}

// scratchWorktree checks oid out, detached, in a fresh linked worktree of repoRoot and
// returns its path and a function that removes it. Removal is not cancelled with ctx: the
// directory is ours until remove returns, including when worktree add never registered it.
func scratchWorktree(ctx context.Context, repoRoot, oid string) (string, func() error, error) {
	scratch, err := os.MkdirTemp(merge.TempDir(ctx), "teuet-replay-*")
	if err != nil {
		return "", nil, fmt.Errorf("create scratch worktree directory: %w", err)
	}
	added := false
	remove := func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		var cleanupErr error
		if added {
			if _, e := merge.RunGit(cleanup, repoRoot, "worktree", "remove", "--force", scratch); e != nil {
				cleanupErr = errors.Join(cleanupErr, e)
			}
		}
		if _, e := merge.RunGit(cleanup, repoRoot, "worktree", "prune"); e != nil {
			cleanupErr = errors.Join(cleanupErr, e)
		}
		if e := removeTree(scratch); e != nil {
			cleanupErr = errors.Join(cleanupErr, e)
		}
		if cleanupErr != nil {
			return fmt.Errorf("clean scratch worktree: %w", cleanupErr)
		}
		return nil
	}
	// `git worktree add` creates the directory itself and refuses a pre-existing one, so
	// free the path MkdirTemp reserved and let Git recreate it.
	if err := os.Remove(scratch); err != nil {
		return "", nil, errors.Join(fmt.Errorf("reserve scratch worktree path: %w", err), remove())
	}
	if _, err := merge.RunGit(ctx, repoRoot, append(slices.Clone(scratchConfig), "worktree", "add", "--detach", scratch, oid)...); err != nil {
		return "", nil, errors.Join(fmt.Errorf("worktree add: %w", err), remove())
	}
	added = true
	return scratch, remove, nil
}

func runScratchGit(ctx context.Context, scratch string, args ...string) (string, error) {
	return merge.RunGit(ctx, scratch, slices.Concat(scratchConfig, args)...)
}

// candidateCommit is the delivery commit of candidate, or "" for a zero candidate.
func (g *localMergeGit) candidateCommit(ctx context.Context, repoRoot string, candidate merge.Candidate) (string, error) {
	if candidate.CommitOID == "" && candidate.Branch != "" {
		return resolveLocalRef(ctx, repoRoot, candidate.Branch)
	}
	return candidate.CommitOID, nil
}

// replay cherry-picks the delivery commits, oldest first, onto baseOID in a scratch
// worktree. It drops patch equivalents, empty commits and merge commits. Each
// retained commit keeps its author, committer identity and full message. A content
// conflict returns merge.ErrApplyFailed. Other errors are environment failures.
func replay(ctx context.Context, repoRoot, baseOID, commitOID string) (headOID string, err error) {
	// Unrelated histories have no common ancestor, which is a property of the
	// candidate, not of the host. Exit 128 is a Git failure and stays an environment error.
	if _, baseErr := merge.RunGit(ctx, repoRoot, "merge-base", baseOID, commitOID); baseErr != nil {
		var exit *exec.ExitError
		if errors.As(baseErr, &exit) && exit.ExitCode() == 1 {
			return "", merge.ErrApplyFailed
		}
		return "", baseErr
	}
	// rev-list prints "commit <oid>" and then the committer name and email per commit.
	listed, err := merge.RunGit(ctx, repoRoot, "rev-list", "--reverse", "--topo-order", "--no-merges",
		"--right-only", "--cherry-pick", "--format=%cn%n%ce", baseOID+"..."+commitOID)
	if err != nil {
		return "", fmt.Errorf("list delivery commits: %w", err)
	}
	if listed == "" {
		return baseOID, nil
	}
	lines := strings.Split(strings.TrimSuffix(listed, "\n"), "\n")
	scratch, remove, err := scratchWorktree(ctx, repoRoot, baseOID)
	if err != nil {
		return "", err
	}
	defer func() {
		if e := remove(); e != nil {
			err = errors.Join(err, e)
		}
	}()

	for i := 0; i+2 < len(lines); i += 3 {
		oid := strings.TrimPrefix(lines[i], "commit ")
		// Local hooks, cleanup, and signing settings must not rewrite or stall the replay.
		_, pickErr := runScratchGit(ctx, scratch, "-c", "core.hooksPath="+os.DevNull,
			"-c", "committer.name="+lines[i+1], "-c", "committer.email="+lines[i+2],
			"cherry-pick", "--keep-redundant-commits", "--cleanup=verbatim", "--no-gpg-sign", oid)
		if pickErr != nil {
			return "", conflictOr(ctx, scratch, fmt.Errorf("cherry-pick %s: %w", oid, pickErr))
		}
		// Git 2.30 can keep redundant picks. Drop them here by comparing their trees.
		trees, err := runScratchGit(ctx, scratch, "rev-parse", "HEAD^{tree}", "HEAD^1^{tree}")
		if err != nil {
			return "", err
		}
		tree, parentTree, _ := strings.Cut(strings.TrimSpace(trees), "\n")
		if tree == parentTree {
			if _, err := runScratchGit(ctx, scratch, "reset", "--soft", "HEAD^"); err != nil {
				return "", err
			}
		}
	}
	head, headErr := merge.RunGit(ctx, scratch, "rev-parse", "--verify", "HEAD")
	if headErr != nil {
		return "", fmt.Errorf("read replayed head: %w", headErr)
	}
	return strings.TrimSpace(head), nil
}

// conflictOr is a merge.TextConflict when the failed Git command left unmerged paths in
// scratch, and err otherwise.
func conflictOr(ctx context.Context, scratch string, err error) error {
	unmerged, unmergedErr := merge.RunGit(ctx, scratch, "diff", "--name-only", "-z", "--diff-filter=U")
	if unmergedErr != nil {
		return fmt.Errorf("list unmerged paths: %w", unmergedErr)
	}
	if unmerged != "" {
		paths := strings.Split(strings.TrimSuffix(unmerged, "\x00"), "\x00")
		return &merge.TextConflict{Paths: paths[:min(len(paths), merge.MaxConflictPaths+1)]}
	}
	return err
}

// mergedTree returns the one tree of a three-way merge of baseOID and commitOID, made in a
// scratch worktree without a commit. A conflict returns merge.ErrTextConflict.
func mergedTree(ctx context.Context, repoRoot, baseOID, commitOID string) (trees []string, err error) {
	scratch, remove, err := scratchWorktree(ctx, repoRoot, baseOID)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, remove()) }()
	// Git asks for a committer even though nothing is committed.
	if _, err := runScratchGit(ctx, scratch, "-c", "core.hooksPath="+os.DevNull,
		"-c", "committer.name=teuet", "-c", "committer.email=teuet@localhost",
		"merge", "--no-commit", "--no-ff", commitOID); err != nil {
		return nil, conflictOr(ctx, scratch, fmt.Errorf("merge %s: %w", commitOID, err))
	}
	tree, err := runScratchGit(ctx, scratch, "write-tree")
	return []string{strings.TrimSpace(tree)}, err
}

// CommitMessage returns the full raw message (subject and body, trailers included) of
// the commit at oid, used by the runner's commit-message guard before any push.
func (g *localMergeGit) CommitMessage(ctx context.Context, repoRoot, oid string) (string, error) {
	return merge.RunGit(ctx, repoRoot, "log", "-1", "--format=%B", oid)
}

func gitTree(ctx context.Context, repoRoot, ref string) (string, error) {
	out, err := merge.RunGit(ctx, repoRoot, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}^{tree}")
	return strings.TrimSpace(out), err
}

// VerifyTempRef checks the private replay before the publication fence. A
// single branch delivery that needs new checks returns to the verifier.
func (g *localMergeGit) VerifyTempRef(ctx context.Context, repoRoot, tempRef, tip string, candidate merge.Candidate) error {
	oid, err := resolveLocalRef(ctx, repoRoot, tempRef+"^{commit}")
	if err != nil || oid == tip {
		return err
	}
	merge.Tested(ctx).Replay = nil
	if len(candidate.Checking) > 0 {
		if reason := roundCheckChange(ctx, repoRoot, tip, oid, candidate.Checking); reason != "" {
			return &merge.CheckRoundWait{RunID: candidate.Checking[0].LeaseRunID, Reason: reason}
		}
	}
	tree, err := gitTree(ctx, repoRoot, oid)
	if err != nil {
		return err
	}
	if tree == candidate.VerifiedTree && (candidate.VerifiedBase == "" || tip == candidate.VerifiedBase ||
		!slices.ContainsFunc(candidate.Checks, func(check domain.Check) bool { return check.FailOnBase })) {
		return nil
	}
	commit, err := g.candidateCommit(ctx, repoRoot, candidate)
	if err != nil {
		return err
	}
	if candidate.VerifyOnReplay && candidate.VerifiedBase != "" && tip != candidate.VerifiedBase {
		checked, err := replayedDelivery(ctx, repoRoot, candidate.VerifiedBase, commit)
		if err == nil {
			checkedTree, err := gitTree(ctx, repoRoot, checked)
			if err == nil && checkedTree == candidate.VerifiedTree {
				basis := domain.ReplayBasis{Tree: checkedTree, Base: candidate.VerifiedBase}
				if proof := checkReplay(ctx, repoRoot, checked, basis, oid, tip, candidate.Checks); proof != nil {
					merge.Tested(ctx).Replay = proof
					return nil
				}
			}
		}
	}
	if _, notAncestor := merge.RunGit(ctx, repoRoot, "merge-base", "--is-ancestor", tip, commit); notAncestor == nil &&
		candidate.VerifiedBase == "" {
		return nil
	}
	if !candidate.VerifyOnReplay {
		return testCombined(ctx, repoRoot, tempRef, tip, commit, candidate.Checks)
	}
	if len(candidate.Checks) > 0 {
		return merge.ErrVerifyReplay
	}
	if _, err := merge.RunGit(ctx, repoRoot, "cat-file", "-e", oid+":go.mod"); err == nil {
		paths, err := changedFiles(ctx, repoRoot, tip, oid)
		if err != nil {
			return fmt.Errorf("%w: %w", merge.ErrEnvironment, err)
		}
		if hasGoFile(paths) {
			return merge.ErrVerifyReplay
		}
	}
	return nil
}

func (g *localMergeGit) PushFastForward(ctx context.Context, repoRoot, tempRef, targetRef string, opID domain.Hash) (string, error) {
	token, repoID := merge.Publication(ctx)
	if g.client == nil || !validOpID(opID) || token.OpID != opID {
		return "", merge.ErrPushRejected
	}
	// The CAS old value is the tip the temporary ref was built against. Re-reading
	// the target here would publish a base the merge never saw.
	oldOID := merge.PublicationBase(ctx)
	if oldOID == "" {
		var err error
		oldOID, err = g.FetchRef(ctx, repoRoot, targetRef)
		if err != nil {
			return "", err
		}
	}
	newOID, err := resolveLocalRef(ctx, repoRoot, tempRef)
	if err != nil {
		return "", err
	}
	treeOID, err := resolveLocalRef(ctx, repoRoot, newOID+"^{tree}")
	if err != nil {
		return "", err
	}
	target, isShared := merge.SharedTargetFrom(ctx)
	publishTo := ""
	if isShared {
		publishTo = domain.SharedGitPrefix + target.URL + "#" + target.Branch
	}
	req := kernelFenceRequest(ctx, token)
	req.Publish = &kernel.MergeRefUpdate{RepoID: repoID, Root: repoRoot, OldOID: oldOID, NewOID: newOID, TreeOID: treeOID,
		NotAppliedOID: merge.PublicationNotApplied(ctx), PublishTo: publishTo, CheckReplay: merge.Tested(ctx).Replay}
	// L0 only authorizes the publish from ledger state and performs no Git work, so a
	// dropped connection (e.g. a watcher restart) is idempotent to resubmit before
	// anything is applied locally.
	var res kernel.CheckSideEffectResult
	if err := retryTransient(ctx, func() error {
		var err error
		res, err = g.client.CheckSideEffect(ctx, req)
		return err
	}); err != nil {
		return "", err
	}
	if !res.Allowed {
		if res.Reason == domain.SideEffectAuthorizationRequired && res.SideEffect.State == domain.SideEffectFenceRejected {
			return "", merge.ErrAuthorizationRequired
		}
		if res.Reason == merge.ReasonStaleBase {
			return "", fmt.Errorf("%w", merge.ErrStaleBase)
		}
		if res.Reason == merge.ReasonTargetChanged {
			return "", merge.ErrTargetChanged
		}
		return "", fmt.Errorf("%w: %s", merge.ErrPushRejected, res.Reason)
	}
	// L0 authorized the publish from ledger state alone; apply the protected-ref
	// update here, on this node's own checkout, under its permit fence. A stale or
	// rejected local apply surfaces to the runner exactly as before.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	applyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if isShared {
		if err := merge.PushSharedBranch(applyCtx, repoRoot, target.URL, target.Branch, oldOID, newOID, targetRef); err != nil {
			return "", err
		}
		return newOID, nil
	}
	if err := merge.UpdateProtectedRef(applyCtx, repoRoot, targetRef, oldOID, newOID, opID, nil, func() error { return nil }); err != nil {
		return "", err
	}
	return newOID, nil
}

func (g *localMergeGit) QueryOpID(ctx context.Context, repoRoot, targetRef string, opID domain.Hash) (bool, bool, string, error) {
	if target, ok := merge.SharedTargetFrom(ctx); ok {
		pending := merge.PendingOIDFrom(ctx)
		if pending == "" {
			return false, true, "", nil
		}
		contains, known, _, err := merge.SharedBranchContains(ctx, repoRoot, target.URL, target.Branch, targetRef, pending)
		if err != nil || !known {
			return false, false, "", err
		}
		if contains {
			return true, true, pending, nil
		}
		return false, true, "", nil
	}
	oid, err := merge.ReadOperation(ctx, repoRoot, opID)
	if err != nil {
		return false, false, "", err
	}
	if oid != "" {
		return true, true, oid, nil
	}
	_, err = g.FetchRef(ctx, repoRoot, targetRef)
	return false, err == nil, "", err
}

func (g *localMergeGit) DeleteTempRef(ctx context.Context, repoRoot, tempRef string) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, err := merge.RunGit(cleanup, repoRoot, "update-ref", "-d", tempRef)
	return err
}

func validOpID(opID domain.Hash) bool {
	return len(opID) == 64 && domain.ValidOID(string(opID))
}
