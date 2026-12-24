package domain

import (
	"slices"
	"strings"
)

// Informational Ask prefixes: these Asks loop a human in on something already decided or
// bounded by the kernel -- a relayed spot check, a rework-cap notice, or a
// wake-budget/escalate-intent L3 hold notice -- rather than asking
// for a decision that must be made before work continues. AskBlocksWork is the single place
// that knows this; BlockingAsk and AskBlocksRun apply it.
const (
	RelayedSpotCheckAskPrefix = "relayed_spot_check:"
	ReworkCapAskPrefix        = "rework_cap:"
	L2WakeBudgetAskPrefix     = "l2_wake_budget_exhausted:"
	EscalateIntentAskPrefix   = "escalate_intent:"

	// PlatformRefusedAskPrefix marks the L3 hold Ask of an item whose content the model
	// platforms refuse; the role and the item ID follow.
	PlatformRefusedAskPrefix = "platform_refused:"

	// UnknownModelAskPrefix marks the L3 hold Ask of an item whose named model was refused
	// by the vendor as unknown; the item ID follows.
	UnknownModelAskPrefix = "unknown_model:"

	// PostMergeRegressionAskPrefix keys an Ask about a check that keeps failing after its
	// delivery merged.
	PostMergeRegressionAskPrefix = "post_merge_regression:"

	// SideEffectAuthorizationAskPrefix keys the question whether a held effect may go on.
	SideEffectAuthorizationAskPrefix = "side_effect_authorization:"

	// ExternalChangeAskPrefix keys what L0 tells the owner about an external change (SPEC §4.10).
	ExternalChangeAskPrefix = "external_change:"

	// PublicationCommentsAskPrefix keys L3/owner Asks carrying raw external publication comments (SPEC §4.10).
	PublicationCommentsAskPrefix = "publication_comments:"

	// WorkRequestAskPrefix keys an Ask requesting work from another member (SPEC §7.1).
	WorkRequestAskPrefix = "work_request:"

	// WorkRequestBackAskPrefix keys an Ask reporting that another member's landed item
	// did not meet what was needed (SPEC §7.1).
	WorkRequestBackAskPrefix = "work_request_back:"
)

// WorkRequest carries a cross-member work request or landed-item feedback on an Ask (SPEC §7.1).
type WorkRequest struct {
	Requester     ID      `json:"requester,omitempty"`
	ForDossierID  ID      `json:"for_dossier_id,omitempty"`
	BackDossierID ID      `json:"back_dossier_id,omitempty"`
	Title         string  `json:"title,omitempty"`
	Goal          string  `json:"goal,omitempty"`
	Checks        []Check `json:"checks,omitempty"`
	Reason        string  `json:"reason,omitempty"`
}

// WorkRequestAsk reports whether ask is a cross-member work request or landed-item feedback.
func WorkRequestAsk(ask Ask) bool {
	return hasAnyPrefix(ask, WorkRequestAskPrefix, WorkRequestBackAskPrefix)
}

// L3RetryReason marks the dossier.waiting_changed event an owner's "retry" answer writes when
// it clears a rework-cap, wake-budget, or escalate-intent L3 hold (kernel.retryHeld).
// coord's dossierWakes (SPEC §4.2) reads the latest one back as the per-dossier wake-budget
// reset point: the kernel's own ledger is the single record of "the owner authorized a fresh
// attempt," so no separate reset counter or dossier field is needed.
const L3RetryReason = "l3_retry"

// HoldAsk reports whether ask explains an L3 hold to the owner. It ends with the hold.
func HoldAsk(ask Ask) bool {
	return hasAnyPrefix(ask, ReworkCapAskPrefix, L2WakeBudgetAskPrefix, EscalateIntentAskPrefix, PlatformRefusedAskPrefix, UnknownModelAskPrefix)
}

// AskBlocksWork reports whether an ask should hold a dossier on WaitHuman and keep its work
// from being enqueued or leased. Informational asks do not: they tell an owner why something
// already happened, and answering them is not a precondition for the dossier to keep moving.
func AskBlocksWork(ask Ask) bool {
	return !HoldAsk(ask) && !hasAnyPrefix(ask, RelayedSpotCheckAskPrefix, ExternalChangeAskPrefix, WorkRequestBackAskPrefix)
}

func hasAnyPrefix(ask Ask, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(ask.RootCauseKey, p) })
}

// AskBlocksRun reports whether ask keeps a run of role from starting on d. A post-merge
// regression Ask asks about a finished merge, and a held merge goes on when its checks pass, so
// neither holds the verifier that can answer it; both hold every other role.
func AskBlocksRun(ask Ask, role RunRole, d Dossier) bool {
	if role == RunVerifier && d.State == DossierDelivered &&
		hasAnyPrefix(ask, PostMergeRegressionAskPrefix, SideEffectAuthorizationAskPrefix) {
		return false
	}
	return AskBlocksWork(ask)
}

// BlockingAsk returns the Ask that holds an item, or nil. An empty dossier ID means the caller already scoped the Ask history.
func BlockingAsk(asks []Ask, dossierID ID) *Ask {
	for i := range asks {
		ask := &asks[i]
		if (dossierID != "" && !slices.Contains(ask.DossierIDs, dossierID)) || !AskBlocksWork(*ask) {
			continue
		}
		if ask.State == AskOpen {
			return ask
		}
		if ask.State == AskTimedOut && ask.TimeoutDefault == TimeoutKeepWaiting &&
			!strings.HasPrefix(ask.RootCauseKey, WorkRequestAskPrefix) {
			superseded := slices.ContainsFunc(asks, func(other Ask) bool {
				return (dossierID == "" || slices.Contains(other.DossierIDs, dossierID)) &&
					other.ID != ask.ID && ask.ClosedAt != nil && !other.OpenedAt.Before(*ask.ClosedAt) &&
					(SameQuestion(*ask, other) || SameMergeAuthorization(*ask, other)) &&
					(other.State == AskAnswered || other.State == AskWithdrawn)
			})
			if !superseded {
				return ask
			}
		}
	}
	return nil
}

func SameQuestion(a, b Ask) bool {
	return a.RootCauseKey == b.RootCauseKey && a.Addressee == b.Addressee &&
		a.Kind == b.Kind && a.Question == b.Question && slices.Equal(a.Options, b.Options)
}

func SameMergeAuthorization(a, b Ask) bool {
	return a.Kind == AskAuthorization && b.Kind == a.Kind && a.Addressee == b.Addressee &&
		strings.HasPrefix(a.RootCauseKey, SideEffectAuthorizationAskPrefix) && a.RootCauseKey == b.RootCauseKey &&
		slices.Equal(a.DossierIDs, b.DossierIDs)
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
