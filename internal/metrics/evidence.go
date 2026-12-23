package metrics

import (
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// Correction is unsolicited correction evidence and its audit match keys.
type Correction struct {
	Event     domain.AuditRow
	DossierID domain.ID
	Category  domain.AuditCategory
}

// ClassifyCorrection uses the ledger's active-correction flag, which already
// excludes solicited intervention, and applies blind-sample and denial exclusions.
// The caller supplies the entity rows when present and selects the denial cutoff.
func ClassifyCorrection(ev domain.AuditRow, steer domain.Steer, verdict domain.Verdict, cutoff time.Time) (Correction, bool) {
	if !ev.Detail.ActiveCorrection || ev.Detail.BlindSampleID != nil ||
		(ev.EntityKind == domain.EntityVerdict && VerdictDenied(verdict, cutoff)) {
		return Correction{}, false
	}
	dossierID := steer.DossierID
	switch {
	case ev.DossierID != nil && *ev.DossierID != "":
		dossierID = *ev.DossierID
	case ev.EntityKind == domain.EntityDossier:
		dossierID = ev.EntityID
	case dossierID == "":
		dossierID = verdict.DossierID
	}
	return Correction{ev, dossierID, correctionCategory(ev, steer)}, true
}

func correctionCategory(ev domain.AuditRow, steer domain.Steer) domain.AuditCategory {
	if ev.Detail.AuditCategory.Valid() {
		return ev.Detail.AuditCategory
	}
	if ev.EntityKind == domain.EntitySteer || ev.Kind == domain.EventSteerApplied {
		switch steer.Scope {
		case domain.SteerGoalAcceptance:
			return domain.AuditIntentDeviation
		case domain.SteerPriority:
			return domain.AuditMisprioritization
		case domain.SteerApproach:
			return domain.AuditOverBuilding
		}
		for _, ch := range ev.Detail.Changes {
			switch ch.Field {
			case "intent":
				return domain.AuditIntentDeviation
			case "priority":
				return domain.AuditMisprioritization
			case "approach":
				return domain.AuditOverBuilding
			}
		}
	}
	if ev.EntityKind == domain.EntityVerdict || ev.Kind == domain.EventVerdictRecorded {
		return domain.AuditOverBuilding
	}
	return ""
}

// VerdictDenied reports whether the denial was known at the inclusive cutoff.
func VerdictDenied(v domain.Verdict, cutoff time.Time) bool {
	return v.DeniedAt != nil && !v.DeniedAt.After(cutoff)
}

// HumanVerdictOverrides matches a later human decision on the same intent and artifact.
func HumanVerdictOverrides(before, after domain.Verdict, cutoff time.Time) bool {
	return (after.Provenance == domain.VerdictHuman || after.Provenance == domain.VerdictHumanRelayed) &&
		!VerdictDenied(after, cutoff) && after.IntentRev == before.IntentRev && after.ArtifactSHA256 == before.ArtifactSHA256 &&
		!after.CreatedAt.After(cutoff) && after.CreatedAt.After(before.CreatedAt) && after.Decision != before.Decision
}

// HumanSteerOverrides reports whether a later human state-mutating steer in the same scope
// corrected an earlier non-human steer, ordered by AppliedRev.
func HumanSteerOverrides(before, after domain.Steer) bool {
	return before.Author.Kind != domain.PrincipalHuman && after.Author.Kind == domain.PrincipalHuman &&
		before.Kind == domain.SteerStateMutating && after.Kind == domain.SteerStateMutating &&
		after.Scope == before.Scope &&
		before.AppliedRev != nil && after.AppliedRev != nil && *after.AppliedRev > *before.AppliedRev
}
