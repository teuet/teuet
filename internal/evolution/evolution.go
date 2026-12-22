// Package evolution implements the harness self-improvement funnel: signal aggregation,
// recurrence-triggered proposal generation and throttling, offline replay, paired shadow runs,
// isolated online canary experiments with cluster-stratified assignment, intention-to-treat (ITT)
// analysis, always-valid sequential non-inferiority (mixture SPRT), and human approval gating
// (SPEC §6.2–§6.7, §7.5).
// It never calls a model (SPEC §1.3 K2); proposer runs execute out of process via plugin.Runtime.
package evolution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

// Evolution signal, throttling, canary, and sequential-test defaults (SPEC §6.3–§6.6, §7.5, Appendix A).
const (
	ProposalMinOccurrences     = 3
	ProposalMinDossiers        = 2
	RuleProposalMinConfirmed   = 50
	ProposalWeeklyCap          = 3
	ProposalExpiry             = 14 * 24 * time.Hour
	DefaultCanaryShare         = 0.10
	DefaultObservationWindow   = 14 * 24 * time.Hour
	DefaultDefectMarginPP      = 0.02 // +2 percentage points absolute (forbidden zone, SPEC §6.6, §6.10).
	DefaultCorrectionMarginRel = 0.10 // +10% relative (forbidden zone, SPEC §6.6, §6.10).
	DefaultAlpha               = 0.05 // one-sided alpha (forbidden zone, SPEC §6.6, §6.10).
	RelayedUncheckedWeight     = 0.5  // SPEC §7.5.
)

var (
	// ErrProposalThrottled means weekly proposal cap, recurrence threshold, or 50-confirmed rule gate blocked creation (SPEC §6.3, §6.11).
	ErrProposalThrottled = errors.New("proposal generation throttled")
	ErrDeclarationOwner  = errors.New("declaration approval requires the pool owner")
	// ErrExperimentConflict means an active experiment already occupies the layer or would co-evolve execution and audit (SPEC §6.5).
	ErrExperimentConflict = errors.New("experiment isolation conflict")
	// ErrEvidenceGateUnmet means a proposal has not passed the required evidence funnel before promotion (SPEC §6.4, §6.7).
	ErrEvidenceGateUnmet = errors.New("proposal evidence gate unmet")
)

// SignalKind classifies one evolution input signal (SPEC §6.2).
type SignalKind string

const (
	SignalVerdict          SignalKind = "verdict"
	SignalAIOverturn       SignalKind = "ai_overturn"
	SignalActiveCorrection SignalKind = "active_correction"
	SignalAuditFinding     SignalKind = "audit_finding"
	SignalAuditMiss        SignalKind = "audit_miss"
	SignalAuditFalsePos    SignalKind = "audit_false_positive"
	SignalAttemptFailure   SignalKind = "attempt_failure"
	SignalEscapedDefect    SignalKind = "escaped_defect"
	SignalRouterOverflow   SignalKind = "router_overflow"
)

// SignalCluster groups recurring signals by pattern across dossiers (SPEC §6.2–§6.3).
type SignalCluster struct {
	Kind          SignalKind
	PatternKey    string
	WeightedCount float64
	DossierIDs    []domain.ID
	EvidenceRefs  []string
}

// ProposerTrigger carries a bounded signal-cluster brief to enqueue a proposer run (SPEC §1.4, §6.3, §6.9).
type ProposerTrigger struct {
	Cluster       SignalCluster
	SuggestedRung domain.LadderRung
	DeletesRuleID *domain.ID
	Brief         string
}

// MatchesProposal reports whether the proposal names evidence from this trigger.
// Callers still apply their own eligibility and lifecycle rules.
func (t ProposerTrigger) MatchesProposal(p domain.Proposal) bool {
	if t.DeletesRuleID != nil || p.DeletesRuleID != nil {
		return t.DeletesRuleID != nil && p.DeletesRuleID != nil && *t.DeletesRuleID == *p.DeletesRuleID
	}
	return len(p.NamedFailures) > 0 && !slices.ContainsFunc(p.NamedFailures, func(id domain.ID) bool {
		return !slices.Contains(t.Cluster.DossierIDs, id)
	})
}

// ProposalDraft is a candidate harness change submitted by a proposer run or human (SPEC §6.3, §6.9–§6.10).
type ProposalDraft struct {
	Track             domain.GenomeTrack    `json:"track"`
	Layer             domain.EvolutionLayer `json:"layer"`
	LadderRung        domain.LadderRung     `json:"ladder_rung"`
	SkipJustification string                `json:"skip_justification,omitempty"`
	Title             string                `json:"title"`
	Diff              domain.PolicyDiff     `json:"diff"`
	NamedFailures     []domain.ID           `json:"named_failures"`
	// SourceCitation and SourceDate name the public evidence behind a DeclarationChanges diff
	// (evaluation requirement 4); required only when the diff carries one.
	SourceCitation    string          `json:"source_citation,omitempty"`
	SourceDate        *time.Time      `json:"source_date,omitempty"`
	ReplaceRuleID     *domain.ID      `json:"replace_rule_id,omitempty"`
	DeletesRuleID     *domain.ID      `json:"deletes_rule_id,omitempty"`
	ProposerRunID     *domain.ID      `json:"proposer_run_id,omitempty"`
	PolicyPackArchive json.RawMessage `json:"policy_pack_archive,omitempty"`
}

// InstructionPinDeviation compares a reported digest with its frozen exposure.
func InstructionPinDeviation(pinned, actual string, now time.Time) domain.Reading[bool] {
	if actual == "" {
		return domain.Unavailable[bool]("instruction_digest_unreported", now)
	}
	if pinned == "" {
		return domain.Unavailable[bool]("instruction_digest_unpinned", now)
	}
	return domain.Measured(pinned != actual, now)
}

// ShadowInstructionPinDeviation reports drift if either arm deviated.
func ShadowInstructionPinDeviation(baseline, shadow domain.Run, now time.Time) domain.Reading[bool] {
	controlPin := baseline.PinnedInstructionSurfaceDigest
	if controlPin == "" {
		controlPin = shadow.PinnedInstructionSurfaceDigest
	}
	control := InstructionPinDeviation(controlPin, baseline.InstructionSurfaceDigest, now)
	candidate := InstructionPinDeviation(shadow.PinnedInstructionSurfaceDigest, shadow.InstructionSurfaceDigest, now)
	if candidate.Value == nil || *candidate.Value {
		if control.Value == nil || !*control.Value {
			return candidate
		}
	}
	return control
}

// ShadowObservationDraft records paired proximal metrics from a baseline run and its shadow run (SPEC §6.4).
type ShadowObservationDraft struct {
	ProposalID               domain.ID
	DossierID                domain.ID
	BaselineRunID            domain.ID
	ShadowRunID              domain.ID
	InstructionSurfaceDigest string
	InstructionPinDeviation  domain.Reading[bool] `json:"-"`
	BaselineFirstPass        bool
	ShadowFirstPass          bool
	BaselineCost             *float64
	ShadowCost               *float64
	BaselineBlockingP0P1     int
	ShadowBlockingP0P1       int
}

// StartExperimentRequest pre-registers a stage-3 online canary experiment (SPEC §6.5–§6.6).
type StartExperimentRequest struct {
	ControlInstructionDigest   string `json:"control_instruction_digest,omitempty"`
	TreatmentInstructionDigest string `json:"treatment_instruction_digest,omitempty"`
	ProposalID                 domain.ID
	CanaryShare                float64
	MinMeaningfulEffect        float64
	ObservationWindow          time.Duration
	StopLossLine               float64
	DefectMarginPP             float64
	CorrectionMarginRel        float64
	Alpha                      float64
}

// ApproveRequest authorizes promoting a policy_pack proposal (SPEC §6.7).
type ApproveRequest struct {
	ProposalID  domain.ID
	SourceMsgID string
	Quote       string
}

// Engine runs the deterministic L0 evolution funnel within kernel-owned transactions (SPEC §1.3 K1–K3, §6.2–§6.7).
type Engine interface {
	// CollectSignals aggregates SPEC §6.2 signals over window, weighting unchecked relayed verdicts at 0.5
	// and excluding denied relayed entries (SPEC §7.5).
	CollectSignals(ctx context.Context, r store.Reader, window domain.TimeRange, now time.Time) ([]SignalCluster, error)
	// CheckProposerTriggers finds clusters meeting >=3 occurrences across >=2 dossiers (and 30-day stale rule
	// deletions), respecting <=3/week throttling and the 50-confirmed-dossier gate for global rules (SPEC §6.3, §6.9, §6.11).
	CheckProposerTriggers(ctx context.Context, r store.Reader, now time.Time) ([]ProposerTrigger, error)
	// CreateProposal validates forbidden zone, ladder rung, named failures, rule cap, weekly cap, and cold-start gate,
	// persisting a draft with a 14-day expiry (SPEC §6.3, §6.9–§6.11).
	CreateProposal(ctx context.Context, tx store.Tx, actor domain.Principal, draft ProposalDraft, now time.Time) (domain.Proposal, error)
	// ExpireProposals expires unpromoted proposals past expires_at; there is no defer state (SPEC §6.3).
	ExpireProposals(ctx context.Context, tx store.Tx, now time.Time) ([]domain.Proposal, error)
	// RunOfflineReplay evaluates a proposal against the human-curated eval_cases set (stage 1, SPEC §6.4).
	RunOfflineReplay(ctx context.Context, tx store.Tx, proposalID domain.ID, now time.Time) (domain.Proposal, error)
	// RecordShadowObservation persists paired baseline-vs-shadow metrics and updates ShadowReport (stage 2, SPEC §6.4).
	RecordShadowObservation(ctx context.Context, tx store.Tx, obs ShadowObservationDraft, now time.Time) (domain.ShadowObservation, domain.Proposal, error)
	// StartExperiment validates pre-registration, 1 active experiment per layer, and no execution+audit co-evolution (SPEC §6.5–§6.6).
	StartExperiment(ctx context.Context, tx store.Tx, actor domain.Principal, req StartExperimentRequest, now time.Time) (domain.Experiment, error)
	// AssignDossier deterministically cluster-randomizes a new dossier (by KR/shard, stratified by complexity_tier and task_type)
	// for any active policy canary and returns the pinned policy_pack_ver (SPEC §6.6).
	AssignDossier(ctx context.Context, tx store.Tx, dossier domain.Dossier, now time.Time) (string, *domain.ExperimentAssignment, error)
	// EvaluateExperiments computes ITT arm summaries across ALL enrolled dossiers and runs always-valid mixture SPRT
	// sequential non-inferiority (+2pp defects, +10% rel corrections, alpha=0.05) plus stop-loss checks (SPEC §6.6).
	EvaluateExperiments(ctx context.Context, tx store.Tx, now time.Time) ([]domain.CanaryReport, error)
	// ApproveProposal verifies human authority and evidence gates, then promotes via genome.Manager honoring 7-day cooldown (SPEC §6.7–§6.8).
	ApproveProposal(ctx context.Context, tx store.Tx, actor domain.Principal, req ApproveRequest, now time.Time) (domain.Proposal, domain.GenomeVersion, error)
	// RejectProposal rejects a proposal and stops any active experiment for it (SPEC §6.3, §6.7).
	RejectProposal(ctx context.Context, tx store.Tx, actor domain.Principal, proposalID domain.ID, reason string, now time.Time) (domain.Proposal, error)
}

const (
	signalLookbackWindow   = 28 * 24 * time.Hour
	proposalThrottleWindow = 7 * 24 * time.Hour
	minCanarySamplePerArm  = 10
	minStopLossSample      = 5
)

var l0Actor = domain.Principal{ID: domain.L0ActorID, Kind: domain.PrincipalKernel}

type engine struct {
	ids    domain.IDGenerator
	genome interface {
		BriefContext(context.Context, store.Reader, string, domain.RunRole, []string) (genome.BriefContext, error)
		PromotePolicyPack(context.Context, store.Tx, domain.Principal, genome.PromotePolicyRequest, time.Time) (domain.GenomeVersion, error)
		StaleRules(context.Context, store.Reader, time.Time) ([]domain.GlobalRule, error)
		ValidateForbiddenZone(domain.Principal, domain.PolicyDiff) error
		ValidatePolicyDiff(domain.PolicyPackPayload, domain.Principal, genome.PromotePolicyRequest) (domain.PolicyPackPayload, error)
	}
}

// New constructs the deterministic L0 evolution engine (SPEC §1.3 K2, §6).
func New(ids domain.IDGenerator, gm genome.Manager) Engine {
	return &engine{ids: ids, genome: gm}
}

type resolvedThresholds struct {
	minOccurrences   int
	minDossiers      int
	ruleMinConfirmed int
	weeklyCap        int
	proposalExpiry   time.Duration
	obsWindow        time.Duration
}

func thresholds(pt domain.PolicyThresholds) resolvedThresholds {
	t := resolvedThresholds{
		minOccurrences:   ProposalMinOccurrences,
		minDossiers:      ProposalMinDossiers,
		ruleMinConfirmed: RuleProposalMinConfirmed,
		weeklyCap:        ProposalWeeklyCap,
		proposalExpiry:   ProposalExpiry,
		obsWindow:        DefaultObservationWindow,
	}
	if pt.ProposalMinOccurrences > 0 {
		t.minOccurrences = pt.ProposalMinOccurrences
	}
	if pt.ProposalMinDossiers > 0 {
		t.minDossiers = pt.ProposalMinDossiers
	}
	if pt.RuleProposalMinConfirmed > 0 {
		t.ruleMinConfirmed = pt.RuleProposalMinConfirmed
	}
	if pt.ProposalWeeklyCap > 0 {
		t.weeklyCap = pt.ProposalWeeklyCap
	}
	if pt.ProposalExpiryDays > 0 {
		t.proposalExpiry = time.Duration(pt.ProposalExpiryDays) * 24 * time.Hour
	}
	if pt.ObservationWindowDays > 0 {
		t.obsWindow = time.Duration(pt.ObservationWindowDays) * 24 * time.Hour
	}
	return t
}

func decodePolicy(v domain.GenomeVersion) (domain.PolicyPackPayload, error) {
	var payload domain.PolicyPackPayload
	if v.PayloadJSON == "" {
		return payload, nil
	}
	if err := json.Unmarshal([]byte(v.PayloadJSON), &payload); err != nil {
		return payload, fmt.Errorf("decode policy_pack %q: %w", v.Label, err)
	}
	return payload, nil
}

func (e *engine) newEvent(kind domain.EventKind, entity domain.EntityKind, entityID domain.ID, dossierID *domain.ID, actor domain.Principal, at time.Time, detail domain.EventDetail) domain.AuditRow {
	return domain.AuditRow{
		EventID:    e.ids.NewID(),
		Kind:       kind,
		EntityKind: entity,
		EntityID:   entityID,
		DossierID:  dossierID,
		Actor:      actor,
		At:         at,
		Detail:     detail,
	}
}

func stateChange(before, after domain.ProposalState) []domain.FieldChange {
	b, _ := json.Marshal(before)
	a, _ := json.Marshal(after)
	return []domain.FieldChange{{Field: "state", Before: b, After: a}}
}

func normalizeToken(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

func isTerminalProposal(state domain.ProposalState) bool {
	switch state {
	case domain.ProposalPromoted, domain.ProposalRejected, domain.ProposalExpired, domain.ProposalRolledBack:
		return true
	default:
		return false
	}
}

func verdictWeight(v domain.Verdict, now time.Time) float64 {
	if metrics.VerdictDenied(v, now) {
		return 0
	}
	if v.Provenance == domain.VerdictHumanRelayed && !v.SpotChecked {
		return RelayedUncheckedWeight
	}
	return 1.0
}
