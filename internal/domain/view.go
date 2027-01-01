package domain

import (
	"path"
	"time"
)

// ReadContractVersion identifies the visibility contract shared by CLI and web SPA (SPEC §14.2).
const ReadContractVersion = 9

// UpgradeClientAction is in the error of every read from a server with a newer contract. A host
// looks for it in what its own commands print.
const UpgradeClientAction = "Upgrade this teuet client"

// Reading contains a value or an unavailable reason, with freshness and basis when known (SPEC §14.2).
// Value is a pointer so a known empty collection or zero can be distinguished from missing data.
// Stale marks a measured Value whose Freshness is older than the reading's natural bound (SPEC §1.3 K7):
// the measurement exists but is no longer current. Only readings with a known bound (heartbeat/lease,
// probe interval, scan interval, ...) ever set it; a reading with no natural bound is never stale.
type Reading[T any] struct {
	Value       *T         `json:"value,omitempty"`
	Unavailable string     `json:"unavailable,omitempty"`
	Freshness   *time.Time `json:"freshness,omitempty"`
	Basis       *Basis     `json:"basis,omitempty"`
	Stale       bool       `json:"stale,omitempty"`
	Note        string     `json:"note,omitempty"` // code for how an estimate was made
	Coverage    *Coverage  `json:"coverage,omitempty"`
}

// Coverage says how many of the runs behind a figure were counted (items for
// cost_per_confirmed_dossier). The estimated runs are among the counted ones: their token
// breakdown follows the mix of their runtime and model (EstimateTokenParts).
type Coverage struct {
	Counted   int `json:"counted"`
	Estimated int `json:"estimated,omitempty"`
	Of        int `json:"of"`
}

// Mark is nil for a complete figure, so that it reads as it did before coverage existed.
func (c Coverage) Mark() *Coverage {
	if c.Counted >= c.Of && c.Estimated == 0 {
		return nil
	}
	return &c
}

// Comparable reports whether a figure may be compared with another window or start an alert:
// at least 80% of its runs were measured themselves.
func (c *Coverage) Comparable() bool {
	return c == nil || (c.Counted-c.Estimated)*5 >= c.Of*4
}

// Partial is the one rule for a figure computed from the runs that can be counted: unavailable
// with the reason when there is none, else the value with how complete it is.
func Partial[T any](value T, c Coverage, reason string, at time.Time) Reading[T] {
	if c.Counted == 0 {
		return Unavailable[T](reason, at)
	}
	r := Measured(value, at)
	r.Coverage = c.Mark()
	return r
}

// NoteCacheWritesAsInput marks an estimate whose model price names no rate for cache writes.
const NoteCacheWritesAsInput = "cache_writes_priced_as_input"

// Evidence points to the audit rows and artifact hashes underlying a read result (SPEC §14.2).
// A first-screen view bounds this to a count and a digest instead of the ids themselves
// (live-budget requirement 1): SummarizeEvidence clears EventIDs/ArtifactHashes to empty and sets
// EventCount, ArtifactCount and Digest from them, so the shape stays Evidence either way and a
// caller that wants the ids asks Queries.ViewEvidence instead (K4 unchanged: L0 still computes
// both from the same ledger state).
type Evidence struct {
	EventIDs       []ID   `json:"event_ids"`
	ArtifactHashes []Hash `json:"artifact_hashes"`
	// EventCount and ArtifactCount are the true sizes behind EventIDs/ArtifactHashes once those are
	// summarized away; Digest is a deterministic fingerprint of the same ids (K2: order-independent),
	// letting two reads notice they cover identical evidence without re-fetching it.
	EventCount    int  `json:"event_count,omitempty"`
	ArtifactCount int  `json:"artifact_count,omitempty"`
	Digest        Hash `json:"digest,omitempty"`
}

// InboxGroup groups open Asks, operational/detector alerts, and P0/P1 audit findings by addressee and root cause (SPEC §5.1–§5.4, §7.4, §14.1).
type InboxGroup struct {
	Addressee      ID             `json:"addressee"`
	RootCauseKey   string         `json:"root_cause_key,omitempty"`
	Tier           InboxTier      `json:"tier"`
	Asks           []Ask          `json:"asks"`
	Alerts         []Alert        `json:"alerts"`
	Findings       []AuditFinding `json:"findings,omitempty"`
	DossierIDs     []ID           `json:"dossier_ids"`
	Evidence       Evidence       `json:"evidence"`
	DossierHandles []string       `json:"dossier_handles,omitempty"`
}

// DossierWait reports a kernel-computed wait or stall with its supporting evidence (SPEC §2.1, §14.1).
type DossierWait struct {
	// LeaseCause classifies a queued run for accounting when its presentation differs.
	LeaseCause string       `json:"-"`
	DossierID  ID           `json:"dossier_id"`
	State      DossierState `json:"state"`
	WaitingOn  WaitingOn    `json:"waiting_on"`
	ParkReason *ParkReason  `json:"park_reason,omitempty"`
	// Detail says why the primary wait exists; DetailUnavailable explains its absence (K7).
	Detail            *WaitDetail `json:"detail,omitempty"`
	SecondaryDetail   *WaitDetail `json:"secondary_detail,omitempty"`
	DetailUnavailable string      `json:"detail_unavailable,omitempty"`
	Since             time.Time   `json:"since"`
	Until             *time.Time  `json:"until,omitempty"`
	UntilUnavailable  string      `json:"until_unavailable,omitempty"`
	Evidence          Evidence    `json:"evidence"`
	// For is the member who has to act, themselves or through their supervisor; Ask is the
	// question that holds the item.
	For ID   `json:"for,omitempty"`
	Ask *Ask `json:"-"`
	// BehindLiveRun marks a capacity hold on an online node with a live lease.
	BehindLiveRun bool `json:"-"`
}

// CancelledDependency reports whether the wait detail names a cancelled dependency.
func (w DossierWait) CancelledDependency() bool {
	return w.WaitingOn == WaitDeps && w.Detail != nil && w.Detail.Ref != "" && w.Detail.Token == string(DossierCancelled)
}

// WaitDetail is the derived source of a wait: the blocking ask or dependency (Ref) and its
// kind, state, or recorded reason code (Token). It describes the wait without changing dossier state.
type WaitDetail struct {
	Resource string `json:"resource,omitempty"`
	Ref      ID     `json:"ref,omitempty"`
	Token    string `json:"token"`
	// HeldPredicate is the unmet condition of a policy Hold (SPEC §9.10); set only for held waits.
	HeldPredicate string `json:"held_predicate,omitempty"`
	// MergeQueuePos is the 1-based place of a queued merge in its repository's merge queue.
	MergeQueuePos int `json:"merge_queue_pos,omitempty"`
	// Model is the routed model (or runtime) for a queued run waiting on a node or quota.
	Model string `json:"model,omitempty"`
	// Shared names the full node or run limit that holds other items as well.
	Shared string `json:"-"`
}

// EffectDecision is one recorded autonomy decision for a side effect, read from the effect's own
// audit row so a reader sees the policy version and facts behind a proceed or hold (SPEC §9.10).
type EffectDecision struct {
	OpID     Hash        `json:"op_id"`
	EventID  ID          `json:"event_id"`
	At       time.Time   `json:"at"`
	Decision DecisionLog `json:"decision"`
}

// RepositoryStatus shows local scan freshness and suspended bindings without exposing filesystem paths (SPEC §9.9, §14.2).
type RepositoryStatus struct {
	RepoID            ID                 `json:"repo_id"`
	Name              string             `json:"name,omitempty"` // last segment of the root: a readable label that exposes no path
	LastSuccess       Reading[time.Time] `json:"last_success"`
	SuspendedBindings []RefBinding       `json:"suspended_bindings,omitempty"`
}

// ScanStaleIntervals is how many observer scan intervals a successful scan stays fresh.
const ScanStaleIntervals = 3

// ScanStatus projects the last scan, stale once older than ScanStaleIntervals of the observer's
// scan interval. A non-positive interval means no bound is known and the reading never goes stale.
func (r Repository) ScanStatus(asOf time.Time, scanInterval time.Duration) RepositoryStatus {
	last := Unavailable[time.Time]("no successful repository scan", asOf)
	if r.External() {
		last = Unavailable[time.Time](r.Root+" is never scanned", asOf)
	} else if r.LastScanAt != nil {
		scanned := r.LastScanAt.UTC()
		last = MeasuredAt(scanned, scanned, asOf, ScanStaleIntervals*scanInterval)
	}
	return RepositoryStatus{RepoID: r.ID, Name: path.Base(r.Root), LastSuccess: last, SuspendedBindings: SuspendedBindings(r.Bindings)}
}

// NodeStatus projects a registered node and its non-audit heartbeat posture without credentials (SPEC §8.3, §9.3, §14.1).
type NodeStatus struct {
	ID            ID                 `json:"id"`
	Owner         ID                 `json:"owner"`
	AcceptFrom    []ID               `json:"accept_from"`
	Repos         []ID               `json:"repos"`
	Runtimes      []string           `json:"runtimes"`
	Capabilities  []string           `json:"capabilities"`
	QuotaSharing  QuotaSharing       `json:"quota_sharing"`
	RegisteredAt  time.Time          `json:"registered_at"`
	LostAt        *time.Time         `json:"lost_at,omitempty"`
	RetiredAt     *time.Time         `json:"retired_at,omitempty"`
	LastHeartbeat Reading[time.Time] `json:"last_heartbeat"`
	// Healthy is worker availability. SupervisorOnly describes an online node without a live worker.
	Healthy        bool `json:"healthy"`
	SupervisorOnly bool `json:"supervisor_only,omitempty"`
	// Instance and Build are this node's latest heartbeated process instance id and build
	// (SPEC §8.3, §9.3): shown so the Fleet view exposes build skew across a node's own
	// process restarts and across the fleet.
	Instance string `json:"instance,omitempty"`
	Build    string `json:"build,omitempty"`
	// Version and UpgradePolicy are this node's self-reported self-upgrade facts (SPEC
	// requirement 1-3): the release version it is running, and its posture ("auto",
	// "notify", or "pinned <ver>") toward the fleet's TargetVersion (NowView). Empty on a
	// node too old to report them.
	Version       string `json:"version,omitempty"`
	UpgradePolicy string `json:"upgrade_policy,omitempty"`
	// UpgradeCommand is the manual command for a known release mismatch, independent of policy.
	UpgradeCommand string `json:"upgrade_command,omitempty"`
	// RunLimit states in one line what limits new runs on this node now (pool, memory,
	// given limit, or nothing), using "runs at once" (SPEC §9.3).
	RunLimit string `json:"run_limit,omitempty"`
	// CurrentRun names the dossier and pipeline stage this node's active, non-shadow run is executing right
	// now (Team view, SPEC §14.1); nil means the node is idle.
	CurrentRun *NodeCurrentRun `json:"current_run,omitempty"`
	// RuntimeRoles lists the CLIs configured for each Fleet role, independent of transient quota.
	RuntimeRoles map[RunRole][]string `json:"runtime_roles,omitempty"`
}

// Online reports whether the node has a live worker or supervisor.
func (n NodeStatus) Online() bool {
	return n.Healthy || n.SupervisorOnly
}

// NodeCurrentRun is what a node is doing right now: the dossier it is executing, the pipeline stage that
// run belongs to, and the runtime/model behind it (SPEC §2.2, §14.1).
type NodeCurrentRun struct {
	DossierID ID            `json:"dossier_id"`
	Handle    string        `json:"handle"`
	Stage     PipelineStage `json:"stage"`
	Runtime   string        `json:"runtime"`
	Model     *string       `json:"model,omitempty"`
}

// ActiveRun is a run in flight with the item it works: handle, Board title and pipeline stage (K4).
type ActiveRun struct {
	Run
	Handle string        `json:"handle,omitempty"`
	Title  string        `json:"title,omitempty"`
	Stage  PipelineStage `json:"stage"`
}

// NotifierStatus reports whether L0 has a secondary push channel configured and how many of its
// most recent P0 pushes failed in a row (SPEC §7.4, §1.3 K7); `teuet node doctor` and the
// dead-man watcher read it.
type NotifierStatus struct {
	Configured          bool `json:"configured"`
	ConsecutiveFailures int  `json:"consecutive_failures"`
}

// DueEntry identifies an approaching or overdue date in Now.
type DueEntry struct {
	ID       ID        `json:"id"`
	Handle   string    `json:"handle"`
	Deadline *Deadline `json:"deadline"`
}

// NowView is the L0-computed CLI read model (SPEC §1.3 K4, §14.1–§14.2).
type NowView struct {
	Status          []StatusLine                `json:"status"`
	People          []PersonStatus              `json:"people,omitempty"`
	Deadlines       []DueEntry                  `json:"deadlines,omitempty"`
	ContractVersion int                         `json:"contract_version"`
	AsOf            time.Time                   `json:"as_of"`
	Inbox           Reading[[]InboxGroup]       `json:"inbox"`
	Waiting         Reading[[]DossierWait]      `json:"waiting"`
	ActiveRuns      Reading[[]ActiveRun]        `json:"active_runs"`
	Repositories    Reading[[]RepositoryStatus] `json:"repositories"`
	Nodes           Reading[[]NodeStatus]       `json:"nodes"`
	// TargetVersion is the release version L0 advertises to the fleet (SPEC requirement
	// 1, 3): the version each node's own Version is compared against. Empty when L0 has
	// none configured.
	TargetVersion  string                     `json:"target_version,omitempty"`
	Pools          Reading[[]PoolSnapshot]    `json:"pools"`
	Shortages      *CapacityShortages         `json:"resource_shortages,omitempty"`
	PoolProfiles   map[ID]PoolProfileHeadline `json:"pool_profiles,omitempty"`
	DetectorAlerts Reading[int]               `json:"detector_alerts"`
	NodeHealth     Reading[int]               `json:"node_health"`
	Quota          Reading[float64]           `json:"quota"`
	// Budget is remaining USD of the team rolling 24h execution cap (meta and shadow excluded), not a fraction of that cap.
	Budget Reading[float64] `json:"budget_remaining_usd"`
	// BudgetCapped is false when no spend cap is configured (SPEC §5.2 item 6): Budget is then
	// unavailable with reason "no cap", never a sentinel amount.
	BudgetCapped bool `json:"budget_capped"`
	// Coverage aggregates the unavailable and stale readings above; empty means every tracked value is measured and fresh.
	Coverage []CoverageGap `json:"coverage"`
	// Warnings lists operator-visible configuration warnings (e.g. a repository served by several nodes without a shared target).
	Warnings []string `json:"warnings,omitempty"`
	// Shortcuts counts the last 24 hours; empty when none failed.
	Shortcuts map[Shortcut]ShortcutCount `json:"shortcuts,omitempty"`
}

// CoverageGap names one reading that is unavailable (Reason set) or measured but Stale (SPEC §1.3 K7).
// Area groups gaps (cost, quota, nodes, repositories, alerts); Where locates the item inside the area.
type CoverageGap struct {
	Area   string `json:"area"`
	Item   string `json:"item"`
	Where  string `json:"where,omitempty"`
	Reason string `json:"reason,omitempty"`
	Stale  bool   `json:"stale,omitempty"`
}

// IntentRevision records one historical intent revision and its hash diff link (SPEC §2.1, §14.1).
type IntentRevision struct {
	Intent     Intent    `json:"intent"`
	PrevSHA256 *Hash     `json:"prev_sha256,omitempty"`
	EventID    ID        `json:"event_id"`
	ChangedBy  Principal `json:"changed_by"`
	ChangedAt  time.Time `json:"changed_at"`
}

// SteerText joins a steer to its applied audit row by entity ID.
type SteerText struct {
	ID     ID        `json:"id"`
	Author Principal `json:"author"`
	At     time.Time `json:"at"`
	Text   string    `json:"text"`
}

// DossierView is the L0-computed drill-down read model for a single dossier (SPEC §1.3 K4, §14.1–§14.2).
type DossierView struct {
	SteerTexts        []SteerText                           `json:"steer_texts,omitempty"`
	TokenWasteChanges []TokenWasteChange                    `json:"token_waste_changes,omitempty"`
	NamedResources    map[ID]map[string]NamedResourceStatus `json:"named_resources,omitempty"`
	Comments          []JudgedComment                       `json:"comments,omitempty"`
	ContractVersion   int                                   `json:"contract_version"`
	AsOf              time.Time                             `json:"as_of"`
	Dossier           Dossier                               `json:"dossier"`
	// NoTarget reports an item without a repository: it ends with its review and checks.
	NoTarget bool `json:"no_target"`
	// Operation is set for an item that is an operation on an outside place.
	Operation *OperationStatus `json:"operation,omitempty"`
	// Repositories has one entry for each repository of an item over several, in publication order.
	Repositories []RepositoryPublication `json:"repositories,omitempty"`
	// DeliveryFiles is the bundle of the files that go with the commits of the current delivery.
	DeliveryFiles Hash `json:"delivery_files,omitempty"`
	// SeenByL3 reports that a supervisor's approval replaced the review of the current delivery (SPEC §4.4).
	SeenByL3 bool `json:"seen_by_l3,omitempty"`
	// ReviewRetainedFrom is the earlier approved delivery whose approval counts for the current
	// delivery because the patch is unchanged apart from positions (SPEC §4.4).
	ReviewRetainedFrom Hash `json:"review_retained_from,omitempty"`
	// LandedCommits lists commits on the item's target branches since its last confirmation,
	// across goal revisions, including for a parked or cancelled item.
	LandedCommits []LandedCommit `json:"landed_commits,omitempty"`
	// Outcome is set once the item is confirmed.
	Outcome *Outcome `json:"outcome,omitempty"`
	// MergeName is what clients call the merge stage when it is not a merge; see PipelineStep.Name.
	MergeName       string           `json:"merge_name,omitempty"`
	Risk            Risk             `json:"risk"`
	Wait            *DossierWait     `json:"wait,omitempty"`
	RoutingWarnings []string         `json:"routing_warnings,omitempty"`
	IntentHistory   []IntentRevision `json:"intent_history"`
	Moves           []DossierMove    `json:"moves"`
	Attempts        []Attempt        `json:"attempts"`
	// Deliveries, GoalRevisions and ReopenedCount are how often the item was delivered, its goal revised, and reopened after closing.
	Deliveries    int `json:"deliveries"`
	GoalRevisions int `json:"goal_revisions"`
	ReopenedCount int `json:"reopened_count,omitempty"`
	// Return holds the open reason for the present round (reopened or sent back).
	Return *RoundReturn `json:"return,omitempty"`
	// Present names which records in this view belong to the present round, computed by L0 (K4).
	Present       *PresentRound  `json:"present,omitempty"`
	Runs          []Run          `json:"runs"`
	FoldedRuns    []Run          `json:"folded_runs,omitempty"`
	Artifacts     []Artifact     `json:"artifacts"`
	ArtifactLinks []ArtifactLink `json:"artifact_links"`
	ProbeResults  []ProbeResult  `json:"probe_results"`
	CurrentProbes []ProbeResult  `json:"current_probes"`

	// ProbeCommits names the commit a probe result ran on, when recorded.
	ProbeCommits  map[ID]string    `json:"probe_commits,omitempty"`
	ProbeFailures map[ID]string    `json:"probe_failures,omitempty"`
	Verdicts      []Verdict        `json:"verdicts"`
	SideEffects   []SideEffect     `json:"side_effects"`
	Decisions     []EffectDecision `json:"decisions"`
	Asks          []Ask            `json:"asks"`
	// LiveMessages lists the dossier's `teuet say` notes (Steer.Live), newest last, each
	// with any reply the running adapter gave it: the Detail pane shows the reply beside
	// its message (SPEC §2.7).
	LiveMessages []Steer `json:"live_messages"`
	// NotesAfterDelivery lists messages this delivery did not take into account: later or still unread.
	NotesAfterDelivery []Steer `json:"notes_after_delivery,omitempty"`
	// Actions lists what L0, L2 and the planners last did about the item, and why.
	Actions  []ItemAction     `json:"actions,omitempty"`
	Findings []AuditFinding   `json:"findings"`
	Tokens   ItemTokens       `json:"tokens"`
	Cost     Reading[float64] `json:"cost"`
	Change   *ChangeSummary   `json:"change,omitempty"`
	Evidence Evidence         `json:"evidence"`
	// StageArtifacts groups the dossier's CAS artifacts by the pipeline stage and run that
	// produced them (SPEC §1.3 K4, §14.1): the detail panel lists each stage's evidence without
	// deriving the run -> stage mapping itself.
	StageArtifacts []StageArtifactGroup `json:"stage_artifacts"`
}

// LandedCommit is the tip of a delivery on the branch it landed on.
type LandedCommit struct {
	Branch string `json:"branch"`
	Commit string `json:"commit"`
}

// PresentRound names which records in DossierView belong to the present round,
// computed by L0 with the same rules as the pipeline (K4).
type PresentRound struct {
	DeliveryCurrent bool   `json:"delivery_current"`
	RepairRunID     ID     `json:"repair_run_id,omitempty"`
	RunIDs          []ID   `json:"run_ids,omitempty"`
	VerdictIDs      []ID   `json:"verdict_ids,omitempty"`
	FindingIDs      []ID   `json:"finding_ids,omitempty"`
	EffectOpIDs     []Hash `json:"effect_op_ids,omitempty"`
}

// OperationStatus names the state of an item's operation: not_started, authorization_required, or
// the state of its side effect once a worker took the permission (SPEC §4.10).
type OperationStatus struct {
	Place string `json:"place"`
	State string `json:"state"`
}

// RepositoryPublication says how far one repository of an item over several is for the current goal
// (SPEC §4.10). State is not_started, submitted, landed, closed or outcome_unknown. Ref is the
// external reference, or the version that landed.
type RepositoryPublication struct {
	RepoID ID     `json:"repo_id"`
	Name   string `json:"name,omitempty"`
	State  string `json:"state"`
	Ref    string `json:"ref,omitempty"`
	Reason string `json:"reason,omitempty"` // why the publication was closed or the branch was already up to date
}

// OutcomeKind names how a confirmed item ended.
type OutcomeKind string

const (
	OutcomeReviewed  OutcomeKind = "reviewed"  // no outside target: the review was the end
	OutcomeSeen      OutcomeKind = "seen"      // no outside target: the supervisor read the report, nobody reviewed it
	OutcomePublished OutcomeKind = "published" // its files are at an external place
	OutcomeOperated  OutcomeKind = "operated"  // its operation on an external place is done
	OutcomeMerged    OutcomeKind = "merged"
)

// Outcome is what happened to a confirmed item. Version is the version at the target of
// published files, when it is known.
type Outcome struct {
	Kind    OutcomeKind `json:"kind"`
	Version string      `json:"version,omitempty"`
}

// StageArtifactGroup is one run's CAS artifacts under one pipeline stage, computed by L0 from the
// dossier's runs, artifact links, and artifact rows (SPEC §1.3 K4, §14.1). Role, Attempt and At
// name the run for a reader: Attempt is the run's round among the item's runs of its role
// (RunRounds; left out for a shadow run), At when it ended, or else started or was queued.
type StageArtifactGroup struct {
	Stage     PipelineStage `json:"stage"`
	RunID     ID            `json:"run_id"`
	Role      RunRole       `json:"role"`
	Attempt   int           `json:"attempt,omitempty"`
	At        time.Time     `json:"at"`
	Artifacts []Artifact    `json:"artifacts"`
}

// DossierMove records one rebinding of a dossier to another Key Result.
type DossierMove struct {
	EventID    ID        `json:"event_id"`
	FromHandle string    `json:"from_handle"`
	ToHandle   string    `json:"to_handle"`
	At         time.Time `json:"at"`
	By         Principal `json:"by"`
}

// KRProgress summarizes dossier state progress under one Key Result (SPEC §14.1).
type KRProgress struct {
	KeyResult      KeyResult        `json:"key_result"`
	TotalDossiers  int              `json:"total_dossiers"`
	OpenCount      int              `json:"open_count"`
	RunningCount   int              `json:"running_count"`
	DeliveredCount int              `json:"delivered_count"`
	ConfirmedCount int              `json:"confirmed_count"`
	ParkedCount    int              `json:"parked_count"`
	CancelledCount int              `json:"cancelled_count"`
	ReopenedCount  int              `json:"reopened_count,omitempty"`
	Checks         ClosedChecks     `json:"checks,omitzero"`
	ConfirmedRatio Reading[float64] `json:"confirmed_ratio"`
	DossierIDs     []ID             `json:"dossier_ids"`
	Owner          ID               `json:"owner"`
	ETASeconds     Reading[float64] `json:"eta_seconds"` // Estimated wall time for remaining dossiers.
	// Remaining counts non-folded dossiers outside terminal states.
	// Next is the dossier that moves the KR next, or nil when nothing remains.
	Remaining int     `json:"remaining"`
	Next      *KRNext `json:"next,omitempty"`
}

// ClosedChecks splits the confirmed items of a Key Result by what a blind check found: closed
// alone does not mean right (SPEC §5.6).
type ClosedChecks struct {
	Right      int `json:"right"`
	Wrong      int `json:"wrong"`
	NotYet     int `json:"not_yet"`
	Impossible int `json:"impossible"` // no repository or several, so no reviewer can check it out
}

// KRNext names the single dossier that moves a Key Result next: Why is "running", "delivered"
// (awaiting confirmation), "open" (ready), or "blocked" (with WaitingOn and BlockedBy).
type KRNext struct {
	DossierID ID           `json:"dossier_id"`
	Goal      string       `json:"goal"`
	State     DossierState `json:"state"`
	Why       string       `json:"why"`
	WaitingOn WaitingOn    `json:"waiting_on"`
	BlockedBy []ID         `json:"blocked_by"`
}

// ObjectiveProgress summarizes one Objective in O-priority order with its Key Results (SPEC §7.3, §14.1).
// Status is L0-computed (K4): done, in_progress, next, or archived.
type ObjectiveProgress struct {
	Objective  Objective       `json:"objective"`
	KeyResults []KRProgress    `json:"key_results"`
	Status     ObjectiveStatus `json:"status"`
}

// DAGNode projects one dossier node in the cross-KR dependency graph (SPEC §2.1, §14.1).
// Goal is kept off the wire (json:"-", live-budget requirement 2): at hundreds of nodes across a
// live ledger it was the largest thing on the Goals payload, and Title is always set (buildGoalsView
// derives one when the filer left it blank, the same DisplayTitle() every other view uses), so no
// web or CLI reader has ever needed the full text here. The full goal stays on the dossier's own
// detail view.
type DAGNode struct {
	Deadline       *Deadline       `json:"deadline,omitempty"`
	DossierID      ID              `json:"dossier_id"`
	Handle         string          `json:"handle"`
	KRID           ID              `json:"kr_id"`
	ObjectiveID    ID              `json:"objective_id"`
	Goal           string          `json:"-"`
	Title          string          `json:"title"`
	State          DossierState    `json:"state"`
	WaitingOn      WaitingOn       `json:"waiting_on"`
	ComplexityTier *ComplexityTier `json:"complexity_tier,omitempty"`
	DependsOn      []ID            `json:"depends_on"`
	BlockedBy      []ID            `json:"blocked_by"`
	OnCriticalPath bool            `json:"on_critical_path"`
}

// WaitChain traces a waiting dossier through its blocking dependencies to the root blocker (SPEC §14.1).
type WaitChain struct {
	DossierID   ID        `json:"dossier_id"`
	Chain       []ID      `json:"chain"`
	RootBlocker ID        `json:"root_blocker"`
	RootState   string    `json:"root_state"`
	RootWait    WaitingOn `json:"root_wait"`
}

// GoalsView is the L0-computed Goals & Dependencies read contract for CLI and web SPA (SPEC §1.3 K4, §14.1–§14.2).
type GoalsView struct {
	Unfiled         []ID                `json:"unfiled,omitempty"`
	HistorySince    *time.Time          `json:"history_since,omitempty"`
	ContractVersion int                 `json:"contract_version"`
	AsOf            time.Time           `json:"as_of"`
	Objectives      []ObjectiveProgress `json:"objectives"`
	// Closed holds archived (human-closed) objectives with all their Key Results.
	Closed        []ObjectiveProgress `json:"closed"`
	ReopenedCount int                 `json:"reopened_count,omitempty"`
	FormerHandles []FormerHandle      `json:"former_handles"`
	DAG           []DAGNode           `json:"dag"`
	// DAGTotal is DAG's true size before the bound the public read contract keeps it to: every
	// dossier still open, running, delivered, or parked is always kept (the live dependency graph
	// needs them), so HasMore means confirmed/cancelled history beyond the most recently touched
	// kept (its own detail view still has it) (SPEC §1.3 K7).
	DAGTotal     ListCount   `json:"dag_total"`
	CriticalPath []ID        `json:"critical_path"`
	WaitChains   []WaitChain `json:"wait_chains"`
	Evidence     Evidence    `json:"evidence"`
}

// BoardWorker names the executor of a dossier's active run: where, on what runtime and model, in which role.
type BoardWorker struct {
	NodeID    ID      `json:"node_id"`
	Runtime   string  `json:"runtime"`
	Model     *string `json:"model,omitempty"`
	ModelTier *string `json:"model_tier,omitempty"`
	Effort    string  `json:"effort,omitempty"`
	Role      RunRole `json:"role"`
}

// BoardCell is one dossier on the board, one cell of the matrix: the Goals node trimmed to what a cell and its
// hover/peek header need. Label is the handle's final segment ("W30"); Worker is set only while a run is active.
// Goal is kept off the wire (json:"-"): Title is always set (cellTitles derives one from Goal when the filer left
// it blank), so no web or CLI reader has ever needed the cell's full goal text, and at hundreds of rows it was the
// largest thing on the board payload.
type BoardCell struct {
	Deadline       *Deadline       `json:"deadline,omitempty"`
	DossierID      ID              `json:"dossier_id"`
	Handle         string          `json:"handle"`
	Label          string          `json:"label"`
	Goal           string          `json:"-"`
	State          DossierState    `json:"state"`
	WaitingOn      WaitingOn       `json:"waiting_on"`
	ComplexityTier *ComplexityTier `json:"complexity_tier,omitempty"`
	OnCriticalPath bool            `json:"on_critical_path"`
	Worker         *BoardWorker    `json:"worker,omitempty"`
	// Pipeline is the dossier's six stages in execution order, each with the status of its latest run or decision.
	Pipeline []PipelineStep `json:"pipeline"`
	// Title is the goal's first clause, at most 72 runes and distinct within its KR; NeedsHuman is true when a
	// person's decision is what moves the item next. Headline names where it stands: one stage, one status (K4).
	Title      string       `json:"title"`
	Headline   CellHeadline `json:"headline"`
	NeedsHuman bool         `json:"needs_human"`
	// DisplayRank is one-based within the KR. Cancelled items have neither a display state nor a rank.
	DisplayState      string              `json:"display_state,omitempty"`
	DisplayRank       int                 `json:"display_rank,omitempty"`
	RunningSince      *Reading[time.Time] `json:"running_since,omitempty"`
	WorkerUnavailable string              `json:"worker_unavailable,omitempty"`
	ModelUnavailable  string              `json:"model_unavailable,omitempty"`
	// First marks the min(scope, max(8, running)) items a Key Result shows before the rest: every
	// running one, then the next in display order.
	First bool `json:"first,omitempty"`
	// ChangedAt is when the item's state or stage last changed for a reader (SPEC §14.1), nil when the ledger does not say.
	ChangedAt *time.Time `json:"changed_at,omitempty"`
	// Outcome is set once the item is confirmed.
	Outcome *Outcome `json:"outcome,omitempty"`
}

// RoundReturn says why the present round came back after an earlier one (reopened or sent back).
type RoundReturn struct {
	Kind   string    `json:"kind"` // "reopened" or "sent_back"
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at,omitzero"`
	By     Principal `json:"by,omitzero"`
}

// CellHeadline is the one-line state of a cell: the stage that holds it, that stage's status, and since when
// (zero when the stage left no timestamp). BlockedBy lists the handles of the dependencies it waits on.
type CellHeadline struct {
	WaitingFor ID `json:"waiting_for,omitempty"` // DossierWait.For for a human decision
	// WithSupervisor is true when the item's status line stands in the group supervisor.
	WithSupervisor bool          `json:"with_supervisor,omitempty"`
	Stage          PipelineStage `json:"stage"`
	Name           string        `json:"name,omitempty"` // PipelineStep.Name of that stage
	// Status is the headline stage's PipelineStatus.
	Status PipelineStatus `json:"status"`
	// Kind is the L0-computed display kind (K4): landed, cancelled, parked, needs, running,
	// waiting, waitingOn, waitingQuota, waitingNode, waitingVendor, reverifying, or failed.
	Kind               string       `json:"kind,omitempty"`
	Working            bool         `json:"working,omitempty"` // true iff a leased run is actively working on this item
	FailureDisposition string       `json:"failure_disposition,omitempty"`
	Since              time.Time    `json:"since,omitzero"`
	WaitingOn          WaitingOn    `json:"waiting_on"`
	BlockedBy          []string     `json:"blocked_by"`
	MergeWait          *string      `json:"merge_wait,omitempty"` // blocking item title or ID, empty if unknown
	Return             *RoundReturn `json:"return,omitempty"`     // open reason for the present round
}

// TreeProgress is the one progress definition of the Work tree. Scope excludes cancelled items;
// Landed + Running + NeedsHuman + Waiting + Parked == Scope, and Ratio is Landed/Scope.
type TreeProgress struct {
	Scope      int `json:"scope"`
	Landed     int `json:"landed"`
	Running    int `json:"running"`
	NeedsHuman int `json:"needs_human"`
	Waiting    int `json:"waiting"`
	Parked     int `json:"parked"`
	Cancelled  int `json:"cancelled"`
	// Failed counts headline failures within Waiting/Running, excluding scheduled retries
	// and node waits.
	Failed int `json:"failed"`
	// Changed counts the items, cancelled ones included, whose ChangedAt lies within the last day.
	Changed int              `json:"changed,omitempty"`
	Ratio   Reading[float64] `json:"ratio"`
}

// KRState is the L0-computed display state of a Key Result (SPEC §2.6, §5.2 item 1, §14.1).
// First match wins: Closed -> achieved; Paused -> paused; Tree.Scope == 0 -> no_work;
// Tree.Landed == Tree.Scope -> landed_open; else in_progress.
type KRState string

const (
	KRAchieved   KRState = "achieved"
	KRPaused     KRState = "paused"
	KRInProgress KRState = "in_progress"
	KRLandedOpen KRState = "landed_open"
	KRNoWork     KRState = "no_work"
)

// TreeOutcome tallies a lane's Key Results by KRState (SPEC §5.2 item 2): the five counts sum to KRs.
type TreeOutcome struct {
	KRs        int `json:"krs"`
	Achieved   int `json:"achieved"`
	LandedOpen int `json:"landed_open"`
	InProgress int `json:"in_progress"`
	NoWork     int `json:"no_work"`
	Paused     int `json:"paused"`
}

// PipelineStage names one step of the delivery pipeline a dossier moves through. Requirement,
// Design, and Feedback are early/late stages shown only when they happened (SPEC §14.1): the
// six fixed stages always apply, these three are emitted only with evidence behind them.
type PipelineStage string

const (
	StageRequirement PipelineStage = "requirement"
	StageDesign      PipelineStage = "design"
	StageWork        PipelineStage = "work"
	StageVerify      PipelineStage = "verify"
	StageReview      PipelineStage = "review"
	StageAudit       PipelineStage = "audit"
	StageMerge       PipelineStage = "merge"
	StageConfirm     PipelineStage = "confirm"
	StageFeedback    PipelineStage = "feedback"
)

// StageNamePublish names the merge stage of an item that publishes to an external place.
const StageNamePublish = "publish"

// PipelineStatus is where a stage stands. Skipped means the stage did not apply or left no record.
type PipelineStatus string

const (
	PipelinePending      PipelineStatus = "pending"
	PipelineRunning      PipelineStatus = "running"
	PipelinePassed       PipelineStatus = "passed"
	PipelineFailed       PipelineStatus = "failed"
	PipelineSkipped      PipelineStatus = "skipped"
	PipelineFlagged      PipelineStatus = "flagged" // the stage ran and raised findings; it did not fail
	PipelineWaitingHuman PipelineStatus = "waiting_human"
)

// PipelineStep is one stage of a dossier's pipeline: its status, how many times it ran (retries and rework), and
// the latest run behind it. Worker names that run's executor when there is one.
type PipelineStep struct {
	Stage PipelineStage `json:"stage"`
	// Name is what clients call the stage when it differs from Stage (StageNamePublish).
	Name           string         `json:"name,omitempty"`
	Status         PipelineStatus `json:"status"`
	Queued         bool           `json:"queued,omitempty"` // true when a run for this stage is queued without a lease
	Attempts       int            `json:"attempts"`
	RunID          ID             `json:"run_id,omitempty"`
	EndedAt        *time.Time     `json:"ended_at,omitempty"`
	Worker         *BoardWorker   `json:"worker,omitempty"`
	WorkingSeconds *float64       `json:"working_seconds,omitempty"`
	WaitingSeconds *float64       `json:"waiting_seconds,omitempty"`
	SkipReason     string         `json:"skip_reason,omitempty"`
	ReviewDecision Decision       `json:"review_decision,omitempty"`
	// ReviewReason holds the findings of a design review verdict when any. On the Review stage it is
	// the code that says why a small delivery needs a review.
	ReviewReason string `json:"review_reason,omitempty"`
	// DesignBy names who asked for a design step ("supervisor" or "worker").
	DesignBy string `json:"design_by,omitempty"`
	// OtherVendorThan is the author's vendor while the stage's queued run waits for another one (SPEC §4.3).
	OtherVendorThan string `json:"other_vendor_than,omitempty"`
	// Findings counts the audit stage's findings by state; set only when there are any.
	Findings map[FindingState]int `json:"findings,omitempty"`
	// Artifacts are the plan/design artifact hashes behind a Requirement or Design step, oldest first.
	Artifacts []Hash `json:"artifacts,omitempty"`
	// From is the handle of the upstream item the note belongs to, set only when the note behind a
	// Requirement or Design step is not this item's own (SPEC §14.1).
	From string `json:"from,omitempty"`
}

// BoardGroup is the cells of one stage that share a waiting_on (a total, disjoint partition of the stage). Cells
// stays off the wire (json:"-"): it is the same BoardCell already carried once in BoardKR.Rows, and no web or CLI
// reader groups by waiting_on within a stage, so shipping it again per stage only doubled the board payload.
type BoardGroup struct {
	WaitingOn WaitingOn   `json:"waiting_on"`
	Count     int         `json:"count"`
	Cells     []BoardCell `json:"-"`
}

// BoardStage is one KR x lifecycle-state block; every stage of the axis is present, empty ones with Count 0.
type BoardStage struct {
	State  DossierState `json:"state"`
	Count  int          `json:"count"`
	Groups []BoardGroup `json:"groups"`
}

// BoardStageCount is one lifecycle state with its L0 total (fleet axis or objective rollup).
type BoardStageCount struct {
	State DossierState `json:"state"`
	Count int          `json:"count"`
}

// BoardCounts partitions the display scope, including parked items in Queued.
type BoardCounts struct {
	Running int `json:"running"`
	Person  int `json:"person"`
	Blocked int `json:"blocked"`
	Queued  int `json:"queued"`
	Landed  int `json:"landed"`
}

// BoardItem identifies one end of a dependency, even across key results.
type BoardItem struct {
	DossierID     ID     `json:"dossier_id"`
	KRID          ID     `json:"kr_id,omitempty"`
	KRUnavailable string `json:"kr_unavailable,omitempty"`
}

// BoardHold groups the direct dependents of one holding item.
type BoardHold struct {
	From            BoardItem        `json:"from"`
	To              []BoardItem      `json:"to"`
	Count           int              `json:"count"`
	StandingSeconds Reading[float64] `json:"standing_seconds"`
}

// BoardKR is one Key Result row: its Goals progress header and its cells by stage, in axis order.
// Cancelled dossiers are counted in Progress and listed in Rows, but sit in no stage.
type BoardKR struct {
	Counts                   BoardCounts  `json:"counts"`
	LatestRunning            ID           `json:"latest_running,omitempty"`
	LatestRunningUnavailable string       `json:"latest_running_unavailable,omitempty"`
	DifferenceUnavailable    string       `json:"difference_unavailable,omitempty"`
	FoldedHandles            []string     `json:"folded_handles,omitempty"`
	MissingNumbers           int          `json:"missing_numbers,omitempty"`
	Progress                 KRProgress   `json:"progress"`
	Tree                     TreeProgress `json:"tree"`
	// State is the KR's L0-computed display state (SPEC §2.6, §5.2 item 1).
	State  KRState      `json:"state"`
	Stages []BoardStage `json:"stages"`
	// Rows is every dossier of the KR, cancelled included, in handle order: the work-item table's rows.
	Rows []BoardCell `json:"rows"`
}

// BoardLane is one Objective band with its L0 stage rollup and Key Results. Status is L0-computed (K4).
type BoardLane struct {
	Counts                BoardCounts     `json:"counts"`
	DifferenceUnavailable string          `json:"difference_unavailable,omitempty"`
	Objective             Objective       `json:"objective"`
	Status                ObjectiveStatus `json:"status"`
	Progress              TreeProgress    `json:"progress"`
	// Outcome tallies the lane's Key Results by state (SPEC §5.2 item 2).
	Outcome    TreeOutcome       `json:"outcome"`
	Stages     []BoardStageCount `json:"stages"`
	KeyResults []BoardKR         `json:"key_results"`
}

// OverviewStage is one pipeline stage and its open item count in BoardOverview (K4).
type OverviewStage struct {
	Stage PipelineStage `json:"stage"`
	Count int           `json:"count"`
}

// OverviewRow is one row of BoardOverview: either the combined total across open objectives
// (ObjectiveID empty) or one open objective's progress and six-stage open counts.
type OverviewRow struct {
	ObjectiveID ID                    `json:"objective_id,omitempty"`
	Reached     float64               `json:"reached"`
	Target      float64               `json:"target"`
	Stages      map[PipelineStage]int `json:"stages"`
	Peak        *OverviewStage        `json:"peak,omitempty"`
}

// OverviewBlocker names the dependency blocking the most non-terminal items on the board.
type OverviewBlocker struct {
	Handle string `json:"handle"`
	Count  int    `json:"count"`
}

// BoardOverview is the L0-computed plan summary rendered at the top of Work (K4).
type BoardOverview struct {
	All         OverviewRow      `json:"all"`
	Objectives  []OverviewRow    `json:"objectives,omitempty"`
	BehindCount int              `json:"behind_count,omitempty"`
	TopBlocker  *OverviewBlocker `json:"top_blocker,omitempty"`
	AtRisk      []string         `json:"at_risk,omitempty"`
}

// BoardView is the L0-computed Board read contract: the ordered stage axis with fleet totals, then objective -> KR
// -> cells by real lifecycle state (SPEC §1.3 K4). The axis is the lifecycle states that hold cells, never a kind of work.
type BoardView struct {
	ReaderHasItems *bool       `json:"reader_has_items,omitempty"`
	Counts         BoardCounts `json:"counts"`
	Holds          []BoardHold `json:"holds"`
	// Plan sums the open objectives with a known expectation today.
	Plan                  GoalPlan          `json:"plan"`
	ExpectedObjectives    int               `json:"expected_objectives"`
	DifferenceUnavailable string            `json:"difference_unavailable,omitempty"`
	FurthestBehind        ID                `json:"furthest_behind,omitempty"`
	ContractVersion       int               `json:"contract_version"`
	AsOf                  time.Time         `json:"as_of"`
	Stages                []BoardStageCount `json:"stages"`
	Overview              *BoardOverview    `json:"overview,omitempty"`
	// Lanes is every objective as created, whatever its state; closed ones count in no total (SPEC §14.1).
	Lanes            []BoardLane `json:"lanes"`
	ClosedObjectives int         `json:"closed_objectives,omitempty"`
	Unfiled          *BoardLane  `json:"unfiled,omitempty"`
	// Archived is always empty: closed objectives sit in Lanes. The field stays for readers of contract 9.
	Archived []BoardLane    `json:"archived"`
	Status   []StatusLine   `json:"status"`
	People   []PersonStatus `json:"people,omitempty"`
	// Known is the space's current "what holds now" page, nil when empty.
	Known *KnownPage `json:"known,omitempty"`
}

// MetricRatio carries raw counts for rates or priced coverage for cost metrics (SPEC §13.4).
type MetricRatio struct {
	Numerator   int `json:"numerator"`
	Denominator int `json:"denominator"`
}

// MetricReading is one self-describing metric row in EfficiencyView (SPEC §13.1–§13.4, §14.2).
type MetricReading struct {
	Name     string           `json:"name"`
	Category string           `json:"category"` // "primary", "diagnostic", "weight"
	Reading  Reading[float64] `json:"reading"`
	// Prior is the same metric measured over the window of equal length ending where this
	// one starts; unavailable with a reason when that earlier window has no samples (SPEC §5.2 item 7).
	Prior          Reading[float64] `json:"prior"`
	Ratio          *MetricRatio     `json:"ratio,omitempty"`
	SampleSize     int              `json:"sample_size"`
	NamedDossiers  []ID             `json:"named_dossiers,omitempty"`
	ObservationIDs []ID             `json:"observation_ids,omitempty"`
	Evidence       Evidence         `json:"evidence"`
}

// TierPredictability reports actual/expected working time and token distributions per complexity tier (SPEC §13.2).
type TierPredictability struct {
	Tier               ComplexityTier   `json:"tier"`
	SampleSize         int              `json:"sample_size"`
	ExpectedWorkingSec Reading[float64] `json:"expected_working_seconds"`
	MedianWorkingRatio Reading[float64] `json:"median_working_ratio"`
	P95WorkingRatio    Reading[float64] `json:"p95_working_ratio"`
	ExpectedTokens     Reading[float64] `json:"expected_tokens"`
	MedianTokensRatio  Reading[float64] `json:"median_tokens_ratio"`
	P95TokensRatio     Reading[float64] `json:"p95_tokens_ratio"`
	NamedDossiers      []ID             `json:"named_dossiers,omitempty"`
}

// WrongShare is the share of reviewed confirmed items that a reviewer of another vendor judges
// wrong, with its 95 percent Wilson interval (SPEC §5.6). Dismissed counts the wrong items whose
// finding the L3 dismissed; it is never subtracted from Wrong.
type WrongShare struct {
	Reviewed      int              `json:"reviewed"`
	Wrong         int              `json:"wrong"`
	Dismissed     int              `json:"dismissed"`
	Share         Reading[float64] `json:"share"`
	Low           *float64         `json:"low,omitempty"`
	High          *float64         `json:"high,omitempty"`
	NamedDossiers []ID             `json:"named_dossiers,omitempty"`
	Evidence      Evidence         `json:"evidence"`
}

// AuditHealthReading ALWAYS pairs precision with catch rate, finding density, and the blind-sample wrong share (SPEC §5.3, §5.5–§5.7, §13.2).
type AuditHealthReading struct {
	Precision               MetricReading    `json:"precision"`
	CatchRate               MetricReading    `json:"catch_rate"`
	FindingsPer100Dossiers  Reading[float64] `json:"findings_per_100_dossiers"`
	BlindSampleMissRate     MetricReading    `json:"blind_sample_miss_rate"`
	WrongShare              WrongShare       `json:"wrong_share"`
	L3ProvisionalDismissals int              `json:"l3_provisional_dismissals"`
	HumanVerbatimDismissals int              `json:"human_verbatim_dismissals"`
	UndecidedFindings       int              `json:"undecided_findings"`
}

// MetaOverheadTotals carries the two raw dollar sums meta_overhead_share's headline value is
// computed from: the window's total settled run cost, and the meta-cost portion of it (SPEC
// §13.3). A per-Objective breakdown built against these two numbers — rather than re-summing its
// own rows into a second, different total — shares the headline's one denominator, so its parts
// sum back to the headline exactly instead of drifting from it (K4).
type MetaOverheadTotals struct {
	SettledUSD float64 `json:"settled_usd"`
	MetaUSD    float64 `json:"meta_usd"`
	Basis      *Basis  `json:"basis,omitempty"`
	Note       string  `json:"note,omitempty"`
}

// DossierCostRow reports per-dossier attributable cost alongside fleet cost per confirmed dossier (SPEC §13.1).
type DossierCostRow struct {
	DossierID ID               `json:"dossier_id"`
	Handle    string           `json:"handle"`
	Title     string           `json:"title"` // the display title; never goal text
	State     DossierState     `json:"state"`
	CostUSD   Reading[float64] `json:"cost_usd"`
	MetaUSD   Reading[float64] `json:"meta_usd"`
	RunCount  int              `json:"run_count"`
}

// ProfileWorkType reports completed-run measurements for one kind of work.
type ProfileWorkType struct {
	Worker                    bool             `json:"worker,omitempty"`
	Complexity                ComplexityTier   `json:"complexity,omitempty"`
	WorkType                  string           `json:"work_type"`
	Runs                      int              `json:"runs"`
	SuccessRate               Reading[float64] `json:"success_rate"`
	ReworkRate                Reading[float64] `json:"rework_rate"`
	MedianDispatchToConfirmed Reading[float64] `json:"median_dispatch_to_confirmed_seconds"`
	Cost                      Reading[float64] `json:"cost_usd"`
}

type ModelProfile struct {
	DeclaredCostShare Reading[float64]  `json:"declared_cost_share"`
	Runtime           string            `json:"runtime"`
	Model             string            `json:"model"`
	Effort            string            `json:"effort,omitempty"`
	Runs              int               `json:"runs"`
	ByWorkType        []ProfileWorkType `json:"by_work_type"`
}

// ModelUseRow summarizes token and cost usage for one (runtime, model, effort, role)
// in the Efficiency view window (SPEC §14.1).
type ModelUseRow struct {
	Runtime            string           `json:"runtime"`
	Model              string           `json:"model"`
	Effort             string           `json:"effort,omitempty"`
	Role               RunRole          `json:"role"`
	Runs               int              `json:"runs"`
	Tokens             Reading[float64] `json:"tokens"`
	RuntimeTokenShare  Reading[float64] `json:"runtime_token_share"`
	FirstPassRate      Reading[float64] `json:"first_pass_rate"`
	TokensPerConfirmed Reading[float64] `json:"tokens_per_confirmed"`
	CostPerConfirmed   Reading[float64] `json:"cost_per_confirmed"`
}

type PoolProfileHeadline struct {
	Model                     string           `json:"model"`
	Effort                    string           `json:"effort,omitempty"`
	SuccessRate               Reading[float64] `json:"success_rate"`
	MedianDispatchToConfirmed Reading[float64] `json:"median_dispatch_to_confirmed_seconds"`
}

// ActionCounts counts routine actions in the efficiency window by kind and source (SPEC §13).
type ActionCounts struct {
	Kind       string `json:"kind"`
	Supervisor int    `json:"supervisor"`
	L2         int    `json:"l2"`
	Rules      int    `json:"rules"`
}

type ItemElapsedPart struct {
	Name          string  `json:"name"`
	MedianSeconds float64 `json:"median_seconds"`
	TotalSeconds  float64 `json:"total_seconds"`
}

// ItemElapsedWindow counts first confirmations, including items without a recorded worker start.
// Durations use only the items with a recorded start.
type ItemElapsedWindow struct {
	Confirmed     int               `json:"confirmed"`
	Measured      int               `json:"measured"`
	MedianSeconds Reading[float64]  `json:"median_seconds"`
	P90Seconds    Reading[float64]  `json:"p90_seconds"`
	Parts         []ItemElapsedPart `json:"parts,omitempty"`
}

type ItemElapsed struct {
	Current          ItemElapsedWindow  `json:"current"`
	Prior            *ItemElapsedWindow `json:"prior,omitempty"`
	PriorUnavailable string             `json:"prior_unavailable,omitempty"`
}

type LandingToConfirmation struct {
	MedianSeconds Reading[float64] `json:"median_seconds"`
	Confirmed     int              `json:"confirmed"`
	Pending       int              `json:"pending"`
}

// EfficiencyView is the L0-computed Efficiency read contract for CLI and web SPA (SPEC §1.3 K4, §13, §14.1–§14.2).
type EfficiencyView struct {
	LandingToConfirmation *LandingToConfirmation `json:"landing_to_confirmation,omitempty"`
	ItemElapsed           *ItemElapsed           `json:"item_elapsed,omitempty"`
	TokenReport           *TokenReport           `json:"token_report,omitempty"`
	CheckTimings          *CheckTimings          `json:"check_timings,omitempty"`
	Actions               []ActionCounts         `json:"actions,omitempty"`
	ContractVersion       int                    `json:"contract_version"`
	MetricDefVer          int                    `json:"metric_def_ver"`
	AsOf                  time.Time              `json:"as_of"`
	Window                TimeRange              `json:"window"`
	// TokenWaste is the detector reading at AsOf, independent of the selected report window.
	TokenWaste        []TokenWasteShare  `json:"token_waste,omitempty"`
	TokenWasteChanges []TokenWasteChange `json:"token_waste_changes,omitempty"`
	// HistorySince is the earliest dossier in the ledger, nil when there are none yet. Windows
	// reaching further back than this see no more data than one ending here: the UI uses it to
	// explain identical readings across windows rather than let them look stuck (SPEC §5.2 item 7).
	HistorySince     *time.Time           `json:"history_since,omitempty"`
	ConfirmedByBasis map[ConfirmBasis]int `json:"confirmed_by_basis"`
	ReopenedCount    int                  `json:"reopened_count,omitempty"`
	Primary          []MetricReading      `json:"primary"`
	Diagnostic       []MetricReading      `json:"diagnostic"`
	Weight           []MetricReading      `json:"weight"`
	Predictability   []TierPredictability `json:"predictability"`
	AuditHealth      AuditHealthReading   `json:"audit_health"`
	// DossierCosts carries the costliest dossiers in the window first, capped for the first-screen
	// payload (SPEC §13.1); DossierCostsTotal names how many the window actually has and whether
	// the cap dropped any (K7: the drop is named, not silent). A dropped dossier's own cost is
	// still available from its own detail view.
	DossierCosts      []DossierCostRow `json:"dossier_costs"`
	DossierCostsTotal ListCount        `json:"dossier_costs_total"`
	// MetaOverheadTotals is nil only when meta_overhead_share itself has nothing settled to report (K7).
	MetaOverheadTotals *MetaOverheadTotals `json:"meta_overhead_totals,omitempty"`
	// SharedSupervisorCost is hosted supervisor spending in the window not tied to one item.
	// It is shared across confirmed items in cost_per_confirmed_dossier and shown on its own too.
	SharedSupervisorCost *Reading[float64]  `json:"shared_supervisor_cost,omitempty"`
	Profiles             []ModelProfile     `json:"profiles"`
	ProfilesTotal        ListCount          `json:"profiles_total"`
	ModelUse             []ModelUseRow      `json:"model_use"`
	Repositories         []RepositoryStatus `json:"repositories"`
	Evidence             Evidence           `json:"evidence"`
	// Stale marks a window served from the at-most-once-per-60s recompute cache (SPEC §13,
	// live-budget requirement 5) while the ledger has since moved past the cursor AsOf was
	// computed at: the numbers are still the last ones L0 computed, just not the very latest.
	Stale bool `json:"stale,omitempty"`
}

// EvolutionView is the L0-computed Evolution read contract for CLI and web SPA (SPEC §1.3 K4, §6, §14.1–§14.2).
type EvolutionView struct {
	ContractVersion  int              `json:"contract_version"`
	AsOf             time.Time        `json:"as_of"`
	ColdStartActive  bool             `json:"cold_start_active"`
	ColdStartUntil   *time.Time       `json:"cold_start_until,omitempty"`
	LearnedRouting   bool             `json:"learned_routing"`
	ActiveRouter     *GenomeVersion   `json:"active_router,omitempty"`
	ActivePolicy     *GenomeVersion   `json:"active_policy,omitempty"`
	RouterTrajectory []GenomeVersion  `json:"router_trajectory"`
	PolicyVersions   []GenomeVersion  `json:"policy_versions"`
	Proposals        []Proposal       `json:"proposals"`
	Comparisons      []RuleComparison `json:"comparisons,omitempty"`
	GlobalRules      []GlobalRule     `json:"global_rules"`
	AntiPatterns     []AntiPattern    `json:"anti_patterns"`
	VerifierScripts  []VerifierScript `json:"verifier_scripts"`
	AuditLenses      []Lens           `json:"audit_lenses"`
	ForbiddenZone    []string         `json:"forbidden_zone"`
	Evidence         Evidence         `json:"evidence"`

	// ProposalBlockers gives each in-flight proposal one plain-language reason it is not
	// promoting right now, keyed by proposal id (terminal proposals are omitted). TopBlockers
	// rolls those reasons up across proposals, most common first, so a stalled evolution loop
	// is visible at a glance rather than reconstructed from scattered stage reports.
	ProposalBlockers map[ID]string  `json:"proposal_blockers,omitempty"`
	TopBlockers      []BlockerTally `json:"top_blockers,omitempty"`

	TrackStatus map[GenomeTrack]string `json:"track_status,omitempty"`
}

// BlockerTally counts how many in-flight proposals share one blocking reason (SPEC §6.9).
type BlockerTally struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// ReclaimClass names the residue a reclaim candidate belongs to.
type ReclaimClass string

// ReclaimReceipt records where a quarantined item went and how to restore it.
type ReclaimReceipt struct {
	Class         ReclaimClass `json:"class"`
	Ref           string       `json:"ref"`
	SHA256        Hash         `json:"sha256"`
	SizeBytes     int64        `json:"size_bytes"`
	Location      string       `json:"location"`
	Restore       string       `json:"restore"`
	QuarantinedAt time.Time    `json:"quarantined_at"`
	GraceUntil    time.Time    `json:"grace_until"`
}

// WaitNotice is a remark, a transfer or words to the supervisor delivered to the owner's side by WaitInbox (SPEC §7.4).
type WaitNotice struct {
	Kind      string    `json:"kind"` // "remark", "transfer", an Ask event, or "word" or "request" to the supervisor
	DossierID ID        `json:"dossier_id,omitempty"`
	Handle    string    `json:"handle,omitempty"`
	Author    Principal `json:"author"`
	Text      string    `json:"text"`
	At        time.Time `json:"at"`
}

// WaitInboxResult is the outcome of a long-poll on the outbox cursor for items the inbox router
// (InboxGroup's Addressee) would address to Owner: an open Ask, a P0/P1 finding or alert, a
// remark or transfer on an item they own, or, when the request named a dossier, that dossier
// once its state changes (SPEC §7.4, §14.1). Cursor is the next value to pass back; the cursor
// itself stays client-side. TimedOut means nothing matched before the caller's context ended.
type WaitInboxResult struct {
	ContractVersion int            `json:"contract_version"`
	AsOf            time.Time      `json:"as_of"`
	Owner           ID             `json:"owner"`
	Cursor          int64          `json:"cursor"`
	TimedOut        bool           `json:"timed_out"`
	HasMore         bool           `json:"has_more"` // Additional outbox rows follow Cursor.
	Count           int            `json:"count"`    // Number of items returned in this response.
	Asks            []Ask          `json:"asks,omitempty"`
	Alerts          []Alert        `json:"alerts,omitempty"`
	Findings        []AuditFinding `json:"findings,omitempty"`
	Notices         []WaitNotice   `json:"notices,omitempty"`
	Dossier         *Dossier       `json:"dossier,omitempty"`
	Status          []StatusLine   `json:"status,omitempty"`  // the lines of the status for what matched
	Events          []ID           `json:"events,omitempty"`  // items of Status with news that no Ask, alert, finding or notice here tells
	Summary         []string       `json:"summary,omitempty"` // at most 40 lines computed by L0
	Open            []StatusLine   `json:"open,omitempty"`    // all that is open and needs a decision, also what Status has
}
