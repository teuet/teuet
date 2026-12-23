// Package evolution implements the harness self-improvement loop: signal aggregation,
// recurrence-triggered proposal generation and throttling, optional offline replay and paired
// shadow evidence, direct policy-pack comparison, and human approval for non-compared changes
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

// Evolution signal and throttling defaults (SPEC §6.3–§6.6, §7.5, Appendix A).
const (
	ProposalMinOccurrences   = 3
	ProposalMinDossiers      = 2
	RuleProposalMinConfirmed = 50
	ProposalWeeklyCap        = 3
	ProposalExpiry           = 14 * 24 * time.Hour
	RelayedUncheckedWeight   = 0.5 // SPEC §7.5.
)

var (
	// ErrProposalThrottled means weekly proposal cap, recurrence threshold, or 50-confirmed rule gate blocked creation (SPEC §6.3, §6.11).
	ErrProposalThrottled = errors.New("proposal generation throttled")
	// ErrEvidenceGateUnmet means a proposal is not in a valid state for the requested action (SPEC §6.4, §6.7).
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
	SignalRuleRepeated     SignalKind = "rule_repeated"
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
	RuleID        *domain.ID // the repeated rule, when that is the cause
	Brief         string
}

// Cause names what the trigger is about, whatever evidence it has so far.
func (t ProposerTrigger) Cause() string { return string(t.Cluster.Kind) + "|" + t.Cluster.PatternKey }

// MatchesProposal reports whether the proposal names evidence from this trigger.
// Callers still apply their own eligibility and lifecycle rules.
func (t ProposerTrigger) MatchesProposal(p domain.Proposal) bool {
	if t.RuleID != nil || p.Diff.RuleID != nil {
		return t.RuleID != nil && p.Diff.RuleID != nil && *t.RuleID == *p.Diff.RuleID && p.ProposerRunID != nil
	}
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
	// SkipReasons says for a repeated rule why each rung left out cannot help.
	SkipReasons       map[domain.LadderRung]string `json:"skip_reasons,omitempty"`
	Title             string                       `json:"title"`
	Diff              domain.PolicyDiff            `json:"diff"`
	NamedFailures     []domain.ID                  `json:"named_failures"`
	ReplaceRuleID     *domain.ID                   `json:"replace_rule_id,omitempty"`
	DeletesRuleID     *domain.ID                   `json:"deletes_rule_id,omitempty"`
	ProposerRunID     *domain.ID                   `json:"proposer_run_id,omitempty"`
	PolicyPackArchive json.RawMessage              `json:"policy_pack_archive,omitempty"`
	AuthorRuntime     string                       `json:"-"` // recorded by the kernel, never taken from the author
}

// ShadowInstructionPinDeviation compares the two executions within a pool.
func ShadowInstructionPinDeviation(baseline, shadow domain.Run, now time.Time) domain.Reading[bool] {
	if baseline.InstructionSurfaceDigest == "" || shadow.InstructionSurfaceDigest == "" {
		return domain.Unavailable[bool]("instruction_digest_unreported", now)
	}
	return domain.Measured(sameInstructionPool(baseline, shadow) &&
		baseline.InstructionSurfaceDigest != shadow.InstructionSurfaceDigest, now)
}

func sameInstructionPool(a, b domain.Run) bool {
	return a.PoolID != "" && a.PoolID == b.PoolID && a.Runtime == b.Runtime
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

// ApproveRequest authorizes promoting a policy_pack proposal (SPEC §6.7).
type ApproveRequest struct {
	ProposalID  domain.ID
	SourceMsgID string
	Quote       string
}

// Engine runs the deterministic L0 evolution loop within kernel-owned transactions (SPEC §1.3 K1–K3, §6.2–§6.7).
type Engine interface {
	// CollectSignals aggregates SPEC §6.2 signals over window, weighting unchecked relayed verdicts at 0.5
	// and excluding denied relayed entries (SPEC §7.5).
	CollectSignals(ctx context.Context, r store.Reader, window domain.TimeRange, now time.Time) ([]SignalCluster, error)
	// CheckProposerTriggers finds clusters meeting >=3 occurrences across >=2 dossiers (and 30-day stale rule
	// deletions), respecting <=3/week throttling and the 50-confirmed-dossier gate for global rules (SPEC §6.3, §6.9, §6.11).
	CheckProposerTriggers(ctx context.Context, r store.Reader, now time.Time) ([]ProposerTrigger, error)
	// CreateProposal validates forbidden zone, ladder rung, named failures, rule cap, weekly cap, and cold-start gate,
	// persisting a draft with a 14-day expiry (SPEC §6.3, §6.9–§6.11). A proposal whose diff names a repeated
	// rule needs no recurrence and does not count toward the weekly cap. Automatic comparable proposals enter the active
	// policy_pack under comparison immediately when one of the two comparison slots is free.
	CreateProposal(ctx context.Context, tx store.Tx, actor domain.Principal, draft ProposalDraft, now time.Time) (domain.Proposal, error)
	// TryStartWaiting places eligible waiting automatic proposals into the active policy_pack under comparison when a slot is free.
	TryStartWaiting(ctx context.Context, tx store.Tx, now time.Time) error
	// ExpireProposals expires unpromoted proposals past expires_at; there is no defer state (SPEC §6.3).
	ExpireProposals(ctx context.Context, tx store.Tx, now time.Time) ([]domain.Proposal, error)
	// RunOfflineReplay evaluates a proposal against the human-curated eval_cases set as optional evidence (SPEC §6.4).
	RunOfflineReplay(ctx context.Context, tx store.Tx, proposalID domain.ID, now time.Time) (domain.Proposal, error)
	// RecordShadowObservation persists paired baseline-vs-shadow metrics as optional evidence (SPEC §6.4).
	RecordShadowObservation(ctx context.Context, tx store.Tx, obs ShadowObservationDraft, now time.Time) (domain.ShadowObservation, domain.Proposal, error)
	// ApproveProposal promotes a proposal for the one who may (Approver, SPEC §6.7).
	ApproveProposal(ctx context.Context, tx store.Tx, actor domain.Principal, req ApproveRequest, now time.Time) (domain.Proposal, domain.GenomeVersion, error)
	// RejectProposal rejects a proposal (SPEC §6.3, §6.7).
	RejectProposal(ctx context.Context, tx store.Tx, actor domain.Principal, proposalID domain.ID, reason string, now time.Time) (domain.Proposal, error)
}

const (
	signalLookbackWindow   = 28 * 24 * time.Hour
	proposalThrottleWindow = 7 * 24 * time.Hour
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
}

func thresholds(pt domain.PolicyThresholds) resolvedThresholds {
	t := resolvedThresholds{
		minOccurrences:   ProposalMinOccurrences,
		minDossiers:      ProposalMinDossiers,
		ruleMinConfirmed: RuleProposalMinConfirmed,
		weeklyCap:        ProposalWeeklyCap,
		proposalExpiry:   ProposalExpiry,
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
