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
	git   Git
	fence Fence
}

type publicationKey struct{}

// CombinedTest is what one landing knows about the combined test. Tip is the protected tip the
// candidate last passed it on, so a rebuild after main moved retests only what the move affects;
// Skipped says why a replayed candidate was not tested.
type CombinedTest struct {
	Tip, Skipped string
	Replay       *domain.CheckReplay
}

type testedKey struct{}

// Tested returns the state of the combined test in this landing, which the Git adapter reads
// and sets; outside a landing it is empty.
func Tested(ctx context.Context) *CombinedTest {
	if p, ok := ctx.Value(testedKey{}).(*CombinedTest); ok {
		return p
	}
	return &CombinedTest{}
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

// PublicationNotApplied returns the candidate the preceding ref update rejected as stale.
func PublicationNotApplied(ctx context.Context) string {
	p, _ := ctx.Value(publicationKey{}).(publication)
	return p.notAppliedOID
}

// WithDirtyCheckoutPreserved lets a protected update advance a branch whose checkout has uncommitted changes.
func WithDirtyCheckoutPreserved(ctx context.Context) context.Context {
	p, _ := ctx.Value(publicationKey{}).(publication)
	p.preserveDirtyCheckout = true
	return context.WithValue(ctx, publicationKey{}, p)
}

type publication struct {
	request               FenceCheckRequest
	repoID                domain.ID
	baseOID               string
	notAppliedOID         string
	preserveDirtyCheckout bool
}

var (
	errRunnerDeps = errors.New("merge: runner requires git and fence")
	errRepoRoot   = errors.New("merge: repository root is required")
	errMergeRun   = errors.New("merge: merge run id is required")
	errLeaseEpoch = errors.New("merge: lease epoch must be positive")
	errTempRef    = errors.New("merge: temporary ref is not private")
	errEmptyTip   = errors.New("merge: protected tip is empty")
	errEmptyPush  = errors.New("merge: push returned an empty oid")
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

// Execute publishes one fleet branch onto its protected ref, or records why it did not.
// Fence.Check runs before the protected tip is fetched and again immediately before push.
// QueryOpID runs before every push. A lost or undetermined push is not repeated (SPEC §4.10).
//
// A push rejected only because the target moved past the base built for it (ErrStaleBase)
// is rebuilt onto the new tip and retried in place, up to maxAutoRebase times: buildTemp
// re-fetches the tip, replays the candidate onto it, and VerifyTempRef re-runs the
// combined test on the rebased tree before anything is pushed again. Only a textual conflict
// git cannot resolve (ApplyCandidate/VerifyTempRef failing after a rebase) or a failing test
// is reported back as a rejection; a clean auto-rebase publishes and never surfaces as a
// failed merge (SPEC §4.9).
func (r *runner) Execute(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, repoID domain.ID, c Candidate) (acc RunResult, err error) {
	if err := ctx.Err(); err != nil {
		return RunResult{}, err
	}
	if r.git == nil || r.fence == nil {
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
	if IsFleetBranch(c.TargetRef) {
		return RunResult{}, ErrFleetTarget
	}
	if !validRef(c.TargetRef) {
		return RunResult{}, ErrInvalidRef
	}
	if !acceptableSource(c) {
		return RunResult{State: domain.SideEffectFenceRejected}, nil
	}

	ctx = context.WithValue(ctx, publicationKey{}, publication{repoID: repoID})
	req := FenceRequest(mergeRunID, leaseEpoch, c)
	state, err := r.preflight(ctx, repoRoot, req, c.TargetRef, &acc)
	if state == domain.SideEffectOutcomeUnknown {
		return acc, errors.Join(ErrOutcomeUnknown, err)
	}
	if err != nil || state != domain.SideEffectRequested {
		return acc, err
	}

	ctx = context.WithValue(ctx, testedKey{}, &CombinedTest{})
	rebased := false
	conflictRetried := false
	var notAppliedOID string
	for attempt := 0; ; attempt++ {
		retry, viaConflict, err := r.attemptLand(ctx, repoRoot, req, c, &acc, &notAppliedOID, rebased, conflictRetried, attempt)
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

func acceptableSource(c Candidate) bool {
	return c.DossierID != "" && domain.ValidOID(c.CommitOID) && validRef(c.Branch) && IsFleetBranch(c.Branch)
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
func (r *runner) attemptLand(ctx context.Context, repoRoot string, req FenceCheckRequest, c Candidate, acc *RunResult, notAppliedOID *string, rebased, conflictRetried bool, attempt int) (retry, viaConflict bool, err error) {
	temp, base, newOID, err := r.buildTemp(ctx, repoRoot, c)
	if err != nil {
		if errors.Is(err, ErrForbiddenCommitMessage) {
			acc.State = domain.SideEffectFenceRejected
			return false, false, r.recordNotApplied(ctx, repoRoot, req, c.TargetRef, ReasonForbiddenCommitMessage)
		}
		var timeout *CombinedTimeout
		if errors.As(err, &timeout) {
			acc.State = domain.SideEffectFenceRejected
			acc.RejectionReason = timeout.Error()
			return false, false, r.recordNotApplied(ctx, repoRoot, req, c.TargetRef, timeout.Reason())
		}
		var combined *CombinedFailure
		if errors.As(err, &combined) {
			acc.State = domain.SideEffectFenceRejected
			acc.RejectionReason = combined.Error()
			return false, false, r.recordNotApplied(ctx, repoRoot, req, c.TargetRef, combined.Reason())
		}
		if errors.Is(err, ErrTextConflict) && !rebased && !conflictRetried {
			return true, true, nil
		}
		if errors.Is(err, ErrApplyFailed) || errors.Is(err, ErrVerifyFailed) {
			acc.State = domain.SideEffectFenceRejected
			// A rebase conflict (true stale-push rebuild) confirms on any apply or verify
			// failure, as it always has; a bare confirmation replay only confirms on a
			// repeated apply (textual) failure.
			reason := ReasonSpeculativeRejected
			if rebased || (conflictRetried && errors.Is(err, ErrApplyFailed)) {
				reason = ReasonRebaseConflict
			}
			conflict := &TextConflict{}
			errors.As(err, &conflict)
			return false, false, r.recordNotApplied(ctx, repoRoot, req, c.TargetRef, reason, conflict.Paths...)
		}
		return false, false, r.failNotApplied(ctx, repoRoot, req, c.TargetRef, err)
	}
	defer r.deleteTemp(ctx, repoRoot, temp)

	if err := ctx.Err(); err != nil {
		return false, false, r.failNotApplied(ctx, repoRoot, req, c.TargetRef, err)
	}
	resolved, err := r.resolvePush(ctx, repoRoot, req, c.TargetRef, acc)
	if err != nil || resolved {
		return false, false, err
	}

	// The target query can block. Recheck the lease just before publishing.
	state, reason, pendingOID, err := r.checkFence(ctx, req)
	if err != nil {
		return false, false, err
	}
	if state != domain.SideEffectRequested {
		acc.noteOutcome(state, reason)
		if state == domain.SideEffectOutcomeUnknown {
			return false, false, ErrOutcomeUnknown
		}
		return false, false, nil
	}
	if pendingOID != "" {
		ctx = WithPendingOID(ctx, pendingOID)
	}

	_, repoID := Publication(ctx)
	pushCtx := context.WithValue(ctx, publicationKey{}, publication{request: req, repoID: repoID, baseOID: base, notAppliedOID: *notAppliedOID, preserveDirtyCheckout: c.PreserveDirtyCheckout})
	published, pushErr := r.git.PushFastForward(pushCtx, repoRoot, temp, c.TargetRef, req.OpID)
	if pushErr == nil {
		if published == "" {
			return false, false, errEmptyPush
		}
		acc.State, acc.PublishedOID = domain.SideEffectCommitted, published
		reason := "fast-forward published"
		if skipped := Tested(ctx).Skipped; skipped != "" {
			reason += "; combined test skipped: " + skipped
		}
		return false, false, r.record(ctx, req, domain.SideEffectCommitted, published, reason)
	}

	if errors.Is(pushErr, ErrStaleBase) && attempt < maxAutoRebase {
		*notAppliedOID = newOID
		return true, false, nil
	}
	if errors.Is(pushErr, ErrAuthorizationRequired) {
		acc.State = domain.SideEffectFenceRejected
		acc.RejectionReason = domain.SideEffectAuthorizationRequired
		return false, false, nil
	}
	if errors.Is(pushErr, ErrTargetChanged) {
		acc.State = domain.SideEffectFenceRejected
		acc.RejectionReason = ReasonTargetChanged
		return false, false, nil
	}
	if errors.Is(pushErr, ErrEnvironment) {
		return false, false, r.failNotApplied(ctx, repoRoot, req, c.TargetRef, pushErr)
	}

	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if errors.Is(pushErr, ErrRemoteRefused) {
		if recErr := r.recordNotApplied(recovery, repoRoot, req, c.TargetRef, notAppliedReason(pushErr)); recErr != nil {
			return false, false, recErr
		}
		acc.State = domain.SideEffectFenceRejected
		acc.RejectionReason = pushErr.Error()
		return false, false, nil
	}
	if newOID != "" {
		recovery = WithPendingOID(recovery, newOID)
	}
	// Whatever the failure, read the target back: the op marker is written in the
	// same ref transaction as the update, so an absent marker on a readable target
	// proves nothing changed and the grant is released as not applied.
	resolved, rerr := r.resolvePush(recovery, repoRoot, req, c.TargetRef, acc)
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
		acc.State = domain.SideEffectFenceRejected
		acc.RejectionReason = pushErr.Error()
		acc.StaleBase = errors.Is(pushErr, ErrStaleBase)
		return false, false, nil
	}
	return false, false, fmt.Errorf("merge: push %s: %w", c.TargetRef, pushErr)
}

// preflight fences and checks the target before any temporary ref is built.
func (r *runner) preflight(ctx context.Context, repoRoot string, req FenceCheckRequest, target string, acc *RunResult) (domain.SideEffectState, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	state, value, pendingOID, err := r.checkFence(ctx, req)
	if err != nil {
		return "", err
	}
	if pendingOID != "" {
		ctx = WithPendingOID(ctx, pendingOID)
	}
	switch state {
	case domain.SideEffectRequested:
		state, value, err = r.queryOutcome(ctx, repoRoot, req, target)
	case domain.SideEffectCommitted:
		_, _, value, err = r.git.QueryOpID(ctx, repoRoot, target, req.OpID)
	}
	if err == nil || state == domain.SideEffectOutcomeUnknown {
		acc.noteOutcome(state, value)
	}
	return state, err
}

func (r *runner) checkFence(ctx context.Context, req FenceCheckRequest) (domain.SideEffectState, string, string, error) {
	res, err := r.fence.Check(ctx, req)
	if err != nil {
		return "", "", "", err
	}
	switch {
	case res.State == domain.SideEffectOutcomeUnknown || res.State == domain.SideEffectCommitted:
		return res.State, "", res.PendingOID, nil
	case !res.Allowed || res.State == domain.SideEffectFenceRejected:
		return domain.SideEffectFenceRejected, res.Reason, res.PendingOID, nil
	default:
		return domain.SideEffectRequested, "", res.PendingOID, nil
	}
}

func (acc *RunResult) noteOutcome(state domain.SideEffectState, value string) {
	switch state {
	case domain.SideEffectOutcomeUnknown:
		acc.State = state
	case domain.SideEffectCommitted:
		acc.State, acc.PublishedOID = state, value
	case domain.SideEffectFenceRejected:
		acc.State, acc.RejectionReason = state, value
	}
}

// resolvePush checks the operation marker just before a push or after a lost reply.
func (r *runner) resolvePush(ctx context.Context, repoRoot string, req FenceCheckRequest, target string, acc *RunResult) (bool, error) {
	state, oid, err := r.queryOutcome(ctx, repoRoot, req, target)
	acc.noteOutcome(state, oid)
	switch state {
	case domain.SideEffectOutcomeUnknown:
		return true, errors.Join(ErrOutcomeUnknown, err)
	case domain.SideEffectCommitted:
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

// buildTemp fetches the protected tip only after the caller has fenced the candidate,
// then applies it onto a private temporary ref.
func (r *runner) buildTemp(ctx context.Context, repoRoot string, c Candidate) (string, string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", "", err
	}
	base, err := r.git.FetchRef(ctx, repoRoot, c.TargetRef)
	if err != nil {
		return "", "", "", fmt.Errorf("merge: fetch protected tip: %w", err)
	}
	if base == "" {
		return "", "", "", errEmptyTip
	}
	temp, err := createCandidateRef(ctx, r.git, repoRoot, c.TargetRef, base)
	if err != nil {
		return "", "", "", err
	}
	newOID, err := applyCandidate(ctx, r.git, repoRoot, temp, c)
	if err != nil {
		r.deleteTemp(ctx, repoRoot, temp)
		return "", "", "", err
	}
	if err := r.git.VerifyTempRef(ctx, repoRoot, temp, base, c); err != nil {
		r.deleteTemp(ctx, repoRoot, temp)
		var combined *CombinedFailure
		if errors.As(err, &combined) {
			return "", "", "", err
		}
		if errors.Is(err, ErrVerifyFailed) {
			return "", "", "", ErrVerifyFailed
		}
		return "", "", "", fmt.Errorf("merge: verify temporary ref: %w", err)
	}
	return temp, base, newOID, nil
}

func createCandidateRef(ctx context.Context, git Git, root, target, base string) (string, error) {
	temp, err := git.CreateTempRef(ctx, root, base)
	if err != nil {
		return "", fmt.Errorf("merge: create temporary ref: %w", err)
	}
	if IsFleetBranch(temp) || temp == target || !validRef(temp) {
		return "", errTempRef
	}
	return temp, nil
}

func applyCandidate(ctx context.Context, git Git, root, temp string, c Candidate) (string, error) {
	oid, err := git.ApplyCandidate(ctx, root, temp, c)
	if err != nil {
		return "", fmt.Errorf("merge: apply %s: %w", c.DossierID, err)
	}
	message, err := git.CommitMessage(ctx, root, oid)
	if err != nil {
		return "", fmt.Errorf("merge: read commit message for %s: %w", c.DossierID, err)
	}
	if ForbiddenCommitMessage(message) {
		return "", ErrForbiddenCommitMessage
	}
	return oid, nil
}

// recordNotApplied releases the grant as fence_rejected with the observed target tip as
// evidence (empty when the tip cannot be read; nothing was updated either way).
func (r *runner) recordNotApplied(ctx context.Context, repoRoot string, req FenceCheckRequest, target, reason string, conflictPaths ...string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	tip, _ := r.git.FetchRef(ctx, repoRoot, target)
	return r.record(ctx, req, domain.SideEffectFenceRejected, tip, reason, conflictPaths...)
}

// failNotApplied records a failure found before any ref update and returns cause.
func (r *runner) failNotApplied(ctx context.Context, repoRoot string, req FenceCheckRequest, target string, cause error) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(cause, r.recordNotApplied(recovery, repoRoot, req, target, notAppliedReason(cause)))
}

// notAppliedReason is the stable ledger reason for a failure that changed nothing (K5).
func notAppliedReason(err error) string {
	if wait := new(CheckRoundWait); errors.As(err, &wait) {
		return wait.Error()
	}
	switch {
	case errors.Is(err, ErrStaleBase):
		return ReasonStaleBase
	case errors.Is(err, ErrVerifyReplay):
		return ReasonVerifyReplay
	case errors.Is(err, ErrRemoteRefused):
		detail := strings.TrimPrefix(err.Error(), ErrRemoteRefused.Error())
		detail = strings.TrimSpace(strings.TrimPrefix(detail, ":"))
		if detail != "" {
			return ReasonRemoteRefused + ": " + detail
		}
		return ReasonRemoteRefused
	case errors.Is(err, ErrRefTransactionRejected):
		return ReasonRefTransactionRejected
	case errors.Is(err, ErrPushRejected):
		return "push_rejected"
	}
	return "merge_not_applied"
}

func (r *runner) record(ctx context.Context, req FenceCheckRequest, state domain.SideEffectState, resultRef, reason string, conflictPaths ...string) error {
	return r.fence.RecordOutcome(ctx, req.OpID, req.RunID, req.LeaseEpoch, state, resultRef, reason, conflictPaths...)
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
