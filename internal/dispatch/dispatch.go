// Package dispatch implements fast-path selection, routing, soft path claims,
// lease pull and expiry reclaim, kernel-classified attempts, review scheduling, and
// observe-only cost recording (SPEC §4.1, §4.3–§4.6, §4.9, §7.3, §8.3–§8.5, §10.1).
package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/store"
)

// Routing, lease, review, and cost-estimate defaults (SPEC §4.3–§4.5, §8.3, §10.1, Appendix A).
// RunCapMultiplier and DossierCapMultiplier only seed cost-cap calibration rows; cost
// never stops, downgrades, or parks work (SPEC §10.1).
const (
	PolicyPackVer         = "phase1-v1"
	RouterStateVer        = "phase1-static"
	HeartbeatInterval     = 30 * time.Second
	LeaseTTL              = 120 * time.Second
	QuotaWaitWindow       = 30 * time.Minute
	QuotaWaitOverdueGrace = 5 * time.Minute
	TierMedianMinSamples  = 10
	RunCapMultiplier      = 3.0
	DossierCapMultiplier  = 5.0

	// defaultVendorWaitMinutes applies when the policy pack sets no other_vendor_wait_minutes.
	defaultVendorWaitMinutes = int(QuotaWaitWindow / time.Minute)
	// VendorWaitPrefix precedes the author's vendor in the reason of a held review (SPEC §4.3).
	VendorWaitPrefix = "waiting for a reviewer of another vendor than "
	// RepoWaitPrefix precedes the repositories each node lacks for an item with several.
	RepoWaitPrefix = "no node serves every repository of the item: "
)

// HostHeartbeatFresh reports whether the supervisor checked in within one lease TTL.
func HostHeartbeatFresh(hb domain.NodeHeartbeat, at time.Time) bool {
	return !hb.HostSeenAt.IsZero() && at.Before(hb.HostSeenAt.Add(LeaseTTL))
}

// TriggerEvidence is what a proposer run is about and the evidence its brief shows.
type TriggerEvidence struct {
	Cause string   `json:"cause"`
	Refs  []string `json:"refs"`
}

// TriggerField is the change of the queued event that holds the TriggerEvidence.
const TriggerField = "trigger"

// EnqueueRequest asks the scheduler to filter arms, check budgets, and queue a run for a ready dossier (SPEC §4.1, §4.3, §5.2, §6.4, §7.3).
type EnqueueRequest struct {
	DossierID        domain.ID
	Role             domain.RunRole
	Kind             domain.RunKind  // set when the caller needs the kind before enqueue
	Cause            domain.RunCause // requested cause, subject to the worker's leased history
	Continue         bool            // continue the last worker's round under its original cause
	FailoverFrom     *domain.ID
	Provenance       domain.RunProvenance
	Pools            []domain.PoolSnapshot
	Now              time.Time
	ShadowProposalID *domain.ID
	ShadowOfRunID    *domain.ID
	TriggerKind      string
	Trigger          *TriggerEvidence
	BriefOverride    string
	CAS              cas.Store   // keeps the brief of a self-contained run; nil leaves it on the event
	keptBrief        domain.Hash // the brief of the run that this one replaces
	// LowestEffort asks the scheduler for the lowest effort the chosen model's runtime
	// declares, instead of the role's usual tier-floor default: a mechanical rework (e.g.
	// a merge-conflict rebase) is cheaper to run than the original attempt it is patching.
	LowestEffort bool
}

// AsRun is the requested run as far as its kind goes.
func (r EnqueueRequest) AsRun() domain.Run {
	run := domain.Run{Role: r.Role, Kind: r.Kind, TriggerKind: r.TriggerKind, ShadowProposalID: r.ShadowProposalID}
	if r.DossierID != "" {
		run.DossierID = &r.DossierID
	}
	if run.Kind == "" {
		return run.Classified()
	}
	return run
}

// Transfer carries what a node needs to reuse a predecessor's worktree and write a
// transfer note for a new session in it (SPEC §8.7).
type Transfer struct {
	PriorRuntime   string      `json:",omitempty"`
	PriorModel     string      `json:",omitempty"`
	Reason         string      `json:",omitempty"`
	WorktreeRunIDs []domain.ID `json:",omitempty"`
	LostWorker     bool        `json:",omitempty"`
}

// EnqueueResult returns either a queued run or the derived wait reason (SPEC §4.1, §4.3, §10.1).
type EnqueueResult struct {
	Queued     bool
	Run        *domain.Run
	WaitReason domain.WaitingOn
	Cause      string
}

// AcceptanceTarget restricts one node pull to the named delivery. It grants no authority.
type AcceptanceTarget struct {
	Role           domain.RunRole  `json:"role"`
	DossierID      domain.ID       `json:"dossier_id"`
	IntentRev      domain.Revision `json:"intent_rev"`
	ArtifactSHA256 domain.Hash     `json:"artifact_sha256"`
}

func (t AcceptanceTarget) Valid() bool {
	return (t.Role == domain.RunReviewer || t.Role == domain.RunVerifier) &&
		t.DossierID != "" && t.IntentRev > 0 && domain.ValidDigest(t.ArtifactSHA256)
}

// PullRequest asks the scheduler to grant one eligible queued run to a pull-only node (SPEC §4.1, §4.9, §8.3, §9.3).
type PullRequest struct {
	Target   *AcceptanceTarget
	NodeID   domain.ID
	Pools    []domain.PoolSnapshot
	Now      time.Time
	Capacity *domain.NodeCapacity
	Instance string
	Retired  map[domain.ID]*time.Time
	CAS      cas.Store // holds the briefs of self-contained runs

}

// PullResult returns the granted lease, deterministic default brief, and soft path claims (SPEC §4.1, §4.9, §8.3).
type PullResult struct {
	Leased       bool
	Run          *domain.Run
	LeaseNonce   string
	Brief        string
	SpaceContext string
	PathClaims   []domain.PathClaim
	// RepoIDs are the dossier's explicit repo targets in brief order, or in publication order for a
	// worker on several; BaseRefs maps each repository the run works on to its resolved protected
	// ref (worker/reviewer leases only). The node
	// resolves repo and worktree base from these, never from brief prose.
	RepoIDs  []domain.ID
	BaseRefs map[domain.ID]string
	// SharedTargets maps each repository whose branch lands on a shared Git remote to its
	// "git=<URL>#<branch>" target so the node fetches it before preparing any worktree.
	SharedTargets map[domain.ID]string
	// RepoDirs names the directory of each repository of an item with several (see repoDirs).
	RepoDirs map[domain.ID]string
	// Place is the place of an operation, whose permission a worker takes before it starts. On a
	// reviewer lease it is the place the reviewed files leave for (see leasePlace).
	Place string
	// DeliverySHA256s maps each repository to the commit artifact hash the current
	// delivery pins there: the node checks the reviewer's worktree out at this exact commit
	// instead of leaving it at BaseRefs, so review evidence is never taken from a checkout that
	// never saw the delivery. A worker on several repositories starts from these commits and
	// repeats the entry of each repository it leaves unchanged.
	DeliverySHA256s map[domain.ID]domain.Hash
	// DeliveryPatchIdentities maps each repository to the full patch identity recorded for the
	// earlier multi-repository delivery so kept entries keep their original proof.
	DeliveryPatchIdentities map[domain.ID]domain.Hash
	// DeliveryBases names the commit each repository of the delivery was written on. It stays the
	// base of a review and of kept entries when the target moves, also by the delivery's landing.
	DeliveryBases map[domain.ID]string
	// LandedRepoIDs lists for a worker the repositories whose target holds the last delivery, so it
	// goes on at the present tip.
	LandedRepoIDs []domain.ID
	// ReviewedSHA256s maps each repository to its commit in the delivery that the review before
	// this one judged and that was sent back; a bundle has the key "". The node shows what changed since.
	ReviewedSHA256s map[domain.ID]domain.Hash
	// ConflictReview reports that this review judges only the changes since an approved patch
	// since the approved delivery in ReviewedSHA256s (SPEC §4.4).
	ConflictReview bool
	// MayRepair lets the reviewer repair a small problem itself (see MayRepair).
	MayRepair bool
	// ReviewArtifact pins the dossier delivery, including the manifest for multiple repositories
	// on reviewer leases, and the unmerged single-repository delivery on eligible worker leases.
	ReviewArtifact domain.Hash `json:",omitempty"`
	DeliveryFiles  domain.Hash `json:",omitempty"`
	// EarlierCommits names the last delivered commits when they differ from the worker’s starting material.
	EarlierCommits map[domain.ID]domain.Hash
	// CommitBundles lists CAS bundle artifacts (ArtifactOther) carrying git objects for
	// stopped-worker commits so another node can unbundle before replaying.
	CommitBundles []domain.Hash `json:",omitempty"`
	// ChangedPaths is the current delivery's recorded changed-path list (reviewer leases
	// only): named in the brief as the reviewer's required citation evidence.
	ChangedPaths []string
	// WallCap is the dossier wall-time cap, when set: the node bounds one run by it.
	WallCap *time.Duration
	// NamedModel reports that the item explicitly named the run's model (runtime/model),
	// so adapters that encode effort into the model name pass it verbatim.
	NamedModel bool `json:",omitempty"`
	// Reference is kept out of Brief and of the resume delta, so the node adds it once to either.
	Reference Reference
	// DesignRun is true when a worker lease asks for a design-only run before code.
	DesignRun bool
	// DesignReview is true when a reviewer lease reviews a design artifact rather than code.
	DesignReview bool
	// DesignArtifact is the current intent revision's design artifact hash when one exists.
	DesignArtifact domain.Hash
	// Transfer carries predecessor metadata and worktree history for a reused worker directory (SPEC §8.7).
	Transfer Transfer
}

// LeaseNonceHash is the stored fingerprint of the nonce sent in a lease grant.
func LeaseNonceHash(nonce string) domain.Hash {
	digest := sha256.Sum256([]byte(nonce))
	return domain.Hash(hex.EncodeToString(digest[:]))
}

// ExpiryResult records one expired lease reclaimed during a sweep (SPEC §8.4).
type ExpiryResult struct {
	LostRun     domain.Run
	Attempt     domain.Attempt
	RequeuedRun *domain.Run
	// OpenPoolID, when set, reports that consecutive lease_lost attempts on this
	// pool hit the circuit-breaker threshold: the kernel marks the pool unavailable
	// (domain.PoolUnavailableRepeatedLeaseLoss) so no node re-grants it on its own
	// next Pull, until a fresh successful probe clears it.
	OpenPoolID *domain.ID
	// LeaseLossStop, when set, reports that the threshold was hit with no other
	// eligible arm to try: the kernel parks the dossier (with a backoff
	// reactivation) instead of leasing the same doomed arm again (SPEC §4.5, §8.4).
	LeaseLossStop string
}

// KernelFailureRequest asks the scheduler to classify an adapter-reported quota, auth, or environment failure
// into a non-budget-consuming attempt and replacement run (SPEC §4.5–§4.6, §8.5).
type KernelFailureRequest struct {
	Run        domain.Run
	Dossier    domain.Dossier
	ErrorClass string
	Reason     string
	Evidence   []string
	Pools      []domain.PoolSnapshot
	Now        time.Time
	// Silent marks a worker the node ended for silence: its replacement continues in the
	// same worktree with a fresh session (SPEC §8.7).
	Silent bool
}

// KernelFailureResult returns the attempt to persist and any replacement queued run (SPEC §4.5–§4.6).
type KernelFailureResult struct {
	Attempt     domain.Attempt
	RequeuedRun *domain.Run
	OpenPoolID  *domain.ID
	// PlatformRefused reports that a second vendor refused the item in this role, or that no
	// other vendor can take it: the kernel asks the owner instead of queuing a run (SPEC §4.5).
	PlatformRefused bool
	// EnvironmentStop, when set, reports that consecutive environment failures hit
	// the circuit-breaker threshold: the kernel parks the dossier (with a backoff
	// reactivation) instead of leasing yet another doomed retry (SPEC §4.6).
	EnvironmentStop string
}

// Scheduler evaluates deterministic fast-path routing, leasing, expiry reclaim, and transient failure
// classification within a kernel-owned transaction (SPEC §1.3 K2, §4.1, §4.3–§4.6, §8.3–§8.5, §10.1).
type Scheduler interface {
	Waits(context.Context, store.Reader, PullRequest) (map[domain.ID]domain.DossierWait, error)
	Enqueue(ctx context.Context, tx store.Tx, req EnqueueRequest) (EnqueueResult, error)
	Pull(ctx context.Context, tx store.Tx, req PullRequest) (PullResult, error)
	HeartbeatExpiry(ctx context.Context, tx store.Tx, pools []domain.PoolSnapshot, now time.Time, renewed func(domain.Run) bool) ([]ExpiryResult, error)
	ReapUnleasableQueuedRuns(ctx context.Context, tx store.Tx, pools []domain.PoolSnapshot, now time.Time) ([]Unleasable, error)
	ClassifyKernelFailure(ctx context.Context, tx store.Tx, req KernelFailureRequest) (KernelFailureResult, error)
}

// New constructs the deterministic scheduler with static routing (SPEC §1.3 K2, §4.1, §4.3).
func New(ids domain.IDGenerator) Scheduler {
	return NewWithGenome(ids, nil)
}

// NewWithGenome constructs a scheduler backed by router_state bandit scoring and
// policy_pack brief templates, anti-patterns, and global rules (SPEC §4.1, §4.3, §5.2, §6.1, §6.4).
func NewWithGenome(ids domain.IDGenerator, gm genome.Router) Scheduler {
	return &scheduler{
		ids:    ids,
		genome: gm,
	}
}
