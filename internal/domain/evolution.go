package domain

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// GenomeTrack identifies one of the two decoupled harness-genome tracks (SPEC §6.1).
type GenomeTrack string

const (
	TrackRouterState GenomeTrack = "router_state"
	TrackPolicyPack  GenomeTrack = "policy_pack"
)

// EvolutionLayer names the part of the system a proposal changes (SPEC §6.3).
type EvolutionLayer string

const (
	LayerRouting EvolutionLayer = "routing"
	LayerPolicy  EvolutionLayer = "policy"
	LayerAudit   EvolutionLayer = "audit"
)

// Valid reports whether l is one of the three evolution isolation layers (SPEC §6.5).
func (l EvolutionLayer) Valid() bool {
	return l == LayerRouting || l == LayerPolicy || l == LayerAudit
}

// LadderRung orders harness changes from lowest to highest weight (SPEC §6.9).
type LadderRung int

const (
	LadderProbe       LadderRung = 1 // Deterministic script or probe (zero tokens).
	LadderRouting     LadderRung = 2 // Routing adjustment.
	LadderAntiPattern LadderRung = 3 // Anti-pattern injected only for matching repo/stack tags.
	LadderGlobalRule  LadderRung = 4 // Global rule (hard cap <= 15, one-in-one-out).
)

// Valid reports whether r is a defined rung in the minimum-weight ladder (SPEC §6.9).
func (r LadderRung) Valid() bool {
	return r >= LadderProbe && r <= LadderGlobalRule
}

// ProposalState tracks a slow-track evolution proposal (SPEC §6.3–§6.8).
// There is intentionally no "defer" state (SPEC §6.3).
type ProposalState string

const (
	ProposalDraft            ProposalState = "draft"
	ProposalAwaitingApproval ProposalState = "awaiting_approval"
	ProposalPromoted         ProposalState = "promoted"
	ProposalRejected         ProposalState = "rejected"
	ProposalExpired          ProposalState = "expired"
)

type RuleState string

const (
	RuleActive          RuleState = "active"
	RuleComparing       RuleState = "comparing"
	RulePendingApproval RuleState = "pending_approval"
	RuleStopped         RuleState = "stopped"
)

// RouterArmState stores the exponentially decayed Beta posterior for one (runtime, model,
// effort, bucket) arm (SPEC §4.3, §6.1, evaluation requirement 3). Effort is empty for a run
// dispatched with no declared effort (unchanged meaning from before this key grew a fourth part).
type RouterArmState struct {
	Runtime       string    `json:"runtime"`
	Model         string    `json:"model"`
	Effort        string    `json:"effort,omitempty"`
	Bucket        string    `json:"bucket"`
	Alpha         float64   `json:"alpha"`
	Beta          float64   `json:"beta"`
	Runs          int       `json:"runs"`
	Weight        float64   `json:"weight"`
	LastUpdatedAt time.Time `json:"last_updated_at"`
}

// ReviewerWeight calibrates cross-vendor reviewer/auditor pairing preference (SPEC §4.3, §6.1).
type ReviewerWeight struct {
	WorkerRuntime   string  `json:"worker_runtime"`
	ReviewerRuntime string  `json:"reviewer_runtime"`
	Weight          float64 `json:"weight"`
	Runs            int     `json:"runs"`
}

// RouterStatePayload is the versioned fast-track genome state (SPEC §4.3, §6.1, §6.7–§6.8).
type RouterStatePayload struct {
	ExplorationShare      float64          `json:"exploration_share"`
	HalfLifeDays          float64          `json:"half_life_days"`
	MinRunsForAutoRouting int              `json:"min_runs_for_auto_routing"`
	StepCapPerHour        float64          `json:"step_cap_per_hour"`
	Arms                  []RouterArmState `json:"arms"`
	ReviewerWeights       []ReviewerWeight `json:"reviewer_weights"`
}

// Lens defines one review or process-audit evaluation lens in a policy pack (SPEC §5.2, §5.7, §6.1).
// Tags names the failure pattern(s) the lens targets; an empty Tags still renders in every live
// brief for its role (unscoped), but only a tag that intersects an eval case's pattern tags lets
// the lens count as covering that case in offline replay (SPEC §6.3, §6.4).
type Lens struct {
	ID               ID            `json:"id"`
	Name             string        `json:"name"`
	Kind             string        `json:"kind"` // "review" or "audit"
	Category         AuditCategory `json:"category,omitempty"`
	Prompt           string        `json:"prompt"`
	Tags             []string      `json:"tags,omitempty"`
	Active           bool          `json:"active"`
	ValidatedAt      *time.Time    `json:"validated_at,omitempty"`
	Author           Principal     `json:"author,omitempty"`
	Reason           string        `json:"reason,omitempty"`
	Version          int64         `json:"version,omitempty"`
	State            RuleState     `json:"state,omitempty"`
	SourceProposalID *ID           `json:"source_proposal_id,omitempty"`
	AddedAt          time.Time     `json:"added_at,omitempty"`
}

// AntiPattern is a ladder-rung-3 instruction injected only when repo/stack tags match (SPEC §6.1, §6.9).
type AntiPattern struct {
	ID               ID         `json:"id"`
	Tags             []string   `json:"tags"`
	Text             string     `json:"text"`
	Author           Principal  `json:"author,omitempty"`
	Reason           string     `json:"reason,omitempty"`
	Version          int64      `json:"version,omitempty"`
	State            RuleState  `json:"state,omitempty"`
	SourceProposalID *ID        `json:"source_proposal_id,omitempty"`
	AddedAt          time.Time  `json:"added_at"`
	MatchCount       int        `json:"match_count"`
	LastMatchedAt    *time.Time `json:"last_matched_at,omitempty"`
}

// GlobalRule is a ladder-rung-4 policy rule subject to the hard cap of 15 and 30-day retirement (SPEC §6.1, §6.9, §15).
type GlobalRule struct {
	ID   ID     `json:"id"`
	Text string `json:"text"`
	// Role names the readers, comma-separated when several; empty means every run.
	Role   RunRole   `json:"role,omitempty"`
	Author Principal `json:"author,omitempty"`
	// AuthorRuntime is the runtime of a model author; empty when unknown.
	AuthorRuntime string `json:"author_runtime,omitempty"`
	// Relay names the person whose rule this is, with the verified message when a supervisor wrote it.
	Relay *MessageRelay `json:"relay,omitempty"`
	// Stricter records the supervisor's statement that the rule loosens no review.
	Stricter          bool       `json:"stricter,omitempty"`
	Reason            string     `json:"reason,omitempty"`
	Version           int64      `json:"version,omitempty"`
	State             RuleState  `json:"state,omitempty"`
	ReplacesRuleID    *ID        `json:"replaces_rule_id,omitempty"`
	SourceProposalID  *ID        `json:"source_proposal_id,omitempty"`
	AddedAt           time.Time  `json:"added_at"`
	HitCount          int        `json:"hit_count"`
	LastMatchedAt     *time.Time `json:"last_matched_at,omitempty"`
	DeletionCandidate bool       `json:"deletion_candidate,omitempty"`
}

type ComparisonHalf struct {
	Items             int              `json:"items"`
	ComparedItems     int              `json:"compared_items"`
	FirstPassRate     Reading[float64] `json:"first_pass_rate"`
	TokensPerClosed   Reading[float64] `json:"tokens_per_closed"`
	PostMergeProblems Reading[float64] `json:"post_merge_problems"`
	// NotFollowed counts the items whose brief carried the wording and that did not follow it.
	NotFollowed int `json:"not_followed,omitempty"`
}

// ComparisonWording is the kind of a comparison of two wordings of a person's rule.
const ComparisonWording = "wording"

type RuleComparison struct {
	ChangeID       ID               `json:"change_id"`
	Person         ID               `json:"person,omitempty"` // whose rule has two wordings
	Kind           string           `json:"kind,omitempty"`
	Text           string           `json:"text,omitempty"`
	With           ComparisonHalf   `json:"with"`
	Without        ComparisonHalf   `json:"without"`
	Verdict        string           `json:"verdict"`
	Summary        string           `json:"summary"`
	DetectableDiff Reading[float64] `json:"detectable_diff"`
	Concurrent     []ID             `json:"concurrent,omitempty"`
	WindowEndsAt   time.Time        `json:"window_ends_at,omitempty"`
	StoppedAt      *time.Time       `json:"stopped_at,omitempty"`
}

// ReaderSupervisor is the reader of rules that stand in the L3 brief; no run has this role.
const ReaderSupervisor RunRole = "supervisor"

// ReadBy reports whether role is among the rule's readers.
func (r GlobalRule) ReadBy(role RunRole) bool {
	if r.Role == "" {
		return role != ReaderSupervisor
	}
	return slices.Contains(strings.Split(string(r.Role), ","), string(role))
}

// Person returns whose rule this is, or "" for a rule of a supervisor or of the system.
func (r GlobalRule) Person() ID {
	if r.Relay == nil {
		return ""
	}
	return r.Relay.OnBehalfOf
}

// The two cases of a repeated correction (SPEC §6.5).
const (
	RuleNotReached  = "not_reached"
	RuleNotFollowed = "not_followed"
)

// RuleRepeats counts how often persons said a rule.
type RuleRepeats struct {
	TimesSaid   int        `json:"times_said,omitempty"`
	LastSaidAt  *time.Time `json:"last_said_at,omitempty"`
	NotReached  int        `json:"not_reached,omitempty"`
	NotFollowed int        `json:"not_followed,omitempty"`
}

func (r RuleRepeats) String() string {
	if r.TimesSaid == 0 || r.LastSaidAt == nil {
		return ""
	}
	return fmt.Sprintf("said %dx, last %s, not reached %d, not followed %d",
		r.TimesSaid, r.LastSaidAt.UTC().Format(time.DateOnly), r.NotReached, r.NotFollowed)
}

// RuleUse is how often a rule was said again for the items that carried it.
type RuleUse struct {
	Repeated int `json:"repeated"`
	Items    int `json:"items"`
}

// RuleMeasure measures a rule of a person: its repetitions before and since its last change.
type RuleMeasure struct {
	ChangedAt *time.Time `json:"changed_at,omitempty"`
	Before    RuleUse    `json:"before"`
	Since     RuleUse    `json:"since"`
}

func (m RuleMeasure) String() string {
	use := func(u RuleUse) string {
		if m.Before.Items+m.Since.Items == 0 { // a rule for supervisors has no items
			return fmt.Sprintf("%dx", u.Repeated)
		}
		return fmt.Sprintf("%dx in %d items", u.Repeated, u.Items)
	}
	if m.ChangedAt == nil {
		return "repeated " + use(m.Since)
	}
	return fmt.Sprintf("repeated %s since the change of %s, before %s", use(m.Since), m.ChangedAt.UTC().Format(time.DateOnly), use(m.Before))
}

type RuleSummary struct {
	Kind         string     `json:"kind,omitempty"`
	Rule         GlobalRule `json:"rule"`
	Items        int        `json:"items"`
	ControlItems int        `json:"control_items,omitempty"`
	Wait         string     `json:"wait,omitempty"` // why a pending rule has no reviewer yet
	RuleRepeats
	Measure    *RuleMeasure    `json:"measure,omitempty"`
	Comparison *RuleComparison `json:"comparison,omitempty"`
}

// RuleRepetition is one recorded repetition: its case and the rule with its new counts.
type RuleRepetition struct {
	Case string      `json:"case"`
	Rule RuleSummary `json:"rule"`
	// Widening is the proposal that would let the rule reach items like this one.
	Widening *Proposal `json:"widening,omitempty"`
}

// VerifierScript is a ladder-rung-1 zero-token deterministic check specification (SPEC §6.1, §6.9).
type VerifierScript struct {
	ID               ID        `json:"id"`
	Name             string    `json:"name"`
	Tags             []string  `json:"tags"`
	Spec             string    `json:"spec"`
	RuleID           *ID       `json:"rule_id,omitempty"` // the rule whose violations it finds
	SourceProposalID *ID       `json:"source_proposal_id,omitempty"`
	AddedAt          time.Time `json:"added_at"`
}

// PolicyThresholds holds only non-forbidden policy-pack parameters (SPEC Appendix A "Pol" rows, §6.10).
// Forbidden-zone thresholds (visibility, audit triggers, budgets, metric definitions) MUST NOT appear here.
type PolicyThresholds struct {
	AutoParkDays              int     `json:"auto_park_days,omitempty"`
	L2WakesPerDossierRev      int     `json:"l2_wakes_per_dossier_rev,omitempty"`
	L2ContextCapTokens        int     `json:"l2_context_cap_tokens,omitempty"`
	CapabilityHalfLifeDays    float64 `json:"capability_half_life_days,omitempty"`
	MinRunsForAutoRouting     int     `json:"min_runs_for_auto_routing,omitempty"`
	RouterStepCap             float64 `json:"router_step_cap,omitempty"`
	RouterRollbackMultiplier  float64 `json:"router_rollback_multiplier,omitempty"`
	ReviewRoundsMax           int     `json:"review_rounds_max,omitempty"`
	ReworkEscalationThreshold int     `json:"rework_escalation_threshold,omitempty"`
	ProposalMinOccurrences    int     `json:"proposal_min_occurrences,omitempty"`
	ProposalMinDossiers       int     `json:"proposal_min_dossiers,omitempty"`
	RuleProposalMinConfirmed  int     `json:"rule_proposal_min_confirmed,omitempty"`
	ProposalWeeklyCap         int     `json:"proposal_weekly_cap,omitempty"`
	ProposalExpiryDays        int     `json:"proposal_expiry_days,omitempty"`
	RuleExpiryDays            int     `json:"rule_expiry_days,omitempty"`
}

// PolicyPackPayload is the versioned slow-track genome configuration pinned per dossier (SPEC §6.1, §6.6, §6.9).
type PolicyPackPayload struct {
	BriefTemplates  map[RunRole]string `json:"brief_templates"`
	ReviewLenses    []Lens             `json:"review_lenses"`
	AuditLenses     []Lens             `json:"audit_lenses"`
	AntiPatterns    []AntiPattern      `json:"anti_patterns"`
	GlobalRules     []GlobalRule       `json:"global_rules"`
	VerifierScripts []VerifierScript   `json:"verifier_scripts"`
	Thresholds      PolicyThresholds   `json:"thresholds"`
	Autonomy        AutonomyPolicy     `json:"autonomy"`
}

// GenomeVersion is one immutable version in the team's dual-track genome lineage (SPEC §6.1).
type GenomeVersion struct {
	Track          GenomeTrack     `json:"track"`
	Version        int64           `json:"ver"`
	Label          string          `json:"label"`
	SHA256         Hash            `json:"sha256"`
	ParentVer      *int64          `json:"parent_ver,omitempty"`
	CreatedBy      Principal       `json:"created_by"`
	ProposalID     *ID             `json:"proposal_id,omitempty"`
	Layer          *EvolutionLayer `json:"layer,omitempty"`
	Active         bool            `json:"active"`
	RolledBackFrom *int64          `json:"rolled_back_from,omitempty"`
	DiffJSON       string          `json:"diff_json"`
	PayloadJSON    string          `json:"payload_json"`
	CreatedAt      time.Time       `json:"created_at"`
}

// RouterWeightAdjustment nudges exactly one router_state arm or reviewer-pair weight to its
// requested value. Unlike RouterOverrides (a full-payload replace for direct human override),
// promotion merges this into the current router_state and leaves every other arm, reviewer
// weight, and tuning field untouched (SPEC §6.7). Set either (Bucket, Runtime, Model) for a
// routing arm or (WorkerRuntime, ReviewerRuntime) for a reviewer pair, never both.
type RouterWeightAdjustment struct {
	Bucket          string  `json:"bucket,omitempty"`
	Runtime         string  `json:"runtime,omitempty"`
	Model           string  `json:"model,omitempty"`
	WorkerRuntime   string  `json:"worker_runtime,omitempty"`
	ReviewerRuntime string  `json:"reviewer_runtime,omitempty"`
	Weight          float64 `json:"weight"`
}

// PolicyDiff describes the structured candidate change carried by a proposal (SPEC §6.1, §6.3, §6.9–§6.10).
// TargetFields enumerates every configuration key touched so the forbidden-zone guard can reject violations before application.
type PolicyDiff struct {
	Reason                  string                   `json:"reason,omitempty"`
	RuleID                  *ID                      `json:"rule_id,omitempty"` // the repeated rule this change answers; set by L0
	TargetFields            []string                 `json:"target_fields,omitempty"`
	AddVerifierScripts      []VerifierScript         `json:"add_verifier_scripts,omitempty"`
	RemoveVerifierIDs       []ID                     `json:"remove_verifier_ids,omitempty"`
	AddAntiPatterns         []AntiPattern            `json:"add_anti_patterns,omitempty"`
	RemoveAntiPatternIDs    []ID                     `json:"remove_anti_pattern_ids,omitempty"`
	AddGlobalRules          []GlobalRule             `json:"add_global_rules,omitempty"`
	RemoveGlobalRuleIDs     []ID                     `json:"remove_global_rule_ids,omitempty"`
	UpsertLenses            []Lens                   `json:"upsert_lenses,omitempty"`
	RemoveLensIDs           []ID                     `json:"remove_lens_ids,omitempty"`
	BriefTemplates          map[RunRole]string       `json:"brief_templates,omitempty"`
	Thresholds              *PolicyThresholds        `json:"thresholds,omitempty"`
	Autonomy                *AutonomyPolicy          `json:"autonomy,omitempty"` // full replacement
	RouterOverrides         *RouterStatePayload      `json:"router_overrides,omitempty"`
	RouterWeightAdjustments []RouterWeightAdjustment `json:"router_weight_adjustments,omitempty"`
}

// VerifierOnly reports a change limited to standalone verifier scripts.
func (d PolicyDiff) VerifierOnly() bool {
	return len(d.AddVerifierScripts)+len(d.RemoveVerifierIDs) > 0 && d.RuleID == nil &&
		len(d.AddAntiPatterns)+len(d.RemoveAntiPatternIDs)+len(d.AddGlobalRules)+len(d.RemoveGlobalRuleIDs)+
			len(d.UpsertLenses)+len(d.RemoveLensIDs)+len(d.BriefTemplates)+len(d.RouterWeightAdjustments) == 0 &&
		d.Thresholds == nil && d.Autonomy == nil && d.RouterOverrides == nil
}

// ManualVerifierImport is the recorded decision for a verifier-only operator import.
const ManualVerifierImport = "manual_verifier_import"

// ReplayReport summarizes stage-1 offline replay against the human-curated evaluation set (SPEC §6.4).
type ReplayReport struct {
	TotalCases         int                      `json:"total_cases"`
	BaselineBlocked    int                      `json:"baseline_blocked"`
	CandidateBlocked   int                      `json:"candidate_blocked"`
	FalsePositives     int                      `json:"false_positives"`
	NamedCasesImproved []ID                     `json:"named_cases_improved"`
	NamedCasesRegress  []ID                     `json:"named_cases_regressed"`
	CoverageEvidence   []ReplayCoverageEvidence `json:"coverage_evidence,omitempty"`
	Passed             bool                     `json:"passed"`
	Summary            string                   `json:"summary"`
	EvaluatedAt        time.Time                `json:"evaluated_at"`
}

// ReplayCoverageEvidence names the guardrail and matching pattern tag that made a named case
// count as improved, so an L3 approver can see why replay credited the case (SPEC §6.3, §6.4).
type ReplayCoverageEvidence struct {
	CaseID      ID     `json:"case_id"`
	GuardrailID ID     `json:"guardrail_id"`
	Tag         string `json:"tag"`
}

// ShadowReport summarizes stage-2 paired shadow runs on identical dossiers (SPEC §6.4).
type ShadowReport struct {
	DeviatedPairs       int              `json:"deviated_pairs,omitempty"`
	UnavailablePairs    int              `json:"unavailable_pairs,omitempty"`
	PairedCount         int              `json:"paired_count"`
	BaselineFirstPass   int              `json:"baseline_first_pass"`
	CandidateFirstPass  int              `json:"candidate_first_pass"`
	BaselineMeanCost    Reading[float64] `json:"baseline_mean_cost"`
	CandidateMeanCost   Reading[float64] `json:"candidate_mean_cost"`
	BaselineBlockingP01 int              `json:"baseline_blocking_p0_p1"`
	CandidateBlocking01 int              `json:"candidate_blocking_p0_p1"`
	Passed              bool             `json:"passed"`
	Summary             string           `json:"summary"`
	EvaluatedAt         time.Time        `json:"evaluated_at"`
}

// Proposal tracks one signal-triggered candidate harness change (SPEC §6.3–§6.9).
type Proposal struct {
	ID                ID             `json:"id"`
	Track             GenomeTrack    `json:"track"`
	Layer             EvolutionLayer `json:"layer"`
	LadderRung        LadderRung     `json:"ladder_rung"`
	SkipJustification string         `json:"skip_justification,omitempty"`
	Title             string         `json:"title"`
	Diff              PolicyDiff     `json:"diff"`
	NamedFailures     []ID           `json:"named_failures"`
	ReplaceRuleID     *ID            `json:"replace_rule_id,omitempty"`
	DeletesRuleID     *ID            `json:"deletes_rule_id,omitempty"`
	ProposerRunID     *ID            `json:"proposer_run_id,omitempty"`
	CreatedBy         Principal      `json:"created_by"`
	BaseGenomeVer     int64          `json:"base_genome_ver"`
	PromotedGenomeVer *int64         `json:"promoted_genome_ver,omitempty"`
	ReplayReport      *ReplayReport  `json:"replay_report,omitempty"`
	ShadowReport      *ShadowReport  `json:"shadow_report,omitempty"`
	State             ProposalState  `json:"state"`
	DecisionReason    string         `json:"decision_reason,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	ExpiresAt         time.Time      `json:"expires_at,omitzero"`
	UpdatedAt         time.Time      `json:"updated_at"`
}

// ShadowObservation records one paired baseline-vs-shadow execution measurement on the same dossier (SPEC §6.4).
type ShadowObservation struct {
	ID                      ID            `json:"id"`
	ProposalID              ID            `json:"proposal_id"`
	DossierID               ID            `json:"dossier_id"`
	BaselineRunID           ID            `json:"baseline_run_id"`
	InstructionPinDeviation Reading[bool] `json:"instruction_pin_deviation"`
	ShadowRunID             ID            `json:"shadow_run_id"`
	BaselineFirstPass       bool          `json:"baseline_first_pass"`
	ShadowFirstPass         bool          `json:"shadow_first_pass"`
	BaselineCost            *float64      `json:"baseline_cost,omitempty"`
	ShadowCost              *float64      `json:"shadow_cost,omitempty"`
	BaselineBlockingP0P1    int           `json:"baseline_blocking_p0_p1"`
	ShadowBlockingP0P1      int           `json:"shadow_blocking_p0_p1"`
	RecordedAt              time.Time     `json:"recorded_at"`
}

// ForbiddenZoneTargets lists the protected configuration families that automated processes MUST NOT modify (SPEC §6.10).
var ForbiddenZoneTargets = []string{
	"metric_definitions",
	"metric_def_ver",
	"failure_taxonomy",
	"hit_definition",
	"eval_sets",
	"eval_cases",
	"visibility_thresholds",
	"ask_thresholds",
	"ask_deadlines",
	"detector_thresholds",
	"inbox_tier_rules",
	"audit_triggers",
	"finding_cooldown",
	"finding_caps",
	"blind_sample_rate",
	"budget_caps",
	"meta_overhead_cap",
	"max_global_rules",
	"non_inferiority_margins",
	"autonomy_envelope",
	"autonomy_taxonomy",
	"acceptance",
	"permissions",
}

// IsForbiddenZoneTarget reports whether field names or sits under a human-only forbidden zone (SPEC §6.10).
func IsForbiddenZoneTarget(field string) bool {
	norm := strings.ToLower(strings.TrimSpace(field))
	if norm == "" {
		return false
	}
	if slices.Contains(ForbiddenZoneTargets, norm) {
		return true
	}
	for _, prefix := range ForbiddenZoneTargets {
		if strings.HasPrefix(norm, prefix+".") || strings.HasPrefix(norm, prefix+":") || strings.HasPrefix(norm, prefix+"/") {
			return true
		}
	}
	return false
}
