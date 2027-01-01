package domain

import (
	"slices"
	"time"
)

// UncertaintyClass is the closed, human-governed vocabulary of assumptions a worker may be
// unsure about. Detail classes are acceptable to proceed on; direction classes may hold.
type UncertaintyClass string

const (
	UncertaintyDetailNaming    UncertaintyClass = "detail_naming"    // names, wording, formatting
	UncertaintyDetailParameter UncertaintyClass = "detail_parameter" // tunable values, defaults
	UncertaintyDirectionScope  UncertaintyClass = "direction_scope"  // what is in or out of the task
	UncertaintyDirectionIntent UncertaintyClass = "direction_intent" // what the outcome should be
)

// Valid reports whether c is in the closed vocabulary.
func (c UncertaintyClass) Valid() bool {
	switch c {
	case UncertaintyDetailNaming, UncertaintyDetailParameter, UncertaintyDirectionScope, UncertaintyDirectionIntent:
		return true
	}
	return false
}

// Reversibility is the closed set of undo guarantees for an effect.
type Reversibility string

const (
	Reversible       Reversibility = "reversible"
	StagedReversible Reversibility = "staged-reversible"
	Irreversible     Reversibility = "irreversible"
)

// EffectFacts is the recorded description of an action's consequences. Evidence reuses evidence_refs.
type EffectFacts struct {
	ID                 ID                 `json:"id"`
	Reversibility      Reversibility      `json:"reversibility"`
	BlastRadius        string             `json:"blast_radius"`
	PendingAssumptions []UncertaintyClass `json:"pending_assumptions"`
	FleetExposureRef   ID                 `json:"fleet_exposure_ref"`       // IrreversibleBudgetCounter covering this fleet
	EscapedDefect      bool               `json:"escaped_defect,omitempty"` // a recent defect.reported tripped the circuit-breaker for this effect class
	EscapedDefectItem  ID                 `json:"escaped_defect_item,omitempty"`
	EvidenceRefs       []string           `json:"evidence_refs"`
}

// DispositionKind is the closed set of outcomes for an autonomy decision.
type DispositionKind string

const (
	DispositionProceed DispositionKind = "Proceed"
	DispositionHold    DispositionKind = "Hold"
)

// Disposition is the outcome of weighing EffectFacts against a DelegatedEnvelope.
type Disposition struct {
	Kind          DispositionKind `json:"kind"`
	Reason        string          `json:"reason"`
	HeldPredicate string          `json:"held_predicate,omitempty"` // set only when Kind is Hold
}

// DelegatedEnvelope is the authority a principal delegates for autonomous action.
type DelegatedEnvelope struct {
	AcceptableUncertainties  []UncertaintyClass `json:"acceptable_uncertainties"`
	IrreversibleActionBudget IrreversibleBudget `json:"irreversible_action_budget"`
	IrreversibilityTolerance Reversibility      `json:"irreversibility_tolerance"` // least reversible level allowed
}

// IrreversibleBudget caps irreversible actions (a count, not money) per rolling window.
type IrreversibleBudget struct {
	MaxActions    int `json:"max_actions"`
	WindowSeconds int `json:"window_seconds"`
}

// IrreversibleBudgetCounter is the cumulative irreversible-action exposure within the current window.
type IrreversibleBudgetCounter struct {
	ID          ID        `json:"id"`
	WindowStart time.Time `json:"window_start"`
	Used        int       `json:"used"`
}

// DecisionLog is the audit-ready record of one autonomy decision (SPEC §9.10). It rides in the
// EventDetail of the audit row of the effect it governs, so the policy version, the facts that
// produced the disposition, and the fleet exposure seen at decision time are committed with the
// effect and let a reader reconstruct why the system proceeded or held.
type DecisionLog struct {
	PolicyVersion string                    `json:"policy_version"`
	Facts         EffectFacts               `json:"facts"`
	FleetExposure IrreversibleBudgetCounter `json:"fleet_exposure"`
	Disposition   Disposition               `json:"disposition"`
}

// AutonomyPolicy is the autonomy slice of the policy_pack (SPEC §9.10). Envelope and Taxonomy are
// human-only (forbidden zone); Params may be tuned by the evolution funnel inside the envelope.
type AutonomyPolicy struct {
	Envelope DelegatedEnvelope `json:"envelope"`
	// Taxonomy maps every UncertaintyClass to whether it is acceptable to proceed on (true) or may hold (false).
	Taxonomy map[UncertaintyClass]bool `json:"taxonomy"`
	Params   AutonomyParams            `json:"params"`
	// HumanChecksGateMerge makes a required human check hold the merge. Unset (the ratified default),
	// it is acceptance evidence that holds only the delivered to confirmed transition.
	HumanChecksGateMerge bool `json:"human_checks_gate_merge,omitempty"`
	// OtherVendorWaitMinutes is how long a review waits for a vendor other than the author's
	// (SPEC §4.3): 0 is the default, -1 waits without end. Human-only.
	OtherVendorWaitMinutes int `json:"other_vendor_wait_minutes,omitempty"`
	// LearnedRouting enables publishing and using learned router_state weights (SPEC §4.3, §6.11).
	// Nil means unspecified on write (keep active) or off when absent in a stored pack. Human-only.
	LearnedRouting *bool `json:"learned_routing,omitempty"`
}

// AutonomyParams are the deterministic policy function's tunable values; none is compiled in as a constant.
type AutonomyParams struct {
	MaxRecoveryAttempts int `json:"max_recovery_attempts"` // autonomous retries before a failure may hold
	BreakerClearSeconds int `json:"breaker_clear_seconds"` // defect-free window that clears the circuit-breaker
}

// Acceptable reports whether the taxonomy marks the class acceptable to proceed on.
func (p AutonomyPolicy) Acceptable(c UncertaintyClass) bool { return p.Taxonomy[c] }

// LearnedRoutingEnabled reports whether learned routing is explicitly enabled.
func (p AutonomyPolicy) LearnedRoutingEnabled() bool {
	return p.LearnedRouting != nil && *p.LearnedRouting
}

// Exceeds reports whether r is less reversible than the allowed tolerance.
func (r Reversibility) Exceeds(tolerance Reversibility) bool { return r.rank() > tolerance.rank() }

func (r Reversibility) rank() int {
	switch r {
	case Reversible:
		return 0
	case StagedReversible:
		return 1
	}
	return 2
}

// Widens reports whether next grants strictly more authority than e: a larger irreversible-action
// rate, a less reversible tolerance, or an acceptable uncertainty class e lacks.
func (e DelegatedEnvelope) Widens(next DelegatedEnvelope) bool {
	if e.IrreversibleActionBudget.widenedBy(next.IrreversibleActionBudget) {
		return true
	}
	if next.IrreversibilityTolerance.rank() > e.IrreversibilityTolerance.rank() {
		return true
	}
	for _, c := range next.AcceptableUncertainties {
		if !slices.Contains(e.AcceptableUncertainties, c) {
			return true
		}
	}
	return false
}

// widenedBy reports whether n permits a higher irreversible-action rate than b.
func (b IrreversibleBudget) widenedBy(n IrreversibleBudget) bool {
	switch {
	case n.MaxActions == 0:
		return false
	case b.MaxActions == 0:
		return true
	case b.WindowSeconds <= 0 || n.WindowSeconds <= 0:
		return n.MaxActions > b.MaxActions || n.WindowSeconds < b.WindowSeconds
	}
	return int64(n.MaxActions)*int64(b.WindowSeconds) > int64(b.MaxActions)*int64(n.WindowSeconds)
}
