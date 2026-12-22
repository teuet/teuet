package merge

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// runner publishes protected refs for role=merge leases (SPEC §4.9–§4.10, §8.6, §9.6–§9.7).
// Git and Fence are injected. The runner does not read a clock or mint ids: op ids are
// domain.SideEffectOpID values and every lease epoch is the caller's.
type runner struct {
	planner Planner
	git     Git
	fence   Fence
}

type publicationKey struct{}

// testedKey carries, through one landOne call, the protected tip the candidate last passed
// the combined test on, so a rebuild after main moved retests only what the move affects.
type testedKey struct{}

// Tested returns the tip the candidate was last tested against in this landing, or nil
// outside one. The Git adapter reads and sets it.
func Tested(ctx context.Context) *string {
	p, _ := ctx.Value(testedKey{}).(*string)
	return p
}

// Publication returns the operation token attached to a protected Git update by the runner.
func Publication(ctx context.Context) (FenceCheckRequest, domain.ID) {
	p, _ := ctx.Value(publicationKey{}).(publication)
	return p.request, p.repoID
}

// PublicationBase is the protected tip the temporary ref was built from.
// Push uses it as the CAS old value so a concurrent advance is a stale base
// rather than a publish of whatever the target happens to be now.
func PublicationBase(ctx context.Context) string {
	p, _ := ctx.Value(publicationKey{}).(publication)
	return p.baseOID
}

type publication struct {
	request FenceCheckRequest
	repoID  domain.ID
	baseOID string
}

var (
	errRunnerDeps = errors.New("merge: runner requires planner, git, and fence")
	errRepoRoot   = errors.New("merge: repository root is required")
	errMergeRun   = errors.New("merge: merge run id is required")
	errLeaseEpoch = errors.New("merge: lease epoch must be positive")
	errTempRef    = errors.New("merge: temporary ref is not private")
	errEmptyTip   = errors.New("merge: protected tip is empty")
	errEmptyPush  = errors.New("merge: push returned an empty oid")
	errBisect     = errors.New("merge: bisect did not shrink the batch")
)

// forbiddenMessagePattern matches commit-message content AGENTS.md's "Commits and
// history" says must never reach main: a planning dossier handle (O<n>.KR<n>.W<n>), or
// a Git fixup!/squash! marker or WIP note showing the commit was never meant to land
// as-is. Matched case-insensitively so "Fixup!" or "wip" are caught too.
var forbiddenMessagePattern = regexp.MustCompile(`(?i)\bwip\b|\bO\d+\.KR\d+\.W\d+\b|fixup!|squash!`)

// ForbiddenCommitMessage reports whether msg must never be published on main.
func ForbiddenCommitMessage(msg string) bool {
	return forbiddenMessagePattern.MatchString(msg)
}

// Execute publishes batch onto its protected ref, or bisects when the speculative apply fails.
// Fence.Check runs before the protected tip is fetched and again immediately before push.
// QueryOpID runs before every push. A lost or undetermined push is not repeated (SPEC §4.10).
func (r *runner) Execute(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, batch Batch) (RunResult, error) {
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}
	if r.planner == nil || r.git == nil || r.fence == nil {
		return RunResult{}, errRunnerDeps
	}
	if strings.TrimSpace(repoRoot) == "" {
		return RunResult{}, errRepoRoot
	}
	if mergeRunID == "" {
		return RunResult{}, errMergeRun
	}
	if leaseEpoch <= 0 {
		return RunResult{}, errLeaseEpoch
	}
	if IsFleetBranch(batch.TargetRef) {
		return RunResult{}, ErrFleetTarget
	}
	if !validRef(batch.TargetRef) {
		return RunResult{}, ErrInvalidRef
	}
	if len(batch.Candidates) > DefaultBatchSize {
		return RunResult{}, ErrBatchTooLarge
	}

	eligible, rejected := normalize(batch)
	acc := RunResult{Rejected: rejected}
	if len(eligible) == 0 {
		return acc, nil
	}
	batch.Candidates = eligible
	ctx = context.WithValue(ctx, publicationKey{}, publication{repoID: batch.RepoID})
	return r.publish(ctx, repoRoot, mergeRunID, leaseEpoch, batch, acc)
}

func (r *runner) publish(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, batch Batch, acc RunResult) (RunResult, error) {
	if len(batch.Candidates) == 1 {
		return r.landOne(ctx, repoRoot, mergeRunID, leaseEpoch, batch.Candidates[0], acc)
	}

	pending, acc, sawUnknown, err := r.partition(ctx, repoRoot, mergeRunID, leaseEpoch, batch.Candidates, acc)
	if err != nil {
		return acc, err
	}
	switch len(pending) {
	case 0:
	case 1:
		acc, err = r.landOne(ctx, repoRoot, mergeRunID, leaseEpoch, pending[0], acc)
	default:
		batch.Candidates = pending
		acc, err = r.speculative(ctx, repoRoot, mergeRunID, leaseEpoch, batch, acc)
	}
	if err != nil {
		return acc, err
	}
	if sawUnknown {
		return acc, ErrOutcomeUnknown
	}
	return acc, nil
}

// partition fences and queries every candidate before any fetch of the protected tip.
// Already-committed and undetermined op ids are removed from the speculative set.
func (r *runner) partition(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, candidates []Candidate, acc RunResult) ([]Candidate, RunResult, bool, error) {
	pending := make([]Candidate, 0, len(candidates))
	sawUnknown := false
	for _, c := range candidates {
		state, err := r.preflight(ctx, repoRoot, FenceRequest(mergeRunID, leaseEpoch, c), c, &acc)
		if err != nil {
			return nil, acc, false, err
		}
		sawUnknown = sawUnknown || state == domain.SideEffectOutcomeUnknown
		if state == domain.SideEffectRequested {
			pending = append(pending, c)
		}
	}
	return pending, acc, sawUnknown, nil
}

// speculative applies the whole batch onto a temporary ref. Nothing is pushed here.
// A failed apply or verify bisects the batch. A clean batch is then landed one op_id at a time
// because PushFastForward records a single op id (SPEC §4.10).
func (r *runner) speculative(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, batch Batch, acc RunResult) (RunResult, error) {
	temp, _, err := r.buildTemp(ctx, repoRoot, batch.TargetRef, batch.Candidates)
	if err != nil {
		if errors.Is(err, ErrApplyFailed) || errors.Is(err, ErrVerifyFailed) || errors.Is(err, ErrForbiddenCommitMessage) {
			return r.bisect(ctx, repoRoot, mergeRunID, leaseEpoch, batch, acc)
		}
		return acc, err
	}
	r.deleteTemp(ctx, repoRoot, temp)

	for _, c := range batch.Candidates {
		acc, err = r.landOne(ctx, repoRoot, mergeRunID, leaseEpoch, c, acc)
		if err != nil {
			return acc, err
		}
	}
	return acc, nil
}

func (r *runner) bisect(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, batch Batch, acc RunResult) (RunResult, error) {
	left, right := r.planner.Bisect(batch)
	if len(left.Candidates) >= len(batch.Candidates) || len(right.Candidates) >= len(batch.Candidates) {
		return acc, errBisect
	}
	acc.Bisected = true
	for _, half := range []Batch{left, right} {
		if len(half.Candidates) == 0 {
			continue
		}
		part, err := r.Execute(ctx, repoRoot, mergeRunID, leaseEpoch, half)
		acc = appendResult(acc, part)
		if err != nil {
			return acc, err
		}
	}
	return acc, nil
}

// landOne publishes one fleet branch onto the protected ref, or records why it did not.
// A push rejected only because the target moved past the base built for it (ErrStaleBase)
// is rebuilt onto the new tip and retried in place, up to maxAutoRebase times: buildTemp
// re-fetches the tip, replays the candidate onto it, and VerifyTempRef re-runs the
// dossier's acceptance probes on the rebased tree before anything is pushed again. Only a
// textual conflict git cannot resolve (ApplyCandidate/VerifyTempRef failing after a rebase)
// or a probe failing is reported back as a rejection; a clean auto-rebase publishes and
// never surfaces as a failed merge (SPEC §4.9).
func (r *runner) landOne(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, c Candidate, acc RunResult) (RunResult, error) {
	req := FenceRequest(mergeRunID, leaseEpoch, c)
	state, err := r.preflight(ctx, repoRoot, req, c, &acc)
	if state == domain.SideEffectOutcomeUnknown {
		return acc, errors.Join(ErrOutcomeUnknown, err)
	}
	if err != nil || state != domain.SideEffectRequested {
		return acc, err
	}

	ctx = context.WithValue(ctx, testedKey{}, new(string))
	rebased := false
	conflictRetried := false
	for attempt := 0; ; attempt++ {
		retry, viaConflict, err := r.attemptLand(ctx, repoRoot, req, c, &acc, rebased, conflictRetried, attempt)
		if !retry {
			return acc, err
		}
		if viaConflict {
			conflictRetried = true
		} else {
			rebased = true
		}
	}
}

// attemptLand builds one temporary ref and tries to publish it, deleting the temporary ref
// before it returns either way. retry is true for either of two reasons, reported apart so the
// caller tracks them separately: a push rejected solely because the target advanced past the
// base temp was built from (ErrStaleBase) with attempts left (rebased becomes true for the
// caller's next attempt), or a first-attempt textual conflict replaying the candidate onto the
// current tip (ErrTextConflict, conflictRetried becomes true instead) — a confirmation replay,
// run right away, before ever reporting the unconfirmed guess ReasonSpeculativeRejected
// (dossier goal, requirement 1). Either way the caller rebuilds onto the new tip —
// refetching, replaying, and re-verifying, which re-runs the dossier's acceptance probes on
// the rebased tree — and tries again, all inside one Execute call, never surfacing the lost
// race as a merge-run failure (SPEC §4.9). rebased alone still means a genuine rebase
// conflict on any apply-or-verify failure, exactly as before this confirmation replay existed;
// conflictRetried narrows that to a confirmed apply conflict, since a verify failure after only
// a first-attempt replay is not itself proof of a textual conflict.
func (r *runner) attemptLand(ctx context.Context, repoRoot string, req FenceCheckRequest, c Candidate, acc *RunResult, rebased, conflictRetried bool, attempt int) (retry, viaConflict bool, err error) {
	temp, base, err := r.buildTemp(ctx, repoRoot, c.TargetRef, []Candidate{c})
	if err != nil {
		if errors.Is(err, ErrForbiddenCommitMessage) {
			acc.Rejected = append(acc.Rejected, c)
			return false, false, r.recordNotApplied(ctx, repoRoot, req, c.TargetRef, ReasonForbiddenCommitMessage)
		}
		var combined *CombinedFailure
		if errors.As(err, &combined) {
			acc.Rejected = append(acc.Rejected, c)
			return false, false, r.recordNotApplied(ctx, repoRoot, req, c.TargetRef, combined.Reason())
		}
		if errors.Is(err, ErrTextConflict) && !rebased && !conflictRetried {
			return true, true, nil
		}
		if errors.Is(err, ErrApplyFailed) || errors.Is(err, ErrVerifyFailed) {
			acc.Rejected = append(acc.Rejected, c)
			// A rebase conflict (true stale-push rebuild) confirms on any apply or verify
			// failure, as it always has; a bare confirmation replay only confirms on a
			// repeated apply (textual) failure.
			reason := ReasonSpeculativeRejected
			if rebased || (conflictRetried && errors.Is(err, ErrApplyFailed)) {
				reason = ReasonRebaseConflict
			}
			return false, false, r.recordNotApplied(ctx, repoRoot, req, c.TargetRef, reason)
		}
		return false, false, r.failNotApplied(ctx, repoRoot, req, c.TargetRef, err)
	}
	defer r.deleteTemp(ctx, repoRoot, temp)

	if err := ctx.Err(); err != nil {
		return false, false, r.failNotApplied(ctx, repoRoot, req, c.TargetRef, err)
	}
	resolved, err := r.resolvePush(ctx, repoRoot, req, c, acc)
	if err != nil || resolved {
		return false, false, err
	}

	// The target query can block. Recheck the lease just before publishing.
	state, reason, err := r.checkFence(ctx, req)
	if err != nil {
		return false, false, err
	}
	if state != domain.SideEffectRequested {
		acc.noteOutcome(c, state, reason)
		if state == domain.SideEffectOutcomeUnknown {
			return false, false, ErrOutcomeUnknown
		}
		return false, false, nil
	}

	_, repoID := Publication(ctx)
	pushCtx := context.WithValue(ctx, publicationKey{}, publication{request: req, repoID: repoID, baseOID: base})
	published, pushErr := r.git.PushFastForward(pushCtx, repoRoot, temp, c.TargetRef, req.OpID)
	if pushErr == nil {
		if published == "" {
			return false, false, errEmptyPush
		}
		acc.Committed = append(acc.Committed, c)
		acc.PublishedOID = published
		return false, false, r.record(ctx, req, domain.SideEffectCommitted, published, "fast-forward published")
	}

	if errors.Is(pushErr, ErrStaleBase) && attempt < maxAutoRebase {
		return true, false, nil
	}

	// Whatever the failure, read the target back: the op marker is written in the
	// same ref transaction as the update, so an absent marker on a readable target
	// proves nothing changed and the grant is released as not applied.
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	resolved, rerr := r.resolvePush(recovery, repoRoot, req, c, acc)
	if rerr != nil || resolved {
		return false, false, rerr
	}
	if recErr := r.recordNotApplied(recovery, repoRoot, req, c.TargetRef, notAppliedReason(pushErr)); recErr != nil {
		return false, false, recErr
	}
	if errors.Is(pushErr, ErrOutcomeUnknown) {
		return false, false, ErrLostPushNotRetried
	}
	if errors.Is(pushErr, ErrPushRejected) {
		acc.Rejected = append(acc.Rejected, c)
		acc.RejectionReason = pushErr.Error()
		if errors.Is(pushErr, ErrStaleBase) {
			acc.StaleBase = append(acc.StaleBase, c)
		}
		return false, false, nil
	}
	return false, false, fmt.Errorf("merge: push %s: %w", c.TargetRef, pushErr)
}

// preflight fences and checks the target before any speculative work.
func (r *runner) preflight(ctx context.Context, repoRoot string, req FenceCheckRequest, c Candidate, acc *RunResult) (domain.SideEffectState, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	state, value, err := r.checkFence(ctx, req)
	if err != nil {
		return "", err
	}
	switch state {
	case domain.SideEffectRequested:
		state, value, err = r.queryOutcome(ctx, repoRoot, req, c.TargetRef)
	case domain.SideEffectCommitted:
		_, _, value, err = r.git.QueryOpID(ctx, repoRoot, c.TargetRef, req.OpID)
	}
	if err == nil || state == domain.SideEffectOutcomeUnknown {
		acc.noteOutcome(c, state, value)
	}
	return state, err
}

func (r *runner) checkFence(ctx context.Context, req FenceCheckRequest) (domain.SideEffectState, string, error) {
	res, err := r.fence.Check(ctx, req)
	if err != nil {
		return "", "", err
	}
	switch {
	case res.State == domain.SideEffectOutcomeUnknown || res.State == domain.SideEffectCommitted:
		return res.State, "", nil
	case !res.Allowed || res.State == domain.SideEffectFenceRejected:
		return domain.SideEffectFenceRejected, res.Reason, nil
	default:
		return domain.SideEffectRequested, "", nil
	}
}

func (acc *RunResult) noteOutcome(c Candidate, state domain.SideEffectState, value string) {
	switch state {
	case domain.SideEffectOutcomeUnknown:
		acc.Unknown = append(acc.Unknown, c)
	case domain.SideEffectCommitted:
		acc.Committed = append(acc.Committed, c)
		if value != "" {
			acc.PublishedOID = value
		}
	case domain.SideEffectFenceRejected:
		acc.Rejected = append(acc.Rejected, c)
		acc.RejectionReason = value
	}
}

// resolvePush checks the operation marker just before a push or after a lost reply.
func (r *runner) resolvePush(ctx context.Context, repoRoot string, req FenceCheckRequest, c Candidate, acc *RunResult) (bool, error) {
	state, oid, err := r.queryOutcome(ctx, repoRoot, req, c.TargetRef)
	acc.noteOutcome(c, state, oid)
	switch state {
	case domain.SideEffectOutcomeUnknown:
		return true, errors.Join(ErrOutcomeUnknown, err)
	case domain.SideEffectCommitted:
		acc.PublishedOID = oid
		return true, err
	default:
		return false, err
	}
}

func (r *runner) queryOutcome(ctx context.Context, repoRoot string, req FenceCheckRequest, target string) (domain.SideEffectState, string, error) {
	committed, known, oid, err := r.git.QueryOpID(ctx, repoRoot, target, req.OpID)
	if err != nil || !known {
		return domain.SideEffectOutcomeUnknown, "", r.record(ctx, req, domain.SideEffectOutcomeUnknown, "", "op outcome undetermined")
	}
	if committed {
		err := r.record(ctx, req, domain.SideEffectCommitted, oid, "op_id observed on target")
		return domain.SideEffectCommitted, oid, err
	}
	return domain.SideEffectRequested, "", nil
}

// buildTemp fetches the protected tip only after the caller has fenced the candidates,
// then applies them in order onto a private temporary ref.
func (r *runner) buildTemp(ctx context.Context, repoRoot, target string, candidates []Candidate) (string, string, error) {
	if IsFleetBranch(target) {
		return "", "", ErrFleetTarget
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	base, err := r.git.FetchRef(ctx, repoRoot, target)
	if err != nil {
		return "", "", fmt.Errorf("merge: fetch protected tip: %w", err)
	}
	if base == "" {
		return "", "", errEmptyTip
	}
	temp, err := r.git.CreateTempRef(ctx, repoRoot, base)
	if err != nil {
		return "", "", fmt.Errorf("merge: create temporary ref: %w", err)
	}
	if IsFleetBranch(temp) || temp == target || !validRef(temp) {
		r.deleteTemp(ctx, repoRoot, temp)
		return "", "", errTempRef
	}
	for _, c := range candidates {
		newOID, err := r.git.ApplyCandidate(ctx, repoRoot, temp, c)
		if err != nil {
			r.deleteTemp(ctx, repoRoot, temp)
			if errors.Is(err, ErrApplyFailed) {
				return "", "", err
			}
			return "", "", fmt.Errorf("merge: apply %s: %w", c.DossierID, err)
		}
		msg, err := r.git.CommitMessage(ctx, repoRoot, newOID)
		if err != nil {
			r.deleteTemp(ctx, repoRoot, temp)
			return "", "", fmt.Errorf("merge: read commit message for %s: %w", c.DossierID, err)
		}
		if ForbiddenCommitMessage(msg) {
			r.deleteTemp(ctx, repoRoot, temp)
			return "", "", ErrForbiddenCommitMessage
		}
	}
	var tested Candidate
	if len(candidates) == 1 {
		tested = candidates[0]
	}
	if err := r.git.VerifyTempRef(ctx, repoRoot, temp, base, tested); err != nil {
		r.deleteTemp(ctx, repoRoot, temp)
		var combined *CombinedFailure
		if errors.As(err, &combined) {
			return "", "", err
		}
		if errors.Is(err, ErrVerifyFailed) {
			return "", "", ErrVerifyFailed
		}
		return "", "", fmt.Errorf("merge: verify temporary ref: %w", err)
	}
	return temp, base, nil
}

// recordNotApplied releases the grant as fence_rejected with the observed target tip as
// evidence (empty when the tip cannot be read; nothing was updated either way).
func (r *runner) recordNotApplied(ctx context.Context, repoRoot string, req FenceCheckRequest, target, reason string) error {
	tip, _ := r.git.FetchRef(ctx, repoRoot, target)
	return r.record(ctx, req, domain.SideEffectFenceRejected, tip, reason)
}

// failNotApplied records a failure found before any ref update and returns cause.
func (r *runner) failNotApplied(ctx context.Context, repoRoot string, req FenceCheckRequest, target string, cause error) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(cause, r.recordNotApplied(recovery, repoRoot, req, target, notAppliedReason(cause)))
}

// notAppliedReason is the stable ledger reason for a failure that changed nothing (K5).
func notAppliedReason(err error) string {
	switch {
	case errors.Is(err, ErrStaleBase):
		return ReasonStaleBase
	case errors.Is(err, ErrRefTransactionRejected):
		return ReasonRefTransactionRejected
	case errors.Is(err, ErrMigrationKindsRegression):
		return ReasonMigrationKindsRegression
	case errors.Is(err, ErrPushRejected):
		return "push_rejected"
	}
	return "merge_not_applied"
}

func (r *runner) record(ctx context.Context, req FenceCheckRequest, state domain.SideEffectState, resultRef, reason string) error {
	return r.fence.RecordOutcome(ctx, req.OpID, req.RunID, req.LeaseEpoch, state, resultRef, reason)
}

func (r *runner) deleteTemp(ctx context.Context, repoRoot, temp string) {
	if temp == "" {
		return
	}
	_ = r.git.DeleteTempRef(ctx, repoRoot, temp)
}

// FenceRequest names the operation of candidate c to the fence.
func FenceRequest(mergeRunID domain.ID, leaseEpoch int64, c Candidate) FenceCheckRequest {
	target := c.OperationTarget
	if target == "" {
		target = c.TargetRef
	}
	return FenceCheckRequest{
		OpID:       domain.SideEffectOpID(c.DossierID, c.IntentRev, domain.ActionMerge, target),
		DossierID:  c.DossierID,
		RunID:      mergeRunID,
		LeaseEpoch: leaseEpoch,
		IntentRev:  c.IntentRev,
		Action:     domain.ActionMerge,
		Target:     target,
	}
}

func normalize(batch Batch) (eligible, rejected []Candidate) {
	seen := make(map[domain.ID]struct{}, len(batch.Candidates))
	for _, c := range batch.Candidates {
		c.TargetRef = batch.TargetRef
		if !acceptableSource(c) || c.Branch == batch.TargetRef {
			rejected = append(rejected, c)
			continue
		}
		if _, ok := seen[c.DossierID]; ok {
			rejected = append(rejected, c)
			continue
		}
		seen[c.DossierID] = struct{}{}
		eligible = append(eligible, c)
	}
	return eligible, rejected
}

func appendResult(dst, src RunResult) RunResult {
	if src.PublishedOID != "" {
		dst.PublishedOID = src.PublishedOID
	}
	if src.RejectionReason != "" {
		dst.RejectionReason = src.RejectionReason
	}
	dst.Committed = append(dst.Committed, src.Committed...)
	dst.Rejected = append(dst.Rejected, src.Rejected...)
	dst.Unknown = append(dst.Unknown, src.Unknown...)
	dst.StaleBase = append(dst.StaleBase, src.StaleBase...)
	dst.Bisected = dst.Bisected || src.Bisected
	return dst
}
