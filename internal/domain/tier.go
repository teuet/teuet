package domain

import "slices"

// BaseTier returns the starting model tier before capability escalation.
// For a reviewer, raise reports ledger facts outside the item row that require a
// high-tier review: a recorded irreversible effect or an earlier approval on the current
// goal that missed a required/scoped check, combined failure, or post-merge failure.
func BaseTier(d *Dossier, role RunRole, rebase bool, raise ...bool) ModelTier {
	switch role {
	case RunVerifier, RunMerge:
		return ""
	case RunWorker:
		tier := TierMid
		if rebase || (d != nil && d.ComplexityTier != nil && *d.ComplexityTier == ComplexityS) {
			tier = TierLow
		}
		tiers := RoutingTiers()
		if d != nil && d.MinModelTier != nil && slices.Index(tiers[:], *d.MinModelTier) > slices.Index(tiers[:], tier) {
			tier = *d.MinModelTier
		}
		return tier
	case RunReviewer:
		raised := len(raise) > 0 && raise[0]
		if raised || (d != nil && DeriveRisk(*d, false).Class == RiskIrreversible) {
			return TierHigh
		}
		return TierMid
	default:
		return TierMid
	}
}

// HasIrreversibleEffect reports whether effects contains a non-fence-rejected irreversible
// side effect (deploy, delete, message, or any other action outside git push/merge/publish).
func HasIrreversibleEffect(effects []SideEffect) bool {
	return slices.ContainsFunc(effects, func(e SideEffect) bool {
		if e.State == SideEffectFenceRejected {
			return false
		}
		switch e.Action {
		case ActionPush, ActionMerge, ActionPublish:
			return false
		}
		return true
	})
}
