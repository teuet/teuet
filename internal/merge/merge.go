// Package merge implements the deterministic node-side, side-effect-fenced merge
// runner (SPEC §4.9–§4.10, §8.6, §9.6–§9.7). It imports neither kernel nor store; all L0
// checks cross the Fence port.
package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// Sentinel errors returned by the runner and expected from Git adapters.
// Adapters wrap these with %w so errors.Is keeps working (SPEC §4.9–§4.10).
var (
	// ErrFleetTarget means the runner was asked to publish a worker fleet/* ref.
	ErrFleetTarget = errors.New("merge: refusing to publish a fleet ref")
	// ErrInvalidRef means a ref is empty or not safe to pass to Git.
	ErrInvalidRef = errors.New("merge: invalid ref")
	// ErrApplyFailed means a candidate did not apply onto the temporary ref because its
	// changes conflict with the base, not because of a broken Git invocation.
	ErrApplyFailed  = errors.New("merge: candidate did not apply")
	ErrTextConflict = fmt.Errorf("%w: textual conflict", ErrApplyFailed)
	// ErrEnvironment means a Git invocation needed to build or inspect a merge failed for a
	// reason other than a content conflict (e.g. a missing feature on an older Git, a
	// corrupt object, or a filesystem error). The node agent reports this as an environment
	// failure rather than charging it as a merge rejection.
	ErrEnvironment = errors.New("merge: git environment failure")
	// ErrVerifyFailed means the temporary ref failed verification.
	ErrVerifyFailed = errors.New("merge: temporary ref failed verification")
	// ErrAuthorizationRequired means the final fence recorded a new hold.
	ErrAuthorizationRequired = errors.New("merge: authorization required")
	// ErrPushRejected means the protected ref refused the update and the result is known.
	ErrPushRejected = errors.New("merge: protected ref rejected update")
	// ErrOutcomeUnknown means the op_id could not be found or ruled out on the target.
	// The runner records outcome_unknown and does not push again (SPEC §4.10 step 4, §8.6).
	ErrOutcomeUnknown = errors.New("merge: publish outcome unknown")
	// ErrLostPushNotRetried means a publish response was lost, a query showed the op_id is
	// absent, and the runner did not issue another push.
	ErrLostPushNotRetried = errors.New("merge: lost publish was not retried")
	// ErrStaleBase means the protected ref advanced past the delivery's base after it was
	// built (SPEC §4.9, §8.4): a genuine fast-forward rejection distinct from a dead
	// grant owner, resolved by rebuilding and requeuing rather than by a human steer.
	// It satisfies errors.Is(err, ErrPushRejected).
	ErrStaleBase = fmt.Errorf("%w: protected ref advanced past the delivery base", ErrPushRejected)
	// ErrRefTransactionRejected means Git's reference transaction refused the update
	// before anything moved (a hook rejection or a CAS mismatch whose ref did not
	// actually change). The raw subprocess diagnostic stays on the node (K5).
	// It satisfies errors.Is(err, ErrPushRejected).
	ErrRefTransactionRejected = fmt.Errorf("%w: ref transaction rejected", ErrPushRejected)
	// ErrRemoteRefused means a shared Git remote refused the push due to rights, a
	// protected branch, or a remote hook. It is not retried until something changes.
	// It satisfies errors.Is(err, ErrPushRejected).
	ErrRemoteRefused = fmt.Errorf("%w: remote refused push", ErrPushRejected)
	// ErrTargetChanged means the branch's registered publication target changed after the
	// merge was leased; nothing was pushed and the merge should be leased again.
	// It satisfies errors.Is(err, ErrPushRejected).
	ErrTargetChanged = fmt.Errorf("%w: publication target changed", ErrPushRejected)
	// ErrForbiddenCommitMessage means a candidate's commit message carries content that
	// must never reach a published commit on main: a planning handle, or a Git
	// fixup/squash/WIP marker showing the commit was never meant to land as-is
	// (AGENTS.md "Commits and history"). The runner rejects that candidate rather than
	// publish it.
	ErrForbiddenCommitMessage = errors.New("merge: commit message is not publishable")
)

// ReasonStaleBase is the side-effect rejection reason recorded for ErrStaleBase. It is a
// stable string, rather than the error itself, because it crosses the node/kernel RPC
// boundary as a CheckSideEffectResult.Reason.
const ReasonStaleBase = "stale_base"

const CheckRoundWaitPrefix = "check_round_wait:"
const ReasonVerifyReplay = "verify_replay"

var ErrVerifyReplay = errors.New(ReasonVerifyReplay)

func DeferredVerification(reason string) bool {
	return reason == ReasonVerifyReplay || strings.HasPrefix(reason, CheckRoundWaitPrefix)
}

type CheckRoundWait struct {
	RunID  domain.ID
	Reason string
}

func (e *CheckRoundWait) Error() string {
	return CheckRoundWaitPrefix + string(e.RunID) + " " + e.Reason
}

// ReasonSpeculativeRejected identifies an unconfirmed apply or verification rejection.
const ReasonSpeculativeRejected = "speculative_merge_rejected"

// ReasonRefTransactionRejected is the stable ledger reason for ErrRefTransactionRejected.
const ReasonRefTransactionRejected = "ref_transaction_rejected"

// ReasonRemoteRefused prefixes the ledger reason for ErrRemoteRefused, followed by the redacted remote text.
const ReasonRemoteRefused = "remote_refused"

// ReasonTargetChanged is the ledger reason when a branch's registered publication target
// changed before the final publish fence check.
const ReasonTargetChanged = "publish_target_changed"

// ReasonForbiddenCommitMessage is the stable ledger reason for ErrForbiddenCommitMessage.
const ReasonForbiddenCommitMessage = "forbidden_commit_message"

// ReasonRebaseConflict identifies a confirmed replay conflict.
const ReasonRebaseConflict = "rebase_conflict"

// MaxConflictPaths is how many conflicting files a correction names. A node reports at most
// one more, which tells L0 that the list goes on.
const MaxConflictPaths = 50

// TextConflict is the ErrTextConflict that carries the files Git left unmerged.
type TextConflict struct{ Paths []string }

func (e *TextConflict) Error() string { return ErrTextConflict.Error() }
func (e *TextConflict) Unwrap() error { return ErrTextConflict }

// ReasonCombinedFailure is the stable ledger reason of a candidate whose replayed tree fails
// tests that pass on the candidate alone and on the protected tip (SPEC §4.9). The reason
// continues with the tested tip and the failures, see CombinedFailure.Reason.
const ReasonCombinedFailure = "combined_failure"

// CombinedFailure is returned by Git.VerifyTempRef when the replayed delivery fails packages
// that pass on the tip: the delivery and main each pass alone and fail together.
type CombinedFailure struct {
	Tip      string   // protected tip the replayed tree was tested against
	Failures []string // package and test diagnostics
	Checks   []BatchCheck
}

func (e *CombinedFailure) Error() string {
	return "merge: replayed tree fails tests that pass on the protected tip"
}

// Reason is the ledger reason: ReasonCombinedFailure, the tip, then the failures.
func (e *CombinedFailure) Reason() string {
	detail := []rune(strings.Join(e.Failures, "; "))
	if len(detail) > 1000 {
		detail = detail[:1000]
	}
	parts := []string{ReasonCombinedFailure + " tip=" + e.Tip}
	if len(detail) > 0 {
		parts = append(parts, string(detail))
	}
	for _, check := range e.Checks {
		parts = append(parts, check.FailureReason())
	}
	return strings.Join(parts, " ")
}

// CombinedTimeout records an inconclusive scoped Go check on a replayed tree.
type CombinedTimeout struct {
	Tip     string               `json:"tip"`
	Timeout domain.ScopedTimeout `json:"timeout"`
	Check   string               `json:"check,omitempty"`
}

func (e *CombinedTimeout) Error() string {
	return "combined scoped Go tests reached their time limit"
}

func (e *CombinedTimeout) Reason() string {
	raw, _ := json.Marshal(e)
	return domain.ReasonScopedTimeout + " " + string(raw)
}

func ParseCombinedTimeout(reason string) *CombinedTimeout {
	raw, ok := strings.CutPrefix(reason, domain.ReasonScopedTimeout+" ")
	var e CombinedTimeout
	if !ok || json.Unmarshal([]byte(raw), &e) != nil || !domain.ValidOID(e.Tip) {
		return nil
	}
	return &e
}

// IsCombinedFailure reports whether a ledger reason was written by CombinedFailure.Reason.
func IsCombinedFailure(reason string) bool {
	_, _, ok := ParseCombinedFailure(reason)
	return ok
}

// ParseCombinedFailure splits a ledger reason written by CombinedFailure.Reason.
func ParseCombinedFailure(reason string) (tip, failures string, ok bool) {
	rest, ok := strings.CutPrefix(reason, ReasonCombinedFailure)
	if !ok {
		return "", "", false
	}
	if rest != "" && rest[0] != ' ' {
		return "", "", false
	}
	tip, failures, _ = strings.Cut(strings.TrimSpace(rest), " ")
	return strings.TrimPrefix(tip, "tip="), failures, true
}

// maxAutoRebase bounds how many times the runner rebuilds and re-publishes a candidate
// after a stale-base push before giving up and surfacing the rejection like any other
// (SPEC §4.9: "a tip that advances after the replay is a stale base"). A clean auto-rebase
// stays inside one Execute call and is never reported as a merge-run failure.
const maxAutoRebase = 3

// IsFleetBranch reports whether ref is a worker-writable fleet/* branch rather than a protected ref (SPEC §9.6).
func IsFleetBranch(ref string) bool {
	return domain.IsFleetBranch(ref)
}

// Candidate is one ready dossier delivery branch queued for merge onto TargetRef (SPEC §4.9).
type Candidate struct {
	DossierID             domain.ID
	IntentRev             domain.Revision
	RunID                 domain.ID
	Branch                string
	CommitOID             string
	DeliverySHA256        domain.Hash `json:",omitempty"`
	LeaseRunID            domain.ID   `json:",omitempty"`
	TargetRef             string
	OperationTarget       string      `json:",omitempty"`
	PreserveDirtyCheckout bool        `json:",omitempty"`
	VerifyOnReplay        bool        `json:",omitempty"`
	VerifiedBase          string      `json:",omitempty"`
	VerifiedTree          string      `json:",omitempty"`
	Checking              []Candidate `json:",omitempty"`
	// Checks are the item's commands for the combined test; without one a Go module has a default (SPEC §4.9).
	Checks []domain.Check `json:",omitempty"`
}

// Batch is an ordered merge brief for one repository and branch (SPEC §4.9).
type Batch struct {
	RepoID     domain.ID
	TargetRef  string
	Candidates []Candidate
}

// IsStack reports whether the batch was leased as a check stack.
func (b Batch) IsStack() bool {
	return len(b.Candidates) > 0 && b.Candidates[0].LeaseRunID != ""
}

// Git abstracts local/remote Git operations performed by the node-side merge runner (SPEC §4.9–§4.10, §9.6).
type Git interface {
	FetchRef(ctx context.Context, repoRoot, ref string) (oid string, err error)
	CreateTempRef(ctx context.Context, repoRoot, baseOID string) (tempRef string, err error)
	// ApplyCandidate fast-forwards tempRef to the candidate commit, or to its commits replayed
	// onto tempRef. It never creates a merge commit (SPEC §4.9).
	ApplyCandidate(ctx context.Context, repoRoot, tempRef string, candidate Candidate) (newOID string, err error)
	// CommitMessage returns the full raw message (subject and body) of the commit at
	// oid, so the runner's commit-message guard can inspect it before anything is
	// pushed (AGENTS.md "Commits and history").
	CommitMessage(ctx context.Context, repoRoot, oid string) (string, error)
	// VerifyTempRef checks tempRef holds a commit. For a candidate replayed onto tip it also
	// tests the combination: it returns a *CombinedFailure when the delivery and the commits
	// on tip each pass alone and fail together (SPEC §4.9).
	VerifyTempRef(ctx context.Context, repoRoot, tempRef, tip string, candidate Candidate) error
	PushFastForward(ctx context.Context, repoRoot, tempRef, targetRef string, opID domain.Hash) (publishedOID string, err error)
	// QueryOpID queries the target ref before any retry after a lost or timed-out publish (SPEC §4.10 step 4, §8.6).
	QueryOpID(ctx context.Context, repoRoot, targetRef string, opID domain.Hash) (committed bool, known bool, publishedOID string, err error)
	DeleteTempRef(ctx context.Context, repoRoot, tempRef string) error
}

// FenceCheckRequest validates lease epoch and final irreversible-action guards with L0 immediately before publish (SPEC §4.10, §9.7).
type FenceCheckRequest struct {
	OpID       domain.Hash
	DossierID  domain.ID
	RunID      domain.ID
	LeaseEpoch int64
	IntentRev  domain.Revision
	Action     domain.SideEffectAction
	Target     string
}

// FenceCheckResult reports whether L0 authorized the protected-ref update (SPEC §4.10).
type FenceCheckResult struct {
	Allowed    bool
	State      domain.SideEffectState
	Reason     string
	PendingOID string
}

// Fence is the kernel fencing client invoked before any protected-ref update and after completion or timeout (SPEC §4.10, §8.6).
type Fence interface {
	Check(ctx context.Context, req FenceCheckRequest) (FenceCheckResult, error)
	RecordOutcome(ctx context.Context, opID domain.Hash, runID domain.ID, leaseEpoch int64, state domain.SideEffectState, resultRef, reason string, conflictPaths ...string) error
}

// RunResult is what happened to the candidate of one merge (SPEC §4.9–§4.10).
type RunResult struct {
	// State is committed, fence_rejected or outcome_unknown, and empty when Execute failed
	// before it knew one.
	State           domain.SideEffectState
	PublishedOID    string
	RejectionReason string
	// StaleBase marks a rejection only because the target advanced past the delivery base,
	// so the caller can requeue a rebuild instead of charging rework.
	StaleBase bool
}

// Runner publishes one candidate with pre-publish fence checks and query-before-retry (SPEC §4.9–§4.10, §8.6).
type Runner interface {
	Execute(ctx context.Context, repoRoot string, mergeRunID domain.ID, leaseEpoch int64, repoID domain.ID, candidate Candidate) (RunResult, error)
}

// NewRunner constructs a deterministic node-side merge runner over injected Git and Fence ports (SPEC §4.9–§4.10).
func NewRunner(git Git, fence Fence) Runner {
	return &runner{git: git, fence: fence}
}
