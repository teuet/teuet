// Package kernel defines the deterministic L0 command and read API (SPEC §1.3).
package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/coord"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/evolution"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/inbox"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/observer"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
	"github.com/teuet/teuet/internal/work"
)

var (
	// ErrInvalid means command inputs or transition guards failed (SPEC §3.2).
	ErrInvalid = errors.New("invalid kernel command")
	// ErrForbidden means the caller lacks authority for the requested action (SPEC §9.2).
	ErrForbidden = errors.New("kernel command forbidden")
	// ErrStaleEpoch means a receipt used a noncurrent fencing epoch (SPEC §8.3).
	ErrStaleEpoch = errors.New("stale lease epoch")
	// ErrHostL3LeaseHeld means the selection or active lease prevents this pull (SPEC §7.8).
	ErrHostL3LeaseHeld = errors.New("L3 selection or active lease prevents hosting")
	// ErrUnreadable means a node could not decode the answer of the server (SPEC §8.3).
	ErrUnreadable = errors.New("cannot read the answer of the server")
)

// Config holds the settings of L0. New fills in every processor left nil.
type Config struct {
	PolicyPackVer string
	// BuildVersion is L0's own running release version (SPEC requirement 1), e.g. "v0.2.0":
	// the default target version every node's heartbeat response advertises. Empty disables
	// advertising a target (a node's own Upgrade check then always skips).
	BuildVersion string
	// TargetVersion, when set, overrides BuildVersion as the version L0 advertises (SPEC
	// requirement 1): an operator setting (`teuet serve --target-version`) for holding the
	// fleet at, or rolling it forward to, a version other than the one L0 itself happens to
	// be running.
	TargetVersion string
	// ProposerCheckInterval bounds how often the sweep looks for proposer triggers: collecting
	// signals reads the recent evidence inside the sweep's write transaction. 0 checks every sweep.
	ProposerCheckInterval time.Duration
	// ScanInterval is the observer scan interval (teuet serve --interval); 0 disables repo-scan staleness.
	ScanInterval time.Duration
	// WriterLock is inherited by the local Git transaction so a restarted watcher
	// cannot take over while an earlier writer's Git child can still commit.
	WriterLock *os.File
	// Fleet processors.
	Broker   broker.Broker
	Dispatch dispatch.Scheduler
	Coord    coord.Waker
	Inbox    inbox.Router
	Notifier inbox.NotifyFunc
	// Self-review and evolution processors.
	Audit     audit.Engine
	Genome    genome.Manager
	Evolution evolution.Engine
	Metrics   metrics.Reporter
	// Team services.
	LocalOwner      domain.ID                   // owner of the local ledger home, including before team registration
	ReadLedgerSpace func() (LedgerSpace, error) // SQLite watcher only
	ReadDB          store.Store                 // optional read replica for views and metrics (SPEC §11.1); defaults to the ledger itself
	CAS             cas.Store                   // optional CAS store for artifact verification and redacted drill-down reads (SPEC §11.3)
	VerifyMessage   VerifyMessageFunc           // optional command verifier for human-relayed writes (SPEC §7.5); the CLI wires --verify-message, not the notifier
}

// VerifyMessageFunc reports whether sourceMsgID came from onBehalfOf before at
// and matches quote when non-empty (SPEC §7.5). The CLI wires a separate command.
type VerifyMessageFunc func(ctx context.Context, onBehalfOf domain.ID, sourceMsgID string, quote string, at time.Time) (bool, error)

// ProbeEvidence is a trusted verifier's acceptance-check result carried by a fenced receipt (SPEC §3.2, §4.7).
type ProbeEvidence struct {
	DeliverySHA256 domain.Hash
	CheckID        domain.ID
	EvidenceSHA256 domain.Hash
	Result         domain.VerificationResult
	// ReusedFrom is the evidence artifact hash of a prior probe run this result
	// reused instead of re-running the command, keyed by (tree, command) (SPEC §4,
	// requirement 2: verification that scales). Empty means the command ran.
	ReusedFrom domain.Hash `json:",omitempty"`
	// TestedCommit identifies the snapshot used for a repeated check.
	TestedCommit string `json:",omitempty"`

	ScopedBase       string                `json:",omitempty"`
	DurationMs       *int64                `json:"duration_ms,omitempty"`
	PackageDurations map[string]int64      `json:"package_durations,omitempty"`
	ScopedTimeout    *domain.ScopedTimeout `json:"scoped_timeout,omitempty"`
	BatchFailure     *BatchFailure         `json:"batch_failure,omitempty"`
}

// BatchFailure records a failed batch check's search on the branch's first-parent history.
type BatchFailure struct {
	Diagnostics []string     `json:"diagnostics,omitempty"`
	Tests       []string     `json:"tests,omitempty"` // package-qualified failures reproduced at the head
	Culprit     string       `json:"culprit,omitempty"`
	Reason      string       `json:"reason,omitempty"`
	Trials      []BatchTrial `json:"trials,omitempty"`
}

const (
	BatchNoGreen     = "there is no recorded green commit"
	BatchHistoryLost = "the last green commit is missing from the branch history"
	BatchAlreadyRed  = "the check also fails on the last green commit"
	BatchFlaky       = "the check passed on a retry"
	BatchKnown       = "known failure"
	BatchCannotRun   = "the check could not run"
	BatchUnconfirmed = "the retry or history search did not confirm the failure"
	BatchParentRed   = "the check also fails on the preceding commit"
)

// BatchTrial records a fresh invocation of the failed check, in execution order.
type BatchTrial struct {
	Commit   string                    `json:"commit"`
	Result   domain.VerificationResult `json:"result"`
	Evidence domain.Hash               `json:"evidence,omitempty"`
}

// ReviewDisposition records the final decision on the delivery pinned by a reviewer lease.
type ReviewDisposition struct {
	CommentAnswers []domain.CommentAnswer `json:",omitempty"`
	FindingAnswers []domain.CommentAnswer `json:",omitempty"` // holds or does_not_hold for each open finding
	Assessment     string                 `json:",omitempty"`
	Correction     string                 `json:",omitempty"`
	ArtifactSHA256 domain.Hash
	Decision       domain.Decision
	Reason         string                 `json:",omitempty"`
	Conclusion     string                 `json:",omitempty"`
	Findings       []domain.ReviewFinding `json:",omitempty"`
	// Repair is what the reviewer changed between the reviewed delivery and that of its receipt.
	Repair        []domain.FileStat `json:",omitempty"`
	StillOnTarget *bool             `json:"still_on_target,omitempty"`
}

// ScopedConflict reports the files Git could not merge during a moved-base scoped retry.
type ScopedConflict struct {
	DeliverySHA256 domain.Hash `json:"delivery_sha256"`
	BaseOID        string      `json:"base_oid"`
	Paths          []string    `json:"paths"`
}

// RunReceipt is a terminal run receipt with scan-accepted artifacts and execution metadata.
type RunReceipt struct {
	domain.TokenParts
	domain.StepUsage
	ProcessUsage       *domain.ProcessUsage                 `json:"process_usage,omitempty"`
	NamedResourceUsage map[string]domain.NamedResourceUsage `json:"named_resource_usage,omitempty"`
	Review             *ReviewDisposition                   `json:",omitempty"`
	RunID              domain.ID
	LeaseEpoch         int64
	Outcome            domain.RunOutcome
	Artifacts          []domain.Artifact
	DeliverySHA256     *domain.Hash
	RepoDeliveries     []domain.RepositoryDelivery `json:",omitempty"`
	// Commits names the patch and the message of each commit artifact the worker delivers.
	Commits []domain.DeliveryCommit `json:"commits,omitempty"`
	// UnchangedDelivery pins the delivery a clean worker kept, or whose patch it replayed
	// unchanged on a newer base. A worker that took the delivery off its branch reports success
	// with domain.NoCommitMessage and neither hash.
	UnchangedDelivery domain.Hash `json:",omitempty"`
	// BundleFiles lists the files of a bundle delivery; DeliverySHA256 is the hash of its manifest.
	BundleFiles []domain.BundleFile `json:"bundle_files,omitempty"`
	Probes      []ProbeEvidence

	ScopedConflict *ScopedConflict `json:"scoped_conflict,omitempty"`

	// PackagesBrokenOnBase is a verifier's sorted list of at most MaxPackagesBrokenOnBase
	// packages its scoped check skipped because they also fail on the base commit.
	PackagesBrokenOnBase []string `json:"packages_broken_on_base,omitempty"`
	// RepoPackagesBrokenOnBase is that list for each repository of an item with several, at most
	// MaxPackagesBrokenOnBase packages together.
	RepoPackagesBrokenOnBase map[domain.ID][]string `json:"repo_packages_broken_on_base,omitempty"`
	Approach                 string                 // worker's one-paragraph approach mapping the change to each numbered requirement (domain.AttemptApproachNotReported when absent)
	UsageScope               domain.UsageScope      `json:"usage_scope,omitempty"`
	Tokens                   *int64
	TokensBeforeFirstWrite   *int64 `json:"tokens_before_first_write,omitempty"`
	ContextTokens            *int64 `json:"context_tokens,omitempty"` // what the session holds at its end (SPEC §8.7)
	Cost                     *float64
	CostBasis                *domain.Basis
	SessionID                string
	WorktreePath             string
	ChangedPaths             []string
	FileStats                []domain.FileStat         `json:"file_stats,omitempty"`
	PatchIdentity            domain.Hash               `json:"patch_identity,omitempty"`
	RepoPatchIdentities      map[domain.ID]domain.Hash `json:"repo_patch_identities,omitempty"`
	// DeliveryBases names the commit each delivered repository was written on (SPEC §4.11).
	DeliveryBases map[domain.ID]string `json:"delivery_bases,omitempty"`
	PatchWithheld string               `json:"patch_withheld,omitempty"`
	ErrorClass    string
	ErrorMessage  string
	Shortcuts     map[domain.Shortcut]string `json:",omitempty"` // Run.Shortcuts
	RetryAt       *time.Time
	// InstructionSurfaceDigest is the adapter's own report (plugin.Handshake) of the digest
	// of the node owner's user-level instructions, memory, skills, hooks, and MCP config it
	// would load outside the project (dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). Empty means the
	// adapter reported none.
	InstructionSurfaceDigest string
}

// VerdictRequest anchors a judgment to a known artifact in the current intent. It may
// answer an open Ask or resolve a steer conflict if authorized (SPEC §2.4, §7.1, §13.1).
type VerdictRequest struct {
	DossierID          domain.ID
	IntentRev          domain.Revision
	ArtifactSHA256     domain.Hash
	Decision           domain.Decision
	Severity           *domain.Severity
	Reason             string
	ProductionScenario string
	Provenance         domain.VerdictProvenance
	OnBehalfOf         *domain.ID
	SourceMsgID        string
	Quote              string
	GrantRef           string
	IdempotencyKey     string
	AskID              *domain.ID
}

// AskRequest opens or aggregates a question with a kernel-defaulted deadline (SPEC §2.5, §7.4).
type AskRequest struct {
	Kind           domain.AskKind
	Addressee      domain.ID
	DossierIDs     []domain.ID
	RootCauseKey   string
	Question       string
	Options        []string // alternatives the agent proposes, for an escalation
	UniquelyHuman  string
	Deadline       *time.Time
	TimeoutDefault domain.AskTimeout
	Tier           domain.InboxTier
	Work           *domain.WorkRequest `json:"work,omitempty"`
	ActionToken    string              `json:"action_token,omitempty"`
}

// AskAnswer selects an option, optionally anchored to a verdict (SPEC §2.5, §9.2).
type AskAnswer struct {
	AskID     domain.ID
	ToOwner   bool `json:"to_owner,omitempty"`
	Option    string
	VerdictID *domain.ID
	// Reason is required from an L3 that answers on a grant (SPEC §4.5); a person may omit it.
	Reason      string
	ActionToken string
	KRID        domain.ID      `json:"kr_id,omitempty"`
	Goal        string         `json:"goal,omitempty"`
	Checks      []domain.Check `json:"checks,omitempty"`
}

// AlertAnswerRequest answers a token-waste alert on behalf of its addressee.
type AlertAnswerRequest struct {
	AlertID     domain.ID `json:"alert_id"`
	Option      string    `json:"option"`
	Reason      string    `json:"reason"`
	ChangeItem  domain.ID `json:"change_item,omitempty"`
	ActionToken string    `json:"action_token,omitempty"`
}

// DefectReport records evidence against a confirmed dossier (SPEC §13.1).
type DefectReport struct {
	DossierID      domain.ID
	EvidenceSHA256 *domain.Hash
	RepairedBy     *domain.ID // the item that repairs the defect; its closing ends the holds (SPEC §9.10)
}

// ReopenRequest returns a confirmed item to running on a new intent revision (SPEC §3.2).
type ReopenRequest struct {
	DossierID   domain.ID `json:"dossier_id"`
	Reason      string    `json:"reason"`
	Evidence    []string  `json:"evidence"`
	ActionToken string    `json:"action_token,omitempty"`
}

// CloseAsRightRequest closes a reopened item again as it was when evidence proves the prior
// result was right (SPEC §3.2).
type CloseAsRightRequest struct {
	DossierID   domain.ID `json:"dossier_id"`
	Reason      string    `json:"reason"`
	Evidence    []string  `json:"evidence"`
	ActionToken string    `json:"action_token,omitempty"`
}

// SetRollingCapRequest configures the human-only rolling spend cap and cold-start run/dossier caps (SPEC §6.10, §10.1).
type SetRollingCapRequest struct {
	Scope             string
	DailyCapUSD       float64
	DefaultRunCap     *float64
	DefaultDossierCap *float64
}

// RegisterNodeRequest registers a pull-only node with a SHA-256 hash of its authentication token (SPEC §9.2–§9.3).
type RegisterNodeRequest struct {
	ID           domain.ID
	Owner        domain.ID
	TokenHash    domain.Hash
	AcceptFrom   []domain.ID
	Repos        []domain.ID
	Runtimes     []string
	Capabilities []string
	QuotaSharing domain.QuotaSharing
}

// ServeTeamRequest turns running items of teammates on a node on or off.
type ServeTeamRequest struct {
	NodeID domain.ID `json:"node_id"`
	On     bool      `json:"on"`
}

// SyncNodeDeclarationRequest is a running node's report, under its node token, of the runtimes and
// repositories in its configuration (SPEC §9.3). Repos is empty, never nil, when it serves none.
type SyncNodeDeclarationRequest struct {
	NodeID   domain.ID
	Runtimes []string
	Repos    []domain.ID
}

// ReportProbeRequest records one live credential pool probe outcome without any secret material (SPEC §8.1, §9.1).
type ReportProbeRequest struct {
	PoolID            domain.ID
	NodeID            domain.ID
	Runtime           string
	Vendor            string
	Models            []string
	ModelCapabilities []domain.ModelCapability
	AllowedRepos      []domain.ID
	OK                bool
	ErrorClass        string
	RetryAt           *time.Time
	RemainingUnits    *int
	CapacityUnits     *int
	RemainingPercent  *float64
	QuotaUnavailable  string
	domain.QuotaWindow
	// InstructionSurfaceDigest is the probed adapter's own reported digest of the node
	// owner's user-level instruction surface, carried onto the pool snapshot next to its
	// other reported facts (dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). Empty means the
	// adapter reported none.
	InstructionSurfaceDigest string
	EffortInModel            bool
}

// ReportLoginChallengeRequest hands L0 a device-login challenge a node's adapter returned after
// its own non-interactive login attempt could not complete without a human (SPEC §8.1, §9.1).
// DeviceURL is ephemeral: L0 forwards it to the notifier once and never persists it. The
// notice carries only a hash of it and ExpiresAt, never the URL (K5).
type ReportLoginChallengeRequest struct {
	PoolID    domain.ID
	NodeID    domain.ID
	DeviceURL string
	ExpiresAt time.Time
}

// PullLeaseRequest asks L0 to grant one eligible queued run to an authenticated node (SPEC §4.1, §8.3, §9.3).
type PullLeaseRequest struct {
	// Omit on ordinary pulls. Older servers reject unknown request fields.
	Target     *dispatch.AcceptanceTarget `json:",omitempty"`
	NodeID     domain.ID
	Capacity   *domain.NodeCapacity `json:"capacity,omitempty"`
	Instance   string               `json:",omitempty"`
	WantMemory bool                 `json:"want_memory,omitempty"`
	ScopedTips map[domain.ID]string `json:"scoped_tips,omitempty"`
}

// ScopedWatch asks the node to inspect a waiting scoped check's publication branch.
type ScopedWatch struct {
	ProbeID   domain.ID
	RepoID    domain.ID
	Ref       string
	PublishTo string
	Base      string
	Tried     string
	Floor     string // Latest recorded landing for a local branch.
}

// PullLeaseResult carries the leased run, deterministic default brief, and claimed paths (SPEC §4.1, §4.9, §8.3).
type PullLeaseResult struct {
	Memory map[domain.ID]map[domain.RunRole]uint64 `json:"memory"`

	ScopedWatches []ScopedWatch `json:"scoped_watches,omitempty"`

	Leased       bool
	Run          *domain.Run
	LeaseNonce   string `json:",omitempty"`
	Brief        string
	SpaceContext string `json:",omitempty"`
	Title        string `json:",omitempty"`
	PathClaims   []domain.PathClaim
	// RepoIDs and BaseRefs are optional (omitted by older watchers): see dispatch.PullResult.
	RepoIDs       []domain.ID          `json:",omitempty"`
	BaseRefs      map[domain.ID]string `json:",omitempty"`
	SharedTargets map[domain.ID]string `json:",omitempty"`
	RepoDirs      map[domain.ID]string `json:",omitempty"`
	Place         string               `json:",omitempty"`
	// DeliverySHA256s maps each repository to the commit artifact hash the current
	// delivery pins there (reviewer leases only, SPEC §4.3): the node resolves this hash's
	// git OID from CAS and checks the reviewer's worktree out at it, never at BaseRefs
	// alone, so a reviewer always sees the exact tree the verifier will test, not the
	// dossier's base ref (dossier id-BLHZTHEIH3VLZMVIAUEE6OS37D).
	DeliverySHA256s         map[domain.ID]domain.Hash `json:",omitempty"`
	DeliveryPatchIdentities map[domain.ID]domain.Hash `json:",omitempty"`
	// DeliveryBases and LandedRepoIDs: see dispatch.PullResult.
	DeliveryBases map[domain.ID]string `json:",omitempty"`
	LandedRepoIDs []domain.ID          `json:",omitempty"`
	// ReviewedSHA256s is what the review before this one judged: see dispatch.PullResult.
	ReviewedSHA256s map[domain.ID]domain.Hash `json:",omitempty"`
	// ConflictReview reports that this review judges only the changes since an approved patch.
	ConflictReview bool `json:",omitempty"`
	// MayRepair lets the reviewer repair a small problem itself.
	MayRepair bool `json:",omitempty"`
	// ReviewArtifact pins the dossier delivery, including the manifest for multiple repositories.
	ReviewArtifact domain.Hash `json:",omitempty"`
	// DeliveryFiles is the bundle of the files that go with the commits of the current delivery.
	DeliveryFiles  domain.Hash               `json:",omitempty"`
	EarlierCommits map[domain.ID]domain.Hash `json:",omitempty"`
	// CommitBundles lists CAS bundle artifacts carrying git objects for stopped-worker commits.
	CommitBundles []domain.Hash `json:",omitempty"`
	// ChangedPaths is the current delivery's recorded changed-path list (reviewer leases
	// only): the brief lists it as the reviewer's required citation evidence, and the node
	// rejects a review receipt that cites none of it.
	ChangedPaths []string `json:",omitempty"`
	// WallCap is the dossier wall-time cap when set; the node bounds one run by it.
	WallCap *time.Duration `json:",omitempty"`
	// NamedModel reports that the item explicitly named the run's model (runtime/model).
	NamedModel bool `json:",omitempty"`
	// Reference is the block about upstream items and decisions; the node adds it once to the prompt.
	Reference dispatch.Reference `json:",omitzero"`
	// DesignRun is true when a worker lease asks for a design-only run before code.
	DesignRun bool `json:",omitempty"`
	// DesignReview is true when a reviewer lease reviews a design artifact rather than code.
	DesignReview bool `json:",omitempty"`
	// Transfer carries predecessor metadata and worktree history for a reused worker directory.
	Transfer dispatch.Transfer `json:",omitzero"`
}

// HostL3Request compares Epoch with the observed selection for an acquisition
// or with the granted epoch for a renewal or release.
type HostL3Request struct {
	Acquire   bool
	Release   bool `json:",omitempty"`
	NodeID    domain.ID
	MemberID  domain.ID
	Runtime   string
	Instance  string
	Epoch     int64
	ProofHash domain.Hash
}

// L3SwitchRequest targets only the authenticated human's own selection. A hosted one without a
// runtime takes that of the host.
type L3SwitchRequest struct {
	ExpectedEpoch *int64      `json:"expected_epoch"`
	Mode          string      `json:"mode"`
	Runtime       string      `json:"runtime,omitempty"`
	ProofHash     domain.Hash `json:"proof_hash,omitempty"`
}

// L3JournalRequest is `teuet l3 journal set`'s argument (SPEC §7.8, requirement
// 1): the acting L3's own journal content for its own successor session (status vs goals,
// ordered todos, decisions/owner directions, lessons — the author's own structure, stored
// as-is) and whether it is ready to rotate onto. Owner is the member it is filed under; empty
// means the actor's own member.
type L3JournalRequest struct {
	Owner           domain.ID
	Content         string
	Ready           bool
	ExpectedVersion *int `json:"expected_version"` // Required. Zero means no journal has been set.
}

// HeartbeatRequest renews node liveness and active lease expiries on the kernel clock without audit rows (SPEC §8.3).
type HeartbeatRequest struct {
	Roots  any `json:"roots,omitempty"`
	NodeID domain.ID
	Build  string // build or version of the node software; a change releases node-environment holds
	Leases []domain.LeaseHeartbeat
	// NodeNow is the node's own clock at send time, used only to normalize each lease's
	// LastEventAt to the kernel clock offset (SPEC §8.3, §5.1 run_silent); it is never
	// stored or compared against the kernel clock for anything else. Zero skips normalization.
	NodeNow time.Time
	// Runtimes, when non-nil, is the node's live qualified runtime set (what it can
	// actually execute right now), independent of its declared Runtimes, which a
	// restart or reconfiguration can leave stale. L0 marks this node's pools whose
	// runtime is absent from the set unavailable (SPEC §4.3, §8.3, §9.3).
	Runtimes []string
	// PoolIDs is the complete configured pool set when non-nil. An empty list retires all pools.
	PoolIDs []domain.ID `json:"pool_ids"`
	// Instance is a random id the node generated once for this `node run` process (SPEC
	// §8.3, §9.3): it tells L0 one restarted instance from the next so a rolling restart
	// (drain -> exit -> new instance) is not mistaken for two nodes racing the same ID
	// (node_duplicate, §5.1).
	Instance string
	// Draining reports whether this node has stopped claiming new leases (nodeagent
	// Draining()). A drained node's final heartbeat sets this true, which is how L0 tells
	// an orderly shutdown's node.lost from a crash's, and a normal upgrade overlap from a
	// live duplicate (SPEC §5.1 node_lost, node_duplicate, §8.3, §9.3).
	Draining bool
	// HostRuntime identifies a hosted service even while it has no grant to report.
	// An explicitly empty name cannot act as a runtime-independent registration.
	HostRuntime *string `json:",omitempty"`
	// Hosting requests registration before the first pull.
	Hosting bool
	// HostedL3 is a node's per-heartbeat liveness fact for the member's L3 session it is
	// currently hosting (SPEC §7.8, requirement 2-3): nil when this node is
	// not hosting anyone right now. The restart counter, backoff deadline, and the P0 after
	// repeated failures live only on the lease/heartbeat records this updates (no new
	// top-level entity).
	HostedL3 *domain.HostedL3Report
	// Upgrade carries this node's self-upgrade facts for this heartbeat (SPEC requirement
	// 1-4): its own running version and policy, and, at most, that an upgrade is available
	// under a notify policy or that an auto-upgrade attempt just rolled back. Nil on a node
	// too old to report it.
	Upgrade *domain.NodeUpgradeReport
	// ConfigError reports why a live node.json reload was rejected, a lease could not be read
	// or the working copies have no place, so the node owner sees it; empty once none holds.
	ConfigError string               `json:"config_error,omitempty"`
	Capacity    *domain.NodeCapacity `json:"capacity,omitempty"`
	WantMemory  bool                 `json:"want_memory,omitempty"`
}

// HeartbeatResult includes the node owner's selection epoch on host registration.
type HeartbeatResult struct {
	L3Epoch       int64
	TargetVersion string
	Instance      string `json:"instance,omitempty"`
	// External lists the open external changes this node has to ask about (SPEC §12.4).
	External []ExternalChange `json:"external,omitempty"`

	Memory map[domain.ID]map[domain.RunRole]uint64 `json:"memory"`
}

// LiveMessagesRequest is a node's pull for its active leases' pending `teuet say` notes,
// paired with the IDs it delivered since its last call (SPEC §2.7).
// Sent on the node's own heartbeat cadence, alongside Heartbeat (§8.3).
type LiveMessagesRequest struct {
	NodeID domain.ID
	RunIDs []domain.ID
	Ack    []domain.ID
	Start  *WorkerStart `json:",omitempty"`
}

// WorkerStart identifies the adapter about to take the worker's first prompt.
type WorkerStart struct {
	RunID      domain.ID
	LeaseEpoch int64
	CanInject  bool
}

// LiveMessagesResult carries undelivered live steer notes in send order by run ID,
// and the requested IDs of runs that have ended on this node.
type LiveMessagesResult struct {
	Brief       string `json:",omitempty"`
	Messages    map[domain.ID][]domain.Steer
	EndedRunIDs []domain.ID `json:"ended_run_ids,omitempty"`
}

// CheckSideEffectRequest validates lease ownership and final irreversible-action constraints before publish (SPEC §4.10, §9.7).
type CheckSideEffectRequest struct {
	OpID       domain.Hash
	DossierID  domain.ID
	RunID      domain.ID
	LeaseEpoch int64
	LeaseNonce string
	IntentRev  domain.Revision
	Action     domain.SideEffectAction
	Target     string
	// Uncertainties are the classes the worker is still unsure about; the kernel records them
	// and the autonomy policy holds on any the envelope does not accept.
	Uncertainties []domain.UncertaintyClass `json:",omitempty"`
	Publish       *MergeRefUpdate           `json:",omitempty"`
}

// MergeRefUpdate names the candidate commit at the final publication fence.
type MergeRefUpdate struct {
	RepoID domain.ID
	Root   string
	NewOID string

	NotAppliedOID string `json:",omitempty"` // preceding candidate rejected by the ref update
	CheckedOID    string `json:",omitempty"` // candidate that passed the item's before-landing checks

	PublishTo string `json:",omitempty"`
}

// CheckSideEffectResult reports whether L0 authorized the side effect and the persisted record (SPEC §4.10).
type CheckSideEffectResult struct {
	Answers    *[]domain.CommentAnswer `json:",omitempty"`
	Allowed    bool
	SideEffect domain.SideEffect
	Reason     string
}

// RecordSideEffectRequest records committed or outcome_unknown status for a checked side effect (SPEC §4.10, §8.6).
type RecordSideEffectRequest struct {
	CompareEarlier bool                         `json:",omitempty"` // the earlier publication may have ended before the attempted update
	ExternalRef    string                       `json:",omitempty"` // reference in the direct publish reply
	Comments       *[]domain.PublicationComment `json:"comments,omitempty"`
	OpID           domain.Hash
	RunID          domain.ID
	LeaseEpoch     int64
	LeaseNonce     string
	State          domain.SideEffectState
	ResultRef      string
	Reason         string
	// GoLandingBase is the common ancestor of a replayed Go delivery and the published head.
	GoLandingBase string `json:",omitempty"`
	// Landing is what the node counted on the branch at a published landing.
	Landing *domain.LandingCount `json:",omitempty"`
	// ConflictPaths are the files Git reported as conflicting, untrusted text from the repository.
	ConflictPaths []string `json:",omitempty"`
}

// ResolveSideEffectRequest resolves an outcome_unknown side effect after querying external state by OpID (SPEC §4.10, §8.6).
// A node uses it to report an external change, naming the run it asked for (RunID).
type ResolveSideEffectRequest struct {
	FailedChecks []domain.PublicationCheckFailure `json:"failed_checks,omitempty"`
	Comments     *[]domain.PublicationComment     `json:"comments,omitempty"`
	OpID         domain.Hash
	RunID        domain.ID `json:",omitempty"`
	State        domain.SideEffectState
	ResultRef    string
	Reason       string
	// ObservedArtifact is the commit or the bundle an external change holds instead of the delivery
	// (SPEC §12.4). DeliveryFiles is the bundle that goes with its commits. For a bundle ObservedFiles are its stored files and BundleFiles is its list. For
	// an item over several repositories it is the new manifest, ObservedFiles is the commit and
	// RepoDeliveries are the entries.
	ObservedArtifact *domain.Artifact            `json:"observed_artifact,omitempty"`
	ObservedFiles    []domain.Artifact           `json:"observed_files,omitempty"`
	BundleFiles      []domain.BundleFile         `json:"bundle_files,omitempty"`
	RepoDeliveries   []domain.RepositoryDelivery `json:"repo_deliveries,omitempty"`
}

// ApplyCoordinatorDecisionRequest submits one L2 decision from a leased coordinator run (SPEC §4.2, §4.5).
type ApplyCoordinatorDecisionRequest struct {
	RunID      domain.ID
	LeaseEpoch int64
	Decision   domain.CoordinatorDecision
}

// ApplyCoordinatorDecisionResult reports the CAS outcome of applying an L2 decision (SPEC §4.2, §4.5).
type ApplyCoordinatorDecisionResult struct {
	Applied       bool
	StaleBaseRev  bool
	CurrentRev    domain.Revision
	EscalatedToL3 bool
	Refused       string // why L0 gave the item to the supervisor instead of doing what L2 decided
	Attempt       *domain.Attempt
}

// DeadmanAlertRequest records that a watcher on another machine missed the daily digest (SPEC §8.2).
type DeadmanAlertRequest struct {
	PeriodKey string
	Addressee domain.ID
	Message   string
}

// SubmitAuditFindingsRequest submits structured findings from a leased cross-vendor auditor run (SPEC §5.2–§5.4).
type SubmitAuditFindingsRequest struct {
	RunID      domain.ID
	LeaseEpoch int64
	Findings   []audit.FindingDraft
}

// DecideFindingRequest transitions a finding through acknowledged, acted, or dismissed (SPEC §5.3).
// When Action is FindingActed and ScheduleRework is true, L0 schedules rework carrying provenance=audit (SPEC §5.4).
type DecideFindingRequest struct {
	FindingID      domain.ID
	Action         domain.FindingState
	SourceMsgID    string
	Quote          string
	Reason         string
	ScheduleRework bool
	ActionToken    string
}

// ReviewBlindSampleRequest records human or cross-vendor review of a weekly blind sample (SPEC §5.6).
// Blind-sample reviews are excluded from active-correction counts (SPEC §13.1).
type ReviewBlindSampleRequest struct {
	SampleID       domain.ID
	Result         domain.BlindSampleState
	MissedCategory *domain.AuditCategory
	Notes          string
	EvidenceRefs   []string
	StillOnTarget  bool
}

// AddEvalCaseRequest adds one human-curated ground-truth example to the forbidden-zone evaluation set (SPEC §5.7, §6.4, §6.10).
type AddEvalCaseRequest struct {
	DossierID       domain.ID
	Source          domain.EvalCaseSource
	Category        domain.EvalCaseCategory
	ExpectedFinding bool
	EvidenceRefs    []string
	Description     string
	PatternTags     []string
	RecordedAt      time.Time
}

// SubmitProposalRequest submits a candidate evolution proposal from a leased proposer run or a human (SPEC §6.3, §6.9–§6.10).
type SubmitProposalRequest struct {
	RunID      *domain.ID
	LeaseEpoch int64
	Draft      evolution.ProposalDraft
}

// RecordShadowResultRequest submits paired baseline-vs-shadow proximal metrics from a leased shadow run (SPEC §6.4).
type RecordShadowResultRequest struct {
	RunID      domain.ID
	LeaseEpoch int64
	Result     evolution.ShadowObservationDraft
}

// ApproveProposalRequest approves and promotes a gated policy_pack proposal (SPEC §6.7–§6.8).
type ApproveProposalRequest = evolution.ApproveRequest

// RejectProposalRequest rejects a proposal (SPEC §6.3, §6.7).
type RejectProposalRequest struct {
	ProposalID domain.ID
	Reason     string
}

type AddRuleRequest struct {
	domain.MessageRelay
	Text          string         `json:"text"`
	Role          domain.RunRole `json:"role"` // readers, comma-separated when several
	Why           string         `json:"why,omitempty"`
	Stricter      bool           `json:"stricter,omitempty"` // the supervisor states that no review gets looser
	ForAll        bool           `json:"for_all,omitempty"`
	ReplaceRuleID *domain.ID     `json:"replace_rule_id,omitempty"`
	TargetFields  []string       `json:"target_fields,omitempty"`
}

// RepeatRuleRequest records that a person said an existing rule again. DossierID names the item it
// was said about; without one it concerns the supervisor itself.
type RepeatRuleRequest struct {
	domain.MessageRelay
	RuleID    domain.ID  `json:"rule_id"`
	DossierID *domain.ID `json:"dossier_id,omitempty"`
}

// RollbackGenomeRequest performs a human one-click rollback on router_state or policy_pack (SPEC §6.8).
type RollbackGenomeRequest = genome.RollbackRequest

// IssueTokenRequest persists a hashed principal token for a human, L3, run, or node principal (SPEC §9.2, K5).
type IssueTokenRequest struct {
	Principal domain.Principal  `json:"principal"`
	Owner     domain.ID         `json:"owner"`
	TokenHash domain.Hash       `json:"token_hash"`
	Scope     domain.TokenScope `json:"scope"`
	Label     string            `json:"label,omitempty"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
}

// UpsertMemberRequest creates or updates a teammate's timezone, deputy, and personal notification/authorization preferences (SPEC §6.1, §7.6–§7.7).
type UpsertMemberRequest struct {
	MemberID           domain.ID       `json:"member_id"`
	Timezone           string          `json:"timezone"`
	DeputyID           *domain.ID      `json:"deputy_id,omitempty"`
	NotificationPrefs  json.RawMessage `json:"notification_prefs,omitempty"`
	AuthorizationPrefs json.RawMessage `json:"authorization_prefs,omitempty"`
}

// CreateGrantRequest creates a human-authored pre-authorization grant for a member's supervisor (SPEC §2.4, §9.7).
type CreateGrantRequest struct {
	GranteeID domain.ID   `json:"grantee_id"`
	Scope     string      `json:"scope"`
	Repos     []domain.ID `json:"repos,omitempty"`
	ExpiresAt *time.Time  `json:"expires_at,omitempty"`
}

// DenyVerdictRequest lets a human deny a human-relayed or l3-delegated verdict within 7 days (SPEC §7.5).
type DenyVerdictRequest struct {
	VerdictID domain.ID `json:"verdict_id"`
	Reason    string    `json:"reason,omitempty"`
}

// JoinRequest performs one-command team onboarding: member profile, client-hashed tokens,
// and optional pull-only node registration (SPEC §7.7, §9.2–§9.3, K5).
type JoinRequest struct {
	MemberID       domain.ID            `json:"member_id"`
	Timezone       string               `json:"timezone,omitempty"`
	DeputyID       *domain.ID           `json:"deputy_id,omitempty"`
	HumanTokenHash domain.Hash          `json:"human_token_hash"`
	L3TokenHash    *domain.Hash         `json:"l3_token_hash,omitempty"`
	Node           *RegisterNodeRequest `json:"node,omitempty"`
}

// JoinResult returns the registered member, tokens, optional node, and inherited team genome versions (SPEC §7.7).
type JoinResult struct {
	Member       domain.TeamMember      `json:"member"`
	HumanToken   domain.PrincipalToken  `json:"human_token"`
	L3Token      *domain.PrincipalToken `json:"l3_token,omitempty"`
	Node         *domain.Node           `json:"node,omitempty"`
	ActiveRouter *domain.GenomeVersion  `json:"active_router,omitempty"`
	ActivePolicy *domain.GenomeVersion  `json:"active_policy,omitempty"`
	Warnings     []string               `json:"warnings,omitempty"`
}

// TeamFilter scopes TeamView reads (SPEC §14.1). Empty fields select the full team ledger.
// Cursors pages each history list (Steers, Decisions, RelayedVerdicts) independently, keyed by
// list name (see the TeamPage* cursor constants): an absent or empty entry starts at that list's
// most recent row; a client echoes back the TeamPage.NextCursor it got for that list to fetch
// the next page ("Show more").
type TeamFilter struct {
	All       bool              `json:"all,omitempty"`
	MemberID  *domain.ID        `json:"member_id,omitempty"`
	DossierID *domain.ID        `json:"dossier_id,omitempty"`
	Window    domain.TimeRange  `json:"window"`
	Cursors   map[string]string `json:"cursors,omitempty"`
}

// TeamView history list names, the keys TeamFilter.Cursors and the GET /api/v1/views/team
// cursor query parameters use (SPEC §14.1).
const (
	TeamPageSteers    = "steers"
	TeamPageDecisions = "decisions"
	TeamPageRelayed   = "relayed_verdicts"
)

// teamPageSize is the fixed page length every TeamView history list caps to (SPEC §14.1).
const teamPageSize = 50

// Commands is the sole mutation entry point. Principals come from trusted in-process
// authentication rather than command data. Ingest and Sweep are internal L0 calls (SPEC §1.3 K1, §9.2).
type Commands interface {
	CreateObjective(ctx context.Context, actor domain.Principal, title string, priority int, fields ...domain.GoalFields) (domain.Objective, error)
	SetObjectivePriority(ctx context.Context, actor domain.Principal, objectiveID domain.ID, priority int, relay ...domain.MessageRelay) error
	CreateKeyResult(ctx context.Context, actor domain.Principal, objectiveID domain.ID, title string, fields ...domain.GoalFields) (domain.KeyResult, error)
	EditObjective(ctx context.Context, actor domain.Principal, objectiveID domain.ID, title string, fields ...domain.GoalFields) error
	SetObjectiveClosed(ctx context.Context, actor domain.Principal, objectiveID domain.ID, closed bool, relay ...domain.MessageRelay) error
	EditKeyResult(ctx context.Context, actor domain.Principal, keyResultID domain.ID, title string, fields ...domain.GoalFields) error
	SetKeyResultClosed(ctx context.Context, actor domain.Principal, keyResultID domain.ID, closed bool, reason string, relay ...domain.MessageRelay) error
	MoveKeyResult(ctx context.Context, actor domain.Principal, keyResultID, objectiveID domain.ID, relay ...domain.MessageRelay) error
	RevertRelayedGoal(ctx context.Context, actor domain.Principal, id domain.ID) error
	MoveDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID, baseRev domain.Revision, keyResultID domain.ID) (domain.Dossier, error)
	FoldDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID, baseRev domain.Revision, parentID domain.ID) (domain.Dossier, error)
	TransferDossier(ctx context.Context, actor domain.Principal, dossierID, to domain.ID, reason string) (domain.Dossier, error)
	RenumberObjectives(ctx context.Context, actor domain.Principal) error
	// OKRPrune lists (apply false) or removes (apply true) closed Objectives and Key Results no
	// dossier has ever referenced; human or L3 principal only (SPEC §2.6).
	OKRPrune(ctx context.Context, actor domain.Principal, apply bool) (domain.OKRPruneReport, error)
	CreateDossier(context.Context, domain.Principal, domain.DossierDraft) (domain.Dossier, error)
	JoinTrial(context.Context, domain.Principal, JoinTrialRequest) (domain.ID, error)
	SetDependencies(ctx context.Context, actor domain.Principal, dossierID domain.ID, baseRev domain.Revision, order domain.Order) (domain.OrderResult, error)
	SetFirst(ctx context.Context, actor domain.Principal, dossierID domain.ID, set domain.Setting) (domain.Dossier, error)
	AwaitDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID) (domain.Dossier, error)
	RecordItemRead(ctx context.Context, actor domain.Principal, dossierID domain.ID) error
	SetRunLimit(ctx context.Context, actor domain.Principal, scope domain.ID, most *int, set domain.Setting) error
	SwitchL2(ctx context.Context, actor domain.Principal, scope domain.ID, on bool, set domain.Setting) error
	RetitleDossier(ctx context.Context, actor domain.Principal, dossierID domain.ID, title string, fields ...domain.GoalFields) (domain.Dossier, error)
	RecordReceipt(context.Context, domain.Principal, RunReceipt) (domain.Run, error)
	RecordArtifactScanBlocked(context.Context, domain.Hash) error
	RecordVerdict(context.Context, domain.Principal, VerdictRequest) (domain.Verdict, error)
	OpenAsk(context.Context, domain.Principal, AskRequest) (domain.Ask, error)
	AnswerAsk(context.Context, domain.Principal, AskAnswer) (domain.Ask, error)
	AnswerAlert(context.Context, domain.Principal, AlertAnswerRequest) (domain.Alert, error)
	WithdrawAsk(ctx context.Context, actor domain.Principal, askID domain.ID) (domain.Ask, error)
	ApplySteer(context.Context, domain.Principal, steer.Request) (steer.Result, error)
	ActionResult(ctx context.Context, actor domain.Principal, token string) (ActionResult, error)
	RegisterRepository(ctx context.Context, actor domain.Principal, canonicalRoot string) (domain.Repository, error)
	RegisterRepositoryWithOptions(ctx context.Context, actor domain.Principal, req work.RegisterRequest) (domain.Repository, error)
	BindRef(context.Context, domain.Principal, work.BindRequest) (domain.Repository, error)
	Ingest(context.Context, observer.Scan) error
	ReportDefect(context.Context, domain.Principal, DefectReport) error
	ReopenDossier(context.Context, domain.Principal, ReopenRequest) (domain.Dossier, error)
	CloseAsRight(context.Context, domain.Principal, CloseAsRightRequest) (domain.Dossier, error)
	StartLeases(context.Context) error
	Sweep(context.Context) error

	// Fleet execution commands (SPEC §4, §7.4, §8, §9.1–§9.7, §10.1–§10.3).
	SetRollingCap(context.Context, domain.Principal, SetRollingCapRequest) (domain.BudgetPolicy, error)
	RegisterNode(context.Context, domain.Principal, RegisterNodeRequest) (domain.Node, error)
	RetireNode(context.Context, domain.Principal, RetireNodeRequest) error
	ServeTeam(context.Context, domain.Principal, ServeTeamRequest) (domain.Node, error)
	SyncNodeDeclaration(context.Context, domain.Principal, SyncNodeDeclarationRequest) (domain.Node, error)
	ReportProbe(context.Context, domain.Principal, ReportProbeRequest) (domain.PoolSnapshot, error)
	ReportLoginChallenge(context.Context, domain.Principal, ReportLoginChallengeRequest) (domain.Alert, error)
	PullLease(context.Context, domain.Principal, PullLeaseRequest) (PullLeaseResult, error)
	// RequestHostL3 grants or refuses the epoch-fenced hosted-L3 lease a node needs before
	// starting `teuet node run --host-l3` for a member (SPEC §7.8, requirement 2).
	RequestHostL3(context.Context, domain.Principal, HostL3Request) (domain.HostedL3Lease, error)
	SwitchL3(context.Context, domain.Principal, L3SwitchRequest) (domain.HostedL3Lease, error)
	RenewL3(context.Context, domain.Principal) (domain.HostedL3Lease, error)
	// L3JournalSet stores the next version of a member's journal artifact (SPEC §7.8,
	// requirement 1): K1 (L0 is the sole writer) and K3 (one transaction with its audit and
	// outbox row).
	L3JournalSet(context.Context, domain.Principal, L3JournalRequest) (domain.L3Journal, error)
	// SayToSupervisor records words to a member's supervisor, or closes them with where they went.
	SayToSupervisor(context.Context, domain.Principal, SayToSupervisorRequest) (domain.WaitNotice, error)
	// ReportBranchChecks records the result of an outside CI for a commit of a landed branch.
	ReportBranchChecks(context.Context, domain.Principal, BranchChecksRequest) (BranchChecksResult, error)
	// KnownMutate appends a new version of the space's "what holds now" page in l3_journals.
	KnownMutate(context.Context, domain.Principal, KnownMutationRequest) (domain.KnownPage, error)
	Heartbeat(context.Context, domain.Principal, HeartbeatRequest) (HeartbeatResult, error)
	// LiveMessages hands a node its active leases' pending `teuet say` notes and
	// records delivery for the ones it acknowledges (SPEC §2.7).
	LiveMessages(context.Context, domain.Principal, LiveMessagesRequest) (LiveMessagesResult, error)
	CheckSideEffect(context.Context, domain.Principal, CheckSideEffectRequest) (CheckSideEffectResult, error)
	RecordSideEffect(context.Context, domain.Principal, RecordSideEffectRequest) (domain.SideEffect, error)
	ResolveSideEffect(context.Context, domain.Principal, ResolveSideEffectRequest) (domain.SideEffect, error)
	ApplyCoordinatorDecision(context.Context, domain.Principal, ApplyCoordinatorDecisionRequest) (ApplyCoordinatorDecisionResult, error)
	RecordDeadmanAlert(context.Context, domain.Principal, DeadmanAlertRequest) (domain.Alert, error)

	// Self-review and evolution commands (SPEC §5, §6).
	SubmitAuditFindings(context.Context, domain.Principal, SubmitAuditFindingsRequest) ([]domain.AuditFinding, error)
	DecideFinding(context.Context, domain.Principal, DecideFindingRequest) (domain.AuditFinding, error)
	ReviewBlindSample(context.Context, domain.Principal, ReviewBlindSampleRequest) (domain.BlindSample, error)
	AddEvalCase(context.Context, domain.Principal, AddEvalCaseRequest) (domain.EvalCase, error)
	SubmitProposal(context.Context, domain.Principal, SubmitProposalRequest) (domain.Proposal, error)
	RunProposalReplay(ctx context.Context, actor domain.Principal, proposalID domain.ID) (domain.Proposal, error)
	RecordShadowResult(context.Context, domain.Principal, RecordShadowResultRequest) (domain.ShadowObservation, error)
	ApproveProposal(context.Context, domain.Principal, ApproveProposalRequest) (domain.Proposal, domain.GenomeVersion, error)
	RejectProposal(context.Context, domain.Principal, RejectProposalRequest) (domain.Proposal, error)
	RollbackGenome(context.Context, domain.Principal, RollbackGenomeRequest) (domain.GenomeVersion, error)
	SetAutonomy(context.Context, domain.Principal, domain.AutonomyPolicy) (domain.GenomeVersion, error)
	AddRule(context.Context, domain.Principal, AddRuleRequest) (domain.GlobalRule, domain.GenomeVersion, error)
	DecideRule(ctx context.Context, actor domain.Principal, ruleID domain.ID, keep bool, reason string, relay ...domain.MessageRelay) (domain.GlobalRule, domain.GenomeVersion, error)
	RepeatRule(context.Context, domain.Principal, RepeatRuleRequest) (domain.RuleRepetition, error)

	// Team commands (SPEC §2.4, §7.5–§7.7, §9.2, §9.7).
	IssueToken(context.Context, domain.Principal, IssueTokenRequest) (domain.PrincipalToken, error)
	RevokeToken(ctx context.Context, actor domain.Principal, tokenID domain.ID) error
	Invite(context.Context, domain.Principal, InviteRequest) (domain.PrincipalToken, error)
	Invites(context.Context, domain.Principal) ([]domain.PrincipalToken, error)
	RevokeInvites(context.Context, domain.Principal, RevokeInvitesRequest) ([]domain.PrincipalToken, error)
	UpsertMember(context.Context, domain.Principal, UpsertMemberRequest) (domain.TeamMember, error)
	CreateGrant(context.Context, domain.Principal, CreateGrantRequest) (domain.AuthorizationGrant, error)
	RevokeGrant(ctx context.Context, actor domain.Principal, grantID domain.ID) error
	Join(context.Context, domain.Principal, JoinRequest) (JoinResult, error)
	DenyVerdict(context.Context, domain.Principal, DenyVerdictRequest) (domain.Verdict, error)
}

// Queries exposes kernel-computed snapshots and their evidence (SPEC §1.3 K4, §11.2, §14).
type Queries interface {
	// Now, NowAll and BoardView carry the status as it stands for member (SPEC §14.1).
	Now(ctx context.Context, member domain.ID) (domain.NowView, error)
	DossierStatus(ctx context.Context, member, id domain.ID) (*domain.StatusLine, error)
	NowAll(ctx context.Context, member domain.ID) (domain.NowView, error)
	Dossier(context.Context, domain.ID) (domain.Dossier, error)
	DossierView(context.Context, domain.ID) (domain.DossierView, error)
	ItemView(context.Context, domain.Principal, domain.ID) (ItemView, error)
	GoalsView(context.Context) (domain.GoalsView, error)
	BoardView(ctx context.Context, member domain.ID) (domain.BoardView, error)
	EfficiencyView(context.Context, domain.TimeRange) (domain.EfficiencyView, error)
	// ViewEvidence answers the ids a first-screen view's summarized Evidence stands for, scoped to
	// "goals", "efficiency" or "efficiency:<metric name>" (live-budget requirement 1); window
	// applies only to the efficiency scopes.
	ViewEvidence(ctx context.Context, scope string, window domain.TimeRange) (domain.Evidence, error)
	EvolutionView(context.Context) (domain.EvolutionView, error)
	TeamView(context.Context, TeamFilter) (domain.TeamView, error)
	Decisions(context.Context, *domain.ID) ([]domain.RecordedDecision, error)
	L3Brief(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.L3Brief, error)
	L3Status(context.Context, domain.Principal) (domain.HostedL3Lease, error)
	// L3JournalShow returns a member's latest stored journal artifact (SPEC §7.8,
	// requirement 1), or ErrNotFound when none has ever been set.
	L3JournalShow(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.L3Journal, error)
	// KnownShow returns the space's current "what holds now" page.
	KnownShow(context.Context) (domain.KnownPage, error)
	// Recall renders what the items of the space concluded about the words, in at most limit bytes.
	Recall(ctx context.Context, words []string, limit int) (string, error)
	// KnownHistory lists every version of the space's "what holds now" page.
	KnownHistory(context.Context) ([]domain.KnownVersion, error)
	WaitInbox(ctx context.Context, actor domain.Principal, req WaitInboxRequest) (domain.WaitInboxResult, error)
	AttentionView(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.AttentionView, error)
	ArtifactContent(ctx context.Context, sha256 domain.Hash) (domain.Artifact, []byte, error)
	// CommitText renders a commit artifact of the item as text: object ID, message and diff.
	// name is the file name of its download.
	CommitText(ctx context.Context, dossierID domain.ID, sha256 domain.Hash) (name string, text []byte, err error)
	// NodeArtifact returns the stored bytes of an artifact linked to an item the node holds a live lease on.
	NodeArtifact(ctx context.Context, actor domain.Principal, sha256 domain.Hash) ([]byte, error)
	Findings(ctx context.Context, dossierID *domain.ID) ([]domain.AuditFinding, error)
	Proposals(ctx context.Context, state *domain.ProposalState) ([]domain.Proposal, error)
	Rules(context.Context) ([]domain.RuleSummary, error)
	Ask(context.Context, domain.ID) (domain.Ask, error)
	Repositories(context.Context) ([]domain.Repository, error)
	AuthenticateToken(context.Context, domain.Hash) (domain.AuthenticatedPrincipal, error)
	Tokens(ctx context.Context, owner *domain.ID) ([]domain.PrincipalToken, error)
	TokensAs(ctx context.Context, actor domain.Principal, owner *domain.ID) ([]domain.PrincipalToken, error)
	Members(context.Context) ([]domain.TeamMember, error)
	Grants(ctx context.Context, granteeID *domain.ID) ([]domain.AuthorizationGrant, error)
	Digests(ctx context.Context, kind string) ([]domain.Digest, error)
	NotifierStatus(ctx context.Context) (domain.NotifierStatus, error)
	Audit(context.Context, store.AuditFilter) ([]domain.AuditRow, error)
	Outbox(ctx context.Context, afterCursor int64, limit int) ([]domain.OutboxRow, error)
	LatestCursor(context.Context) (int64, error)
}

// Service is the in-process L0 boundary (SPEC §1.3, §11.1).
type Service interface {
	Commands
	Queries
}

// New composes L0 with its store and transaction-scoped processors (SPEC §1.3 K1–K3).
// A processor that is not given is the default one; dispatch and evolution share one genome.
func New(db store.Store, clock domain.Clock, ids domain.IDGenerator, cfg Config, steering steer.Processor, intake work.Processor) Service {
	cfg.PolicyPackVer = cmp.Or(cfg.PolicyPackVer, dispatch.PolicyPackVer)
	cfg.Broker = cmp.Or(cfg.Broker, broker.New(ids))
	cfg.Genome = cmp.Or(cfg.Genome, genome.New(ids))
	cfg.Dispatch = cmp.Or(cfg.Dispatch, dispatch.NewWithGenome(ids, cfg.Genome))
	cfg.Coord = cmp.Or(cfg.Coord, coord.New(ids))
	cfg.Inbox = cmp.Or(cfg.Inbox, inbox.New(ids))
	cfg.Audit = cmp.Or(cfg.Audit, audit.New(ids))
	cfg.Evolution = cmp.Or(cfg.Evolution, evolution.New(ids, cfg.Genome))
	cfg.ReadDB = cmp.Or(cfg.ReadDB, db)
	cfg.Metrics = cmp.Or(cfg.Metrics, metrics.New(cfg.ReadDB, clock, cfg.ScanInterval))
	steering = cmp.Or(steering, steer.New(ids))
	intake = cmp.Or(intake, work.New(ids))
	if cfg.VerifyMessage != nil {
		steering = steer.NewWithVerifier(ids, func(ctx context.Context, human domain.ID, message string, at time.Time) (bool, error) {
			ok, err := cfg.VerifyMessage(ctx, human, message, "", at)
			if err != nil || !ok {
				if err == nil {
					err = errMessageNotConfirmed
				}
				return false, messageVerificationRefused(err)
			}
			return true, nil
		})
	}
	return &service{db: db, clock: clock, ids: ids, cfg: cfg, steering: steering, intake: intake, processGone: make(map[runLease]bool)}
}
