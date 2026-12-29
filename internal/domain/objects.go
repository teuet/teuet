package domain

import (
	"cmp"
	"slices"
	"time"
)

// RunRole is the role of an execution (SPEC §2.2).
type RunRole string

const (
	RunWorker      RunRole = "worker"
	RunReviewer    RunRole = "reviewer"
	RunCoordinator RunRole = "coordinator"
	RunAuditor     RunRole = "auditor"
	RunProposer    RunRole = "proposer"
	RunVerifier    RunRole = "verifier"
	RunMerge       RunRole = "merge"
)

// MemoryRoles lists the roles that use a memory estimate for admission.
func MemoryRoles() []RunRole {
	return []RunRole{RunWorker, RunReviewer, RunVerifier, RunCoordinator, RunAuditor, RunProposer}
}

// RunOutcome is assigned when a run ends (SPEC §2.2).
type RunOutcome string

const (
	RunSucceeded      RunOutcome = "succeeded"
	RunFailed         RunOutcome = "failed"
	RunCancelled      RunOutcome = "cancelled"
	RunLeaseLost      RunOutcome = "lease_lost"
	RunOutcomeUnknown RunOutcome = "outcome_unknown"
)

// RunProvenance records why a run exists (SPEC §2.2).
type RunProvenance string

const (
	RunFromAudit     RunProvenance = "audit"
	RunFromSteer     RunProvenance = "steer"
	RunFromRework    RunProvenance = "rework"
	RunFromScheduled RunProvenance = "scheduled"
)

// Basis distinguishes estimates from measurements (SPEC §2.2, §13.4, §14.2).
type Basis string

const (
	BasisMeasured  Basis = "measured"
	BasisEstimated Basis = "estimated"
)

// ReviewerIndependence records whether a reviewer used another vendor or another session (SPEC §4.3–§4.4).
type ReviewerIndependence string

const (
	ReviewerCrossVendor ReviewerIndependence = "cross_vendor"
	ReviewerSessionOnly ReviewerIndependence = "session_only"
)

// Run is one execution. Cost, when available, is in USD (SPEC §2.2, §4.3, §8.3, §12.2).
// An empty NodeID paired with LeaseEpoch == 0 means the run is queued and unleased.
// A nil LeaseExpiresAt on a leased Phase 0 run keeps it outside Phase 1 lease-expiry reclaim.
type Run struct {
	TokenParts
	StepUsage
	Resources *RunResources `json:"resources,omitempty"`
	ID        ID            `json:"id"`
	DossierID *ID           `json:"dossier_id,omitempty"`
	Role      RunRole       `json:"role"`
	Kind      RunKind       `json:"-"` // set by Classified, not stored
	Runtime   string        `json:"runtime"`
	Model     *string       `json:"model,omitempty"`
	ModelTier *string       `json:"model_tier,omitempty"`
	Effort    string        `json:"effort,omitempty"`
	// LowestEffort, when set, records that this run was enqueued asking for the
	// lowest effort its runtime declares (e.g. a mechanical merge-conflict rebase
	// rework, SPEC §4.6): a pull-time re-filter honors it even if the original pool
	// is no longer the one granting the lease.
	LowestEffort   bool       `json:"lowest_effort,omitempty"`
	NodeID         ID         `json:"node_id"`
	LeaseEpoch     int64      `json:"lease_epoch"`
	LeaseNonceHash Hash       `json:"-"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty"`
	// LastEventAt starts at lease grant and advances with runtime events, verifier
	// output, or worker process CPU activity. It is normalized to the kernel clock
	// and feeds the silence and loop detectors (SPEC §5.1, §8.3).
	LastEventAt          *time.Time           `json:"last_event_at,omitempty"`
	Checks               []CheckProgress      `json:"-"`
	SessionID            string               `json:"session_id,omitempty"`
	PoolID               ID                   `json:"pool_id,omitempty"`
	ShardKey             string               `json:"shard_key,omitempty"`
	WorktreePath         string               `json:"worktree_path,omitempty"`
	ReviewerIndependence ReviewerIndependence `json:"reviewer_independence,omitempty"`
	RouterStateVer       string               `json:"router_state_ver,omitempty"`
	PolicyPackVer        string               `json:"policy_pack_ver,omitempty"`
	// InstructionSurfaceDigest is the adapter-reported execution digest. Empty means unreported.
	InstructionSurfaceDigest string        `json:"instruction_surface_digest,omitempty"`
	KnownVersion             int           `json:"known_version,omitempty"`
	IntentRev                Revision      `json:"intent_rev"`
	Cause                    RunCause      `json:"cause,omitempty"`
	Tokens                   *int64        `json:"tokens,omitempty"`
	TokensBeforeFirstWrite   *int64        `json:"tokens_before_first_write,omitempty"`
	TokensUnavailable        string        `json:"tokens_unavailable,omitempty"`
	SessionUsage             *SessionUsage `json:"-"`
	ReservedCost             float64       `json:"reserved_cost"`
	// Cost is observed only and never limits a run (SPEC §10.1).
	Cost         *float64    `json:"cost,omitempty"`
	CostBasis    *Basis      `json:"cost_basis,omitempty"`
	QueuedAt     time.Time   `json:"queued_at"`
	LeasedAt     *time.Time  `json:"leased_at,omitempty"`
	EndedAt      *time.Time  `json:"ended_at,omitempty"`
	Outcome      *RunOutcome `json:"outcome,omitempty"`
	ErrorClass   string      `json:"error_class,omitempty"`
	ErrorMessage string      `json:"error_message,omitempty"`

	CostUnavailable string `json:"cost_unavailable,omitempty"` // read projection only
	CostNote        string `json:"cost_note,omitempty"`        // read projection only
	// Shortcuts holds the ways to save tokens this run tried, each with why it failed, empty when it worked.
	Shortcuts        map[Shortcut]string `json:"shortcuts,omitempty"`
	FailoverFrom     *ID                 `json:"failover_from,omitempty"`
	Provenance       *RunProvenance      `json:"provenance,omitempty"`
	ShadowProposalID *ID                 `json:"shadow_proposal_id,omitempty"`
	ShadowOfRunID    *ID                 `json:"shadow_of_run_id,omitempty"`
	TriggerKind      string              `json:"trigger_kind,omitempty"`
	// ResumeNodeID and ResumeRunID name the last run of the same role on the item, in whose directory
	// this one works. The lease adds its SessionID and WorktreePath above when that session goes on (SPEC §8.7).
	ResumeNodeID ID `json:"resume_node_id,omitempty"`
	ResumeRunID  ID `json:"resume_run_id,omitempty"`
	// ResumeBriefDelta is what is new for a worker whose session goes on, its prompt instead of the brief.
	ResumeBriefDelta string `json:"resume_brief_delta,omitempty"`

	MemoryRepo ID `json:"memory_repo,omitempty"`
}

// Shortcut is a way to save tokens whose failure does not fail the run.
type Shortcut string

const (
	ShortcutRepair Shortcut = "repair" // the reviewer repairs what it found (SPEC §4.4)
	ShortcutResume Shortcut = "resume" // the runtime continues an earlier session (SPEC §8.7)
)

// Shortcuts is the order in which every surface shows them.
var Shortcuts = []Shortcut{ShortcutRepair, ShortcutResume}

// ShortcutCount says how often a shortcut was tried, and how often in vain.
type ShortcutCount struct {
	Failed int `json:"failed"`
	Tried  int `json:"tried"`
}

// ModelName is the model that did the work of r, or its runtime when no model is recorded.
func (r Run) ModelName() string {
	if r.Model != nil && *r.Model != "" {
		return *r.Model
	}
	return r.Runtime
}

// RunRounds assigns a 1-based round number per role for non-shadow runs, ordered by queue time then ID.
func RunRounds(runs []Run) map[ID]int {
	if len(runs) == 0 {
		return nil
	}
	ordered := slices.Clone(runs)
	slices.SortFunc(ordered, func(a, b Run) int {
		return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID))
	})
	counts := map[RunRole]int{}
	rounds := make(map[ID]int, len(ordered))
	for _, r := range ordered {
		if r.Kind == KindShadow {
			continue
		}
		counts[r.Role]++
		rounds[r.ID] = counts[r.Role]
	}
	return rounds
}

// WaitingTime returns how long the run waited in the queue before its first lease,
// or before end/now if it was never leased.
func (r Run) WaitingTime(now time.Time) time.Duration {
	if r.QueuedAt.IsZero() {
		return 0
	}
	end := now
	if r.LeasedAt != nil {
		end = *r.LeasedAt
	} else if r.EndedAt != nil {
		end = *r.EndedAt
	}
	return max(0, end.Sub(r.QueuedAt))
}

// WorkingTime returns how long the run worked after its first lease, and false if it was never leased.
func (r Run) WorkingTime(now time.Time) (time.Duration, bool) {
	if r.LeasedAt == nil {
		return 0, false
	}
	end := now
	if r.EndedAt != nil {
		end = *r.EndedAt
	}
	return max(0, end.Sub(*r.LeasedAt)), true
}

// WorkStart returns the run's lease time when leased, otherwise its queue time.
func (r Run) WorkStart() time.Time {
	if r.LeasedAt != nil {
		return *r.LeasedAt
	}
	return r.QueuedAt
}

// ArtifactType is part of an artifact's content-hash namespace (SPEC §2.3).
type ArtifactType string

const (
	ArtifactPlan              ArtifactType = "plan"
	ArtifactDesign            ArtifactType = "design"
	ArtifactPatch             ArtifactType = "patch"
	ArtifactCommit            ArtifactType = "commit"
	ArtifactTestReceipt       ArtifactType = "test_receipt"
	ArtifactBundle            ArtifactType = "bundle"
	ArtifactAcceptanceReceipt ArtifactType = "acceptance_receipt"
	ArtifactReview            ArtifactType = "review"
	ArtifactLog               ArtifactType = "log"
	ArtifactContract          ArtifactType = "contract"
	ArtifactOther             ArtifactType = "other"
)

// SecretScan is the outcome of checking artifact content before storage (SPEC §9.5).
type SecretScan string

const (
	ScanClean    SecretScan = "clean"
	ScanRedacted SecretScan = "redacted"
	ScanBlocked  SecretScan = "blocked"
)

// Artifact is immutable content metadata. ArtifactLink carries its run and dossier associations (SPEC §2.3).
type Artifact struct {
	SHA256         Hash         `json:"sha256"`
	Type           ArtifactType `json:"type"`
	SchemaVer      int          `json:"schema_ver"`
	CASRef         string       `json:"cas_ref"`
	Size           int64        `json:"size"`
	RetentionClass string       `json:"retention_class"`
	SecretScan     SecretScan   `json:"secret_scan"`
}

// ArtifactLink attaches immutable evidence to a dossier and intent, optionally through a run (SPEC §2.3, §4.7).
type ArtifactLink struct {
	ID             ID        `json:"id"`
	ArtifactSHA256 Hash      `json:"artifact_sha256"`
	DossierID      ID        `json:"dossier_id"`
	IntentRev      Revision  `json:"intent_rev"`
	RunID          *ID       `json:"run_id,omitempty"`
	ObservationID  *ID       `json:"observation_id,omitempty"`
	LinkedAt       time.Time `json:"linked_at"`
}

// ProbeResult binds trusted verifier evidence to one check in a delivery's intent (SPEC §3.2, §4.7).
type ProbeResult struct {
	ID               ID                 `json:"id"`
	DossierID        ID                 `json:"dossier_id"`
	IntentRev        Revision           `json:"intent_rev"`
	DeliverySHA256   Hash               `json:"delivery_sha256"`
	CheckID          ID                 `json:"check_id"`
	RunID            ID                 `json:"run_id"`
	EvidenceSHA256   Hash               `json:"evidence_sha256"`
	Result           VerificationResult `json:"result"`
	RecordedAt       time.Time          `json:"recorded_at"`
	DurationMs       *int64             `json:"duration_ms,omitempty"`
	PackageDurations map[string]int64   `json:"package_durations,omitempty"`
	ScopedTimeout    *ScopedTimeout     `json:"scoped_timeout,omitempty"`
}

// CheckExecution describes how the command that decided a check ended.
type CheckExecution struct {
	ExitCode  int           `json:"exit_code"`
	Duration  time.Duration `json:"duration_ns"`
	TimeLimit time.Duration `json:"time_limit_ns,omitempty"`
}

// ScopedTimeout records a scoped Go check whose only failure was the test deadline.
type ScopedTimeout struct {
	Tests []string `json:"tests,omitempty"`
}

const ReasonScopedTimeout = "scoped_go_timeout"
const ReasonScopedHang = "scoped_go_likely_hang"

// Decision is a verdict's judgment (SPEC §2.4).
type Decision string

const (
	DecisionApprove Decision = "approve"
	DecisionReject  Decision = "reject"
	DecisionModify  Decision = "modify"
)

// Severity is the grade of an audit finding, of a person's verdict and of older reviews (SPEC §2.4, §5.3).
type Severity string

const (
	SeverityP0 Severity = "P0"
	SeverityP1 Severity = "P1"
	SeverityP2 Severity = "P2"
	SeverityP3 Severity = "P3"
)

// VerdictProvenance describes the authority used for a verdict (SPEC §2.4, §7.5).
type VerdictProvenance string

const (
	VerdictHuman        VerdictProvenance = "human"
	VerdictHumanRelayed VerdictProvenance = "human-relayed"
	VerdictL3Delegated  VerdictProvenance = "l3-delegated"
	VerdictAgent        VerdictProvenance = "agent"
)

// Verdict is a judgment anchored to an artifact and intent (SPEC §2.4, §3.2, §13.1).
type Verdict struct {
	ID                 ID        `json:"id"`
	ArtifactSHA256     Hash      `json:"artifact_sha256"`
	DossierID          ID        `json:"dossier_id"`
	IntentRev          Revision  `json:"intent_rev"`
	Decision           Decision  `json:"decision"`
	Severity           *Severity `json:"severity,omitempty"`
	Reason             string    `json:"reason,omitempty"`
	ProductionScenario string    `json:"production_scenario,omitempty"`
	// Findings are what a review of a delivery found, those that block and those only noted.
	Findings []ReviewFinding `json:"findings,omitempty"`
	// Repair is set when L0 took the reviewer's repair as the next delivery.
	Repair         *ReviewerRepair   `json:"repair,omitempty"`
	Provenance     VerdictProvenance `json:"provenance"`
	Principal      Principal         `json:"principal"`
	OnBehalfOf     *ID               `json:"on_behalf_of,omitempty"`
	SourceMsgID    string            `json:"source_msg_id,omitempty"`
	Quote          string            `json:"quote,omitempty"`
	GrantRef       string            `json:"grant_ref,omitempty"`
	SpotChecked    bool              `json:"spot_checked,omitempty"`
	DeniedAt       *time.Time        `json:"denied_at,omitempty"`
	Unsolicited    bool              `json:"unsolicited,omitempty"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	// OpenReason is set on an approval's response, never stored: why the item is still open.
	OpenReason string `json:"open_reason,omitempty"`
}

// AskKind is one of the four decisions requiring a human (SPEC §2.5).
type AskKind string

const (
	AskAuthorization    AskKind = "authorization"
	AskIrreversibleRisk AskKind = "irreversible_risk"
	AskProductTradeoff  AskKind = "product_tradeoff"
	AskFieldAcceptance  AskKind = "field_acceptance"
)

// AskTimeout is the safe default at the deadline (SPEC §2.5, §7.4).
type AskTimeout string

const (
	TimeoutPark          AskTimeout = "park"
	TimeoutRouteToDeputy AskTimeout = "route_to_deputy"
	TimeoutKeepWaiting   AskTimeout = "keep_waiting"
	TimeoutTakeFallback  AskTimeout = "take_fallback"
)

// InboxTier is the urgency of an inbox entry (SPEC §7.4).
type InboxTier string

const (
	InboxP0  InboxTier = "P0"
	InboxP1  InboxTier = "P1"
	InboxFYI InboxTier = "FYI"
)

// AskState is the lifecycle of a human request (SPEC §2.5).
type AskState string

const (
	AskOpen      AskState = "open"
	AskAnswered  AskState = "answered"
	AskTimedOut  AskState = "timed_out"
	AskWithdrawn AskState = "withdrawn"
)

// PostMergeRegressionKey identifies a regression Ask by its check, delivery and failing receipt.
func PostMergeRegressionKey(checkID ID, sha Hash, probeID ID) string {
	return AboutRegression.Key(string(checkID) + ":" + string(sha) + ":" + string(probeID))
}

// Ask is a request to a human addressee, with optional aggregation and a safe default (SPEC §2.5, §7.4).
type Ask struct {
	ID           ID       `json:"id"`
	Kind         AskKind  `json:"kind"`
	Addressee    ID       `json:"addressee"`
	DossierIDs   []ID     `json:"dossier_ids"`
	RootCauseKey string   `json:"root_cause_key,omitempty"`
	Question     string   `json:"question"`
	Options      []string `json:"options"`
	// UniquelyHuman states what only a human knows that would change the decision. Required on a
	// human-context escalation (EVHI); the proposed alternatives are the Options.
	UniquelyHuman   string     `json:"uniquely_human,omitempty"`
	Deadline        time.Time  `json:"deadline"`
	TimeoutDefault  AskTimeout `json:"timeout_default,omitempty"`
	Tier            InboxTier  `json:"tier"`
	State           AskState   `json:"state"`
	AnswerVerdict   *ID        `json:"answer_verdict,omitempty"`
	AnswerOption    *string    `json:"answer_option,omitempty"`
	OpenedAt        time.Time  `json:"opened_at"`
	ClosedAt        *time.Time `json:"closed_at,omitempty"`
	SupervisorSince *time.Time `json:"supervisor_since,omitempty"`
	OwnerReason     string     `json:"owner_reason,omitempty"`
	AnswerSummary   string     `json:"answer_summary,omitempty"`
}

// NeedsPerson reports whether only the person can settle the Ask: a question that needs their own
// knowledge, an irreversible risk, an authorization, or one that their supervisor passed on or does
// not handle. The supervisor goes first with everything else that waits (SPEC §7.4).
func (a Ask) NeedsPerson() bool {
	return a.SupervisorSince == nil &&
		(a.OwnerReason != "" || a.UniquelyHuman != "" || a.Kind == AskIrreversibleRisk || a.Kind == AskAuthorization)
}
