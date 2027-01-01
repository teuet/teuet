package nodeagent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
)

type clientFence struct {
	client KernelClient
}

type leaseNonceKey struct{}
type reportContextKey struct{}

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
	result := merge.FenceCheckResult{OpID: res.SideEffect.OpID, Allowed: res.Allowed, State: state, Reason: res.Reason}
	if res.SideEffect.Reason == domain.SideEffectAlreadyPresent {
		result.Reason = res.SideEffect.Reason
	}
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
	return f.record(ctx, kernel.RecordSideEffectRequest{OpID: opID, RunID: runID, LeaseEpoch: leaseEpoch,
		LeaseNonce: leaseNonce(ctx), State: state, ResultRef: resultRef, Reason: reason,
		ConflictPaths: conflictPaths})
}

func (f *clientFence) record(ctx context.Context, req kernel.RecordSideEffectRequest) error {
	if f.client == nil {
		return errors.New("kernel client is required")
	}
	if req.State == domain.SideEffectCommitted && req.Reason != domain.SideEffectAlreadyPresent {
		// Keep the checkout from the runner and bound this optional evidence separately.
		metadata, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		req.GoLandingBase = goLandingBase(metadata, req.ResultRef)
		req.Landing = landingCount(metadata, req.ResultRef)
		cancel()
	}
	if lease, ok := ctx.Value(reportContextKey{}).(context.Context); ok {
		ctx = lease
	} else {
		// Standalone runners have no heartbeat to renew the lease.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), dispatch.LeaseTTL)
		defer cancel()
	}
	// Recording a known outcome is idempotent, so a dropped connection is resubmitted.
	return retryTransient(ctx, func() error {
		attempt, cancel := context.WithTimeout(ctx, dispatch.LeaseTTL/4)
		defer cancel()
		_, err := f.client.RecordSideEffect(attempt, req)
		return err
	})
}

// landingCount counts the commits of the branch at the landing and those the landing added, so
// that L0 knows what else arrived on a branch it has no checkout of (SPEC §13.3).
func landingCount(ctx context.Context, head string) *domain.LandingCount {
	root, _ := merge.PublicationCheckout(ctx)
	base := merge.PublicationBase(ctx)
	if root == "" || base == "" {
		return nil
	}
	height, err := gitLine(ctx, root, "rev-list", "--count", head)
	if err != nil {
		return nil
	}
	added, err := gitLine(ctx, root, "rev-list", "--count", base+".."+head)
	if err != nil {
		return nil
	}
	count := domain.LandingCount{}
	count.Height, _ = strconv.Atoi(height)
	count.Added, _ = strconv.Atoi(added)
	if count.Height <= 0 || count.Added <= 0 {
		return nil
	}
	return &count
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
	commitOID := candidate.CommitOID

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
	merges, err := merge.RunGit(ctx, repoRoot, "rev-list", "--merges", "--max-count=1", span)
	if err != nil || merges != "" {
		return false, err
	}
	all, err := merge.RunGit(ctx, repoRoot, "rev-list", "--count", span)
	if err != nil {
		return false, err
	}
	// The whole-tree pathspec makes Git omit commits that changed no paths.
	changed, err := merge.RunGit(ctx, repoRoot, "rev-list", "--count", "--full-history", span, "--", ":/")
	return all == changed, err
}

// scratchWorktree checks oid out, detached, in a fresh linked worktree of repoRoot and
// returns its path and a function that removes it. Cleanup has its own deadline
// and reports errors locally so a completed check keeps its result.
func scratchWorktree(ctx context.Context, repoRoot, oid string) (string, func(), error) {
	scratch, err := os.MkdirTemp(merge.TempDir(ctx), "teuet-replay-*")
	if err != nil {
		return "", nil, fmt.Errorf("create scratch worktree directory: %w", err)
	}
	added := false
	remove := func() {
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
			log.Printf("nodeagent: clean scratch worktree: %v", cleanupErr)
		}
	}
	// `git worktree add` creates the directory itself and refuses a pre-existing one, so
	// free the path MkdirTemp reserved and let Git recreate it.
	if err := os.Remove(scratch); err != nil {
		remove()
		return "", nil, fmt.Errorf("reserve scratch worktree path: %w", err)
	}
	if _, err := merge.RunGit(ctx, repoRoot, append(slices.Clone(scratchConfig), "worktree", "add", "--detach", scratch, oid)...); err != nil {
		remove()
		return "", nil, fmt.Errorf("worktree add: %w", err)
	}
	added = true
	return scratch, remove, nil
}

func runScratchGit(ctx context.Context, scratch string, args ...string) (string, error) {
	return merge.RunGit(ctx, scratch, slices.Concat(scratchConfig, args)...)
}

// replay cherry-picks the delivery commits, oldest first, onto baseOID in a scratch
// worktree. It drops patch equivalents, empty commits and merge commits. Each
// retained commit keeps its author, committer identity and full message. A content
// conflict returns merge.ErrApplyFailed. Other errors are environment failures.
func replay(ctx context.Context, repoRoot, baseOID, commitOID string) (string, error) {
	if _, err := merge.RunGit(ctx, repoRoot, "merge-base", baseOID, commitOID); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", merge.ErrApplyFailed
		}
		return "", err
	}
	scratch, remove, err := scratchWorktree(ctx, repoRoot, commitOID)
	if err != nil {
		return "", err
	}
	defer remove()

	identity, err := runScratchGit(ctx, scratch, "show", "-s", "--format=%cn%n%ce", "HEAD")
	if err != nil {
		return "", err
	}
	name, email, _ := strings.Cut(strings.TrimSpace(identity), "\n")
	if _, err := runScratchGit(ctx, scratch, "-c", "committer.name="+name, "-c", "committer.email="+email,
		"-c", "core.hooksPath="+os.DevNull, "-c", "rerere.enabled=false", "-c", "rebase.updateRefs=false", "-c", "commit.cleanup=verbatim", "rebase",
		"--force-rebase", "--no-autosquash", "--no-autostash", "--no-fork-point", "--no-rebase-merges", "--no-reapply-cherry-picks",
		"--no-keep-empty", "--empty=drop", "--no-gpg-sign", baseOID); err != nil {
		return "", conflictOr(ctx, scratch, err)
	}
	return resolveLocalRef(ctx, scratch, "HEAD")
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
func mergedTree(ctx context.Context, repoRoot, baseOID, commitOID string) ([]string, error) {
	scratch, remove, err := scratchWorktree(ctx, repoRoot, baseOID)
	if err != nil {
		return nil, err
	}
	defer remove()
	if err := mergeUncommitted(ctx, scratch, commitOID); err != nil {
		return nil, err
	}
	tree, err := runScratchGit(ctx, scratch, "write-tree")
	return []string{strings.TrimSpace(tree)}, err
}

// mergeUncommitted merges commitOID into the files of scratch.
func mergeUncommitted(ctx context.Context, scratch, commitOID string) error {
	// Git asks for a committer even though nothing is committed.
	if _, err := runScratchGit(ctx, scratch, "-c", "core.hooksPath="+os.DevNull,
		"-c", "committer.name=teuet", "-c", "committer.email=teuet@localhost",
		"merge", "--no-commit", "--no-ff", commitOID); err != nil {
		return conflictOr(ctx, scratch, fmt.Errorf("merge %s: %w", commitOID, err))
	}
	return nil
}

func (g *localMergeGit) CommitMessages(ctx context.Context, repoRoot, base, head string) (string, error) {
	return merge.RunGit(ctx, repoRoot, "log", "--format=%B", base+".."+head, "--")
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
		return "", merge.ErrPushRejected
	}
	newOID, err := resolveLocalRef(ctx, repoRoot, tempRef)
	if err != nil {
		return "", err
	}
	target, isShared := merge.SharedTargetFrom(ctx)
	publishTo := ""
	if isShared {
		publishTo = domain.SharedGitPrefix + target.URL + "#" + target.Branch
	} else {
		ctx, err = merge.PrepareLocalUpdate(ctx, repoRoot, opID)
		if err != nil {
			return "", err
		}
	}
	req := kernelFenceRequest(ctx, token)
	req.Publish = &kernel.MergeRefUpdate{RepoID: repoID, Root: repoRoot, NewOID: newOID,
		CheckedOID:    merge.PublicationCheckedOID(ctx),
		NotAppliedOID: merge.PublicationNotApplied(ctx), PublishTo: publishTo}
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
	// L0 authorized the publish from ledger state alone; apply the branch
	// update here, on this node's own checkout, under the lease fence. A stale or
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
	if err := merge.UpdateBranch(applyCtx, repoRoot, targetRef, oldOID, newOID, opID); err != nil {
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
	oid, err := merge.ObserveLocal(ctx, repoRoot, targetRef, opID, merge.PendingOIDFrom(ctx), "")
	return oid != "", err == nil, oid, err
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
