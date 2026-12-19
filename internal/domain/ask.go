package domain

import "strings"

// Informational Ask prefixes: these Asks loop a human in on something already decided or
// bounded by the kernel -- a relayed spot check, an intent-consolidation notice, a
// rework-cap notice, or a wake-budget/escalate-intent L3 hold notice -- rather than asking
// for a decision that must be made before work continues. AskBlocksWork is the single place
// that knows this; kernel.waitingForAsk and dispatch.hasOpenAsk both call it instead of
// keeping their own exemption lists.
const (
	RelayedSpotCheckAskPrefix  = "relayed_spot_check:"
	ConsolidateIntentAskPrefix = "consolidate_intent_revision:"
	ReworkCapAskPrefix         = "rework_cap:"
	L2WakeBudgetAskPrefix      = "l2_wake_budget_exhausted:"
	EscalateIntentAskPrefix    = "escalate_intent:"
	// FixForwardNoNewTestAskPrefix marks the L3 hold Ask a reject or goal_acceptance steer on
	// an already-merged dossier opens when its acceptance still names only checks already
	// proved against that merged commit: the owner is told why rework would prove nothing,
	// not asked a question that blocks it.
	FixForwardNoNewTestAskPrefix = "fix_forward_no_new_test:"
)

// L3RetryReason marks the dossier.waiting_changed event an owner's "retry" answer writes when
// it clears a rework-cap, wake-budget, or escalate-intent L3 hold (kernel.answerL3HoldRetry).
// coord's dossierWakes (SPEC §4.2) reads the latest one back as the per-dossier wake-budget
// reset point: the kernel's own ledger is the single record of "the owner authorized a fresh
// attempt," so no separate reset counter or dossier field is needed.
const L3RetryReason = "l3_retry"

// AskBlocksWork reports whether an ask should hold a dossier on WaitHuman and keep its work
// from being enqueued or leased. Informational asks do not: they tell an owner why something
// already happened, and answering them is not a precondition for the dossier to keep moving.
func AskBlocksWork(ask Ask) bool {
	return !strings.HasPrefix(ask.RootCauseKey, RelayedSpotCheckAskPrefix) &&
		!strings.HasPrefix(ask.RootCauseKey, ConsolidateIntentAskPrefix) &&
		!strings.HasPrefix(ask.RootCauseKey, ReworkCapAskPrefix) &&
		!strings.HasPrefix(ask.RootCauseKey, L2WakeBudgetAskPrefix) &&
		!strings.HasPrefix(ask.RootCauseKey, EscalateIntentAskPrefix) &&
		!strings.HasPrefix(ask.RootCauseKey, FixForwardNoNewTestAskPrefix)
}

// Rank orders InboxTiers by urgency: P0 (0) < P1 (1) < FYI (2) < unknown (3).
func (t InboxTier) Rank() int {
	switch t {
	case InboxP0:
		return 0
	case InboxP1:
		return 1
	case InboxFYI:
		return 2
	default:
		return 3
	}
}
