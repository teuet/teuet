package domain

import "slices"

// BaseTier returns the starting model tier before capability escalation.
func BaseTier(d *Dossier, role RunRole, rebase bool) ModelTier {
	if role == RunVerifier || role == RunMerge {
		return ""
	}
	tier := TierMid
	// Complexity S and a mechanical rebase lower the worker and reviewer floor only.
	// Auditor, proposer, and coordinator stay mid, so a low-only worker node cannot
	// take a small dossier's audit or proposal run.
	if !MetaRole(role) && (rebase || (d != nil && d.ComplexityTier != nil && *d.ComplexityTier == ComplexityS)) {
		tier = TierLow
	}
	tiers := [...]ModelTier{TierLow, TierMid, TierHigh, TierStrong}
	if d != nil && d.MinModelTier != nil && slices.Index(tiers[:], *d.MinModelTier) > slices.Index(tiers[:], tier) {
		tier = *d.MinModelTier
	}
	return tier
}
