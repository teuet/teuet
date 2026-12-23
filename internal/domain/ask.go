package domain

import (
	"slices"
	"strings"
)

// Informational Ask prefixes: these Asks loop a human in on something already decided or
// bounded by the kernel -- a relayed spot check, a rework-cap notice, or a
// wake-budget/escalate-intent L3 hold notice -- rather than asking
// for a decision that must be made before work continues. AskBlocksWork is the single place
// that knows this; kernel.waitingForAsk and dispatch.hasOpenAsk both call it instead of
// keeping their own exemption lists.
const (
	RelayedSpotCheckAskPrefix = "relayed_spot_check:"
	ReworkCapAskPrefix        = "rework_cap:"
	L2WakeBudgetAskPrefix     = "l2_wake_budget_exhausted:"
	EscalateIntentAskPrefix   = "escalate_intent:"
	// FixForwardNoNewTestAskPrefix marks the L3 hold Ask a reject or goal_acceptance steer on
	// an already-merged dossier opens when its acceptance still names only checks already
	// proved against that merged commit: the owner is told why rework would prove nothing,
	// not asked a question that blocks it.
	FixForwardNoNewTestAskPrefix = "fix_forward_no_new_test:"

	// PlatformRefusedAskPrefix marks the L3 hold Ask of an item whose content the model
	// platforms refuse; the role and the item ID follow.
	PlatformRefusedAskPrefix = "platform_refused:"

	// UnknownModelAskPrefix marks the L3 hold Ask of an item whose named model was refused
	// by the vendor as unknown; the item ID follows.
	UnknownModelAskPrefix = "unknown_model:"

	// PostMergeRegressionAskPrefix keys an Ask about a check that keeps failing after its
	// delivery merged.
	PostMergeRegressionAskPrefix = "post_merge_regression:"

	// ExternalChangeAskPrefix keys what L0 tells the owner about an external change (SPEC §4.10).
	ExternalChangeAskPrefix = "external_change:"

	// PublicationCommentsAskPrefix keys L3/owner Asks carrying raw external publication comments (SPEC §4.10).
	PublicationCommentsAskPrefix = "publication_comments:"
)

// L3RetryReason marks the dossier.waiting_changed event an owner's "retry" answer writes when
// it clears a rework-cap, wake-budget, or escalate-intent L3 hold (kernel.retryHeld).
// coord's dossierWakes (SPEC §4.2) reads the latest one back as the per-dossier wake-budget
// reset point: the kernel's own ledger is the single record of "the owner authorized a fresh
// attempt," so no separate reset counter or dossier field is needed.
const L3RetryReason = "l3_retry"

// HoldAsk reports whether ask explains an L3 hold to the owner. It ends with the hold.
func HoldAsk(ask Ask) bool {
	return hasAnyPrefix(ask, ReworkCapAskPrefix, L2WakeBudgetAskPrefix, EscalateIntentAskPrefix, FixForwardNoNewTestAskPrefix, PlatformRefusedAskPrefix, UnknownModelAskPrefix)
}

// AskBlocksWork reports whether an ask should hold a dossier on WaitHuman and keep its work
// from being enqueued or leased. Informational asks do not: they tell an owner why something
// already happened, and answering them is not a precondition for the dossier to keep moving.
func AskBlocksWork(ask Ask) bool {
	return !HoldAsk(ask) && !hasAnyPrefix(ask, RelayedSpotCheckAskPrefix, ExternalChangeAskPrefix)
}

func hasAnyPrefix(ask Ask, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(ask.RootCauseKey, p) })
}

// AskBlocksRun reports whether ask keeps a run of role from starting on d. A post-merge
// regression Ask asks about a finished merge, so it must not hold the verifier that can answer
// it; it holds every other role as before.
func AskBlocksRun(ask Ask, role RunRole, d Dossier) bool {
	if role == RunVerifier && d.State == DossierDelivered &&
		strings.HasPrefix(ask.RootCauseKey, PostMergeRegressionAskPrefix) {
		return false
	}
	return AskBlocksWork(ask)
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
