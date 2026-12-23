package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AuditCategory classifies semantic process drift reported by an auditor (SPEC §5.2–§5.3).
type AuditCategory string

const (
	AuditIntentDeviation   AuditCategory = "intent_deviation"
	AuditOverBuilding      AuditCategory = "over_building"
	AuditMisprioritization AuditCategory = "misprioritization"
)

// PostMergeRegressionSeverity derives the severity L0 records when a required check keeps
// failing on a delivery that already merged, after its one flake retry (SPEC §4.5:
// a post-merge probe failure never re-enters rework; L3 decides on a fix-forward item instead).
// Severity follows the dossier's own risk floor rather than a human or model opinion, so the same
// facts always score the same way (K2).
func PostMergeRegressionSeverity(risk Risk) Severity {
	switch risk.Class {
	case RiskIrreversible:
		return SeverityP0
	case RiskCodeConfig:
		return SeverityP1
	default:
		return SeverityP2
	}
}

// Valid reports whether c is one of the three process-audit categories (SPEC §5.3).
func (c AuditCategory) Valid() bool {
	switch c {
	case AuditIntentDeviation, AuditOverBuilding, AuditMisprioritization:
		return true
	default:
		return false
	}
}

// AuditTriggerKind names the event-driven conditions that may schedule an auditor run (SPEC §5.2, §6.10).
// Priority order under budget pressure: second_rework -> budget_50 -> delivered -> random_sample.
type AuditTriggerKind string

const (
	TriggerSecondRework AuditTriggerKind = "second_rework"
	TriggerBudget50     AuditTriggerKind = "budget_50"
	TriggerDelivered    AuditTriggerKind = "delivered"
	TriggerRandomSample AuditTriggerKind = "random_sample"
)

// FindingState tracks the lifecycle of an audit finding (SPEC §5.3).
type FindingState string

const (
	FindingOpen         FindingState = "open"
	FindingAcknowledged FindingState = "acknowledged"
	FindingActed        FindingState = "acted"
	FindingDismissed    FindingState = "dismissed"
	FindingExpired      FindingState = "expired"
)

// DismissalSource separates provisional L3 dismissals from dismissals anchored to a human's words (SPEC §5.3).
type DismissalSource string

const (
	DismissalL3Provisional DismissalSource = "l3_provisional"
	DismissalHumanVerbatim DismissalSource = "human_verbatim"
)

// AuditFinding is a process-semantic observation attached to a dossier; it is not a core object (SPEC §2.6, §5.3–§5.4).
type AuditFinding struct {
	ID                ID              `json:"id"`
	DossierID         ID              `json:"dossier_id"`
	Category          AuditCategory   `json:"category"`
	Severity          Severity        `json:"severity"`
	EvidenceRefs      []string        `json:"evidence_refs"`
	EvidenceHash      Hash            `json:"evidence_hash"`
	DedupeKey         string          `json:"dedupe_key"`
	RecommendedAction string          `json:"recommended_action"`
	Scope             string          `json:"scope"`
	Addressee         ID              `json:"addressee"`
	ShardKey          string          `json:"shard_key"`
	AuditorRunID      ID              `json:"auditor_run_id"`
	PolicyPackVer     string          `json:"policy_pack_ver"`
	State             FindingState    `json:"state"`
	HeldFromDigest    bool            `json:"held_from_digest,omitempty"`
	DecisionBy        *Principal      `json:"decision_by,omitempty"`
	DismissalSource   DismissalSource `json:"dismissal_source,omitempty"`
	SourceMsgID       string          `json:"source_msg_id,omitempty"`
	Quote             string          `json:"quote,omitempty"`
	CreatedAt         time.Time       `json:"created_at"`
	DecidedAt         *time.Time      `json:"decided_at,omitempty"`
}

// Undecided reports whether nobody has acted on the finding or dismissed it.
func (f AuditFinding) Undecided() bool {
	return f.State == FindingOpen || f.State == FindingAcknowledged
}

// Claim reports whether the finding waits for the next review of its item or, once the item is
// closed, for L2. P0 findings and those of a blind sample go to the supervisor instead (SPEC §5.3).
func (f AuditFinding) Claim() bool {
	return f.State == FindingOpen && f.Severity != SeverityP0 &&
		!slices.ContainsFunc(f.EvidenceRefs, func(ref string) bool { return strings.HasPrefix(ref, "blind_sample:") })
}

// PassedOn reports whether L0 left the finding of a closed item to the supervisor.
func (f AuditFinding) PassedOn() bool {
	return f.State == FindingAcknowledged && f.DecisionBy != nil && f.DecisionBy.Kind == PrincipalKernel
}

// ForSupervisor reports whether the finding waits for the supervisor now.
func (f AuditFinding) ForSupervisor() bool {
	return f.State == FindingOpen && !f.Claim() || f.PassedOn()
}

// Text is the finding as a reviewer, a worker or L2 reads it. It starts with the ID.
func (f AuditFinding) Text() string {
	text := fmt.Sprintf("%s (%s %s): %s", f.ID, f.Severity, f.Category, f.RecommendedAction)
	if f.Scope != "" {
		text += " Scope: " + f.Scope + "."
	}
	return text + " Evidence: " + strings.Join(f.EvidenceRefs, ", ")
}

// EvidenceSetHash computes a canonical SHA-256 over the sorted, deduplicated set of evidence references (SPEC §5.4).
func EvidenceSetHash(refs []string) Hash {
	cleaned := make([]string, 0, len(refs))
	for _, r := range refs {
		if t := strings.TrimSpace(r); t != "" {
			cleaned = append(cleaned, t)
		}
	}
	slices.Sort(cleaned)
	cleaned = slices.Compact(cleaned)
	h := sha256.New()
	for _, r := range cleaned {
		fmt.Fprintf(h, "%d:%s\x00", len(r), r)
	}
	return Hash(hex.EncodeToString(h.Sum(nil)))
}

// FindingDedupeKey computes the canonical dedupe key for (dossier_id, category, evidence_hash) (SPEC §5.4).
func FindingDedupeKey(dossierID ID, category AuditCategory, evidenceHash Hash) string {
	return fmt.Sprintf("%s|%s|%s", dossierID, category, evidenceHash)
}

// BlindSampleState tracks a blind-sampled confirmed dossier (SPEC §5.6).
type BlindSampleState string

const (
	BlindSampleOpen          BlindSampleState = "open"
	BlindSampleReviewedClean BlindSampleState = "reviewed_clean"
	BlindSampleMissedDrift   BlindSampleState = "missed_drift"
	BlindSampleWronglyJudged BlindSampleState = "wrongly_judged"
)

// BlindSample records a confirmed dossier sampled to discover missed process drift (SPEC §5.6).
type BlindSample struct {
	ID             ID               `json:"id"`
	WeekKey        string           `json:"week_key"` // the ISO week of the weekly draw, or the CloseKey of the closing
	DossierID      ID               `json:"dossier_id"`
	State          BlindSampleState `json:"state"`
	MissedCategory *AuditCategory   `json:"missed_category,omitempty"`
	Notes          string           `json:"notes,omitempty"`
	EvidenceRefs   []string         `json:"evidence_refs"`
	Reviewer       *Principal       `json:"reviewer,omitempty"`
	SelectedAt     time.Time        `json:"selected_at"`
	ReviewedAt     *time.Time       `json:"reviewed_at,omitempty"`
}

const closeKeyPrefix = "close-"

// CloseKey keys the sample drawn when an item closed on goal revision rev.
func CloseKey(rev Revision) string { return fmt.Sprintf("%s%d", closeKeyPrefix, rev) }

// AtClose reports whether the sample was drawn when its item closed, not by the weekly draw.
func (s BlindSample) AtClose() bool { return strings.HasPrefix(s.WeekKey, closeKeyPrefix) }

// Covers reports whether the sample speaks for the present delivery of its item d: it is still
// open, or its result came after that delivery.
func (s BlindSample) Covers(d Dossier) bool {
	return s.ReviewedAt == nil || d.Delivery == nil || !s.ReviewedAt.Before(d.Delivery.DeliveredAt)
}

// EvalCaseSource identifies the ground-truth origin of a human-curated evaluation case (SPEC §5.6–§5.7, §6.4).
type EvalCaseSource string

const (
	EvalSourceCorrection    EvalCaseSource = "correction"
	EvalSourceEscapedDefect EvalCaseSource = "escaped_defect"
	EvalSourceBlindSample   EvalCaseSource = "blind_sample"
)

// EvalCaseCategory classifies an evaluation case across audit categories or execution defects (SPEC §5.7, §6.4).
type EvalCaseCategory string

const (
	EvalCategoryIntentDeviation   EvalCaseCategory = "intent_deviation"
	EvalCategoryOverBuilding      EvalCaseCategory = "over_building"
	EvalCategoryMisprioritization EvalCaseCategory = "misprioritization"
	EvalCategoryExecutionDefect   EvalCaseCategory = "execution_defect"
)

// EvalCase is one human-curated ground-truth example in the forbidden-zone evaluation set (SPEC §5.7, §6.4, §6.10).
type EvalCase struct {
	ID              ID               `json:"id"`
	DossierID       ID               `json:"dossier_id"`
	Source          EvalCaseSource   `json:"source"`
	Category        EvalCaseCategory `json:"category"`
	ExpectedFinding bool             `json:"expected_finding"`
	EvidenceRefs    []string         `json:"evidence_refs"`
	Description     string           `json:"description"`
	PatternTags     []string         `json:"pattern_tags"`
	RecordedAt      time.Time        `json:"recorded_at"`
	CuratedBy       Principal        `json:"curated_by"`
	CreatedAt       time.Time        `json:"created_at"`
}

// ColdStartEvalReport summarizes a time-split held-out evaluation of auditor lenses before live activation (SPEC §5.7).
type ColdStartEvalReport struct {
	PolicyPackVer  string           `json:"policy_pack_ver"`
	LensID         ID               `json:"lens_id,omitempty"`
	SplitAt        time.Time        `json:"split_at"`
	TrainCount     int              `json:"train_count"`
	HeldOutCount   int              `json:"held_out_count"`
	TruePositives  int              `json:"true_positives"`
	FalsePositives int              `json:"false_positives"`
	FalseNegatives int              `json:"false_negatives"`
	Precision      Reading[float64] `json:"precision"`
	CatchRate      Reading[float64] `json:"catch_rate"`
	Passed         bool             `json:"passed"`
	Reason         string           `json:"reason,omitempty"`
	EvaluatedAt    time.Time        `json:"evaluated_at"`
}
