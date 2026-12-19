package metrics

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

var findingEvidenceKinds = []domain.EventKind{
	domain.EventFindingOpened,
	domain.EventFindingAcknowledged,
	domain.EventFindingActed,
	domain.EventFindingDismissed,
	domain.EventFindingExpired,
}

// matchAuditHits executes the SPEC §5.5 greedy earliest-finding 5-part hit matcher:
// (1) same dossier, (2) same category, (3) finding.CreatedAt < correction.At && correction.At - finding.CreatedAt <= 24h,
// (4) actionable (non-empty RecommendedAction), (5) finding not dismissed.
// Each finding and each active correction matches at most once, ordered by earliest finding (tie-break by finding ID).
func matchAuditHits(findings []domain.AuditFinding, corrections []Correction) (map[domain.ID]domain.AuditRow, map[domain.ID]domain.AuditFinding) {
	orderedFindings := slices.Clone(findings)
	slices.SortFunc(orderedFindings, func(a, b domain.AuditFinding) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	orderedCorrections := slices.Clone(corrections)
	slices.SortFunc(orderedCorrections, func(a, b Correction) int {
		if c := a.Event.At.Compare(b.Event.At); c != 0 {
			return c
		}
		return cmp.Compare(a.Event.EventID, b.Event.EventID)
	})

	matchedFindings := make(map[domain.ID]domain.AuditRow)
	matchedCorrections := make(map[domain.ID]domain.AuditFinding)
	usedCorrection := make([]bool, len(orderedCorrections))

	for _, f := range orderedFindings {
		if f.State == domain.FindingDismissed || strings.TrimSpace(f.RecommendedAction) == "" ||
			f.DossierID == "" || !f.Category.Valid() {
			continue
		}
		for i, c := range orderedCorrections {
			if usedCorrection[i] {
				continue
			}
			if c.DossierID != f.DossierID || c.Category != f.Category {
				continue
			}
			if !c.Event.At.After(f.CreatedAt) || c.Event.At.Sub(f.CreatedAt) > HitWindow {
				continue
			}
			usedCorrection[i] = true
			matchedFindings[f.ID] = c.Event
			matchedCorrections[c.Event.EventID] = f
			break
		}
	}
	return matchedFindings, matchedCorrections
}

func auditHealthMetrics(
	findings []domain.AuditFinding,
	samples []domain.BlindSample,
	corrections []Correction,
	confirmed cohort,
	evidence evidenceIndex,
	window domain.TimeRange,
	asOf time.Time,
) (domain.AuditHealthReading, domain.Evidence) {
	var windowFindings []domain.AuditFinding
	var allFindingEv cohort
	var l3Prov, humanVerb, expiredCount int
	for _, f := range findings {
		if !InWindow(f.CreatedAt, window) {
			continue
		}
		windowFindings = append(windowFindings, f)
		addFindingEvidence(f.ID, evidence, &allFindingEv)
		switch f.State {
		case domain.FindingDismissed:
			switch f.DismissalSource {
			case domain.DismissalL3Provisional:
				l3Prov++
			case domain.DismissalHumanVerbatim:
				humanVerb++
			}
		case domain.FindingExpired:
			expiredCount++
		}
	}

	matchedFindings, matchedCorrections := matchAuditHits(windowFindings, corrections)

	var actedOrHit, decided cohort
	for _, f := range windowFindings {
		matchedCorr, isHit := matchedFindings[f.ID]
		switch {
		case f.State == domain.FindingActed || isHit:
			actedOrHit.count++
			decided.count++
			if f.DossierID != "" {
				actedOrHit.dossiers = append(actedOrHit.dossiers, f.DossierID)
				decided.dossiers = append(decided.dossiers, f.DossierID)
			}
			addFindingEvidence(f.ID, evidence, &actedOrHit)
			addFindingEvidence(f.ID, evidence, &decided)
			if isHit {
				actedOrHit.addEvent(matchedCorr)
			}
		case f.State == domain.FindingDismissed, f.State == domain.FindingExpired:
			decided.count++
			if f.DossierID != "" {
				decided.dossiers = append(decided.dossiers, f.DossierID)
			}
			addFindingEvidence(f.ID, evidence, &decided)
		}
	}
	prec := toMetricReading(
		rate(AuditPrecision, actedOrHit, decided, asOf, "no decided or expired findings in the window"),
		"diagnostic",
	)

	var hits, allCorr cohort
	for _, c := range corrections {
		allCorr.count++
		allCorr.addEvent(c.Event)
		if c.DossierID != "" {
			allCorr.dossiers = append(allCorr.dossiers, c.DossierID)
		}
		if f, ok := matchedCorrections[c.Event.EventID]; ok {
			hits.count++
			hits.addEvent(c.Event)
			if f.DossierID != "" {
				hits.dossiers = append(hits.dossiers, f.DossierID)
			}
			addFindingEvidence(f.ID, evidence, &hits)
		}
	}
	catchRate := toMetricReading(
		rate(AuditCatchRate, hits, allCorr, asOf, "no human active corrections in the window"),
		"diagnostic",
	)

	findingsPer100 := domain.Unavailable[float64]("no confirmed dossiers in the window", asOf)
	if confirmed.count > 0 {
		findingsPer100 = domain.Measured(100.0*float64(len(windowFindings))/float64(confirmed.count), asOf)
	}

	var missed, reviewed cohort
	for _, s := range samples {
		if (s.State != domain.BlindSampleReviewedClean && s.State != domain.BlindSampleMissedDrift) ||
			s.ReviewedAt == nil || !InWindow(*s.ReviewedAt, window) {
			continue
		}
		reviewed.count++
		if s.DossierID != "" {
			reviewed.dossiers = append(reviewed.dossiers, s.DossierID)
		}
		addBlindSampleEvidence(s.ID, evidence, &reviewed)
		if s.State == domain.BlindSampleMissedDrift {
			missed.count++
			if s.DossierID != "" {
				missed.dossiers = append(missed.dossiers, s.DossierID)
			}
			addBlindSampleEvidence(s.ID, evidence, &missed)
		}
	}
	missRate := toMetricReading(
		rate(BlindSampleMissRate, missed, reviewed, asOf, "no reviewed blind samples in the window"),
		"diagnostic",
	)

	health := domain.AuditHealthReading{
		Precision:               prec,
		CatchRate:               catchRate,
		FindingsPer100Dossiers:  findingsPer100,
		BlindSampleMissRate:     missRate,
		L3ProvisionalDismissals: l3Prov,
		HumanVerbatimDismissals: humanVerb,
		ExpiredFindings:         expiredCount,
	}
	ev := mergeEvidence(prec.Evidence, catchRate.Evidence, missRate.Evidence, allFindingEv.evidence)
	return health, ev
}

func addFindingEvidence(id domain.ID, evidence evidenceIndex, c *cohort) {
	evidence.add(c, id, findingEvidenceKinds...)
}

func addBlindSampleEvidence(id domain.ID, evidence evidenceIndex, c *cohort) {
	evidence.add(c, id, domain.EventBlindSampleSelected, domain.EventBlindSampleReviewed)
}
