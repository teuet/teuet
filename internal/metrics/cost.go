package metrics

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

// costMetrics reports cost per confirmed dossier and the meta-overhead share (SPEC §13.1, §13.3).
// A run intersects the half-open window when its lifetime overlaps [From, To). An open run
// overlaps every window that starts after it began. Settled cost counts only when EndedAt
// falls inside the window, Cost is finite and non-negative, and CostBasis is measured.
// Unsettled runs are left out of the sum and reported through Ratio (settled/total runs) when coverage is partial;
// a reading is unavailable (K7) only when no intersecting run is settled.
// Shadow runs are isolated from primary metrics (SPEC §6.4–§6.5) and counted only as meta
// overhead in meta_overhead_share (SPEC §13.3). Coordinator, auditor, and proposer cost is meta.
// Worker, reviewer, verifier, and merge cost stays in the execution total.
func costMetrics(runs []domain.Run, confirmed cohort, evidence evidenceIndex, window domain.TimeRange, asOf time.Time) (Measurement, Measurement, *domain.MetaOverheadTotals) {
	var primaryMissing, shareMissing []domain.ID
	var primaryTotal, shareTotal, meta float64
	var shareNames []domain.ID
	var primaryEvidence, shareEvidence cohort
	shareSettledCount, primarySettledCount := 0, 0
	for _, run := range runs {
		if !runOverlaps(run, window) {
			continue
		}
		isShadow := run.ShadowProposalID != nil
		if run.EndedAt != nil {
			evidence.at(domain.EventRunCompleted, run.ID, *run.EndedAt, &shareEvidence)
			evidence.at(domain.EventRunReceipt, run.ID, *run.EndedAt, &shareEvidence)
			if !isShadow {
				evidence.at(domain.EventRunCompleted, run.ID, *run.EndedAt, &primaryEvidence)
				evidence.at(domain.EventRunReceipt, run.ID, *run.EndedAt, &primaryEvidence)
			}
		}
		amount, settled := settledAmount(run, window)
		if !settled {
			shareMissing = append(shareMissing, run.ID)
			if !isShadow {
				primaryMissing = append(primaryMissing, run.ID)
			}
			continue
		}
		shareSettledCount++
		shareTotal += amount
		if isMetaRun(run) {
			meta += amount
		}
		if !isShadow {
			primaryTotal += amount
			primarySettledCount++
		}
		if run.DossierID != nil {
			shareNames = append(shareNames, *run.DossierID)
		}
	}
	cost := measurement(CostPerConfirmed, asOf, confirmed, cohort{evidence: primaryEvidence.evidence})
	share := measurement(MetaOverheadShare, asOf, cohort{
		count:    shareSettledCount,
		dossiers: shareNames,
		evidence: shareEvidence.evidence,
	}, cohort{})
	primaryRuns := primarySettledCount + len(primaryMissing)
	switch {
	case primaryRuns > 0 && primarySettledCount == 0:
		cost.Reading.Unavailable = missingCostReason(primaryMissing)
	case confirmed.count == 0:
		cost.Reading.Unavailable = "no confirmed dossiers in the window"
	default:
		cost.Reading.Value = new(primaryTotal / float64(confirmed.count))
		if primarySettledCount < primaryRuns {
			cost.Ratio = &Ratio{Numerator: primarySettledCount, Denominator: primaryRuns}
		}
	}
	share.SampleSize = shareSettledCount + len(shareMissing)
	switch {
	case shareSettledCount == 0 && len(shareMissing) > 0:
		share.Reading.Unavailable = missingCostReason(shareMissing)
	case shareSettledCount == 0:
		share.Reading.Unavailable = "no settled cost in the window"
	case shareTotal == 0:
		share.Reading.Unavailable = "settled cost in the window is zero"
	default:
		share.Reading.Value = new(meta / shareTotal)
		if len(shareMissing) > 0 {
			share.Ratio = &Ratio{Numerator: shareSettledCount, Denominator: share.SampleSize}
		}
	}
	// totals carries the exact settled-cost and meta-cost sums share's own Value was divided from
	// (SPEC §13.3): any per-Objective breakdown built against these two numbers, rather than its
	// own re-summed total, shares meta_overhead_share's one denominator, so its parts sum back to
	// the headline instead of drifting from it (K4 — computed once, here, not reconstructed by a
	// reader). nil when the headline itself has nothing settled to report.
	var totals *domain.MetaOverheadTotals
	if shareSettledCount > 0 && shareTotal != 0 {
		totals = &domain.MetaOverheadTotals{SettledUSD: shareTotal, MetaUSD: meta}
	}
	return cost, share, totals
}

func runOverlaps(run domain.Run, window domain.TimeRange) bool {
	if !window.To.IsZero() && !run.StartedAt.Before(window.To) {
		return false
	}
	if run.EndedAt == nil || window.From.IsZero() {
		return true
	}
	return !run.EndedAt.Before(window.From)
}

func settledAmount(run domain.Run, window domain.TimeRange) (float64, bool) {
	if run.EndedAt == nil || run.Cost == nil || run.CostBasis == nil || *run.CostBasis != domain.BasisMeasured {
		return 0, false
	}
	if !InWindow(*run.EndedAt, window) {
		return 0, false
	}
	amount := *run.Cost
	if amount < 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
		return 0, false
	}
	return amount, true
}

func isMetaRun(run domain.Run) bool {
	return domain.MetaRole(run.Role) || run.ShadowProposalID != nil || run.SampleReview()
}

// dossierCosts reports per-dossier attributable cost in the window alongside fleet cost per confirmed dossier (SPEC §13.1).
func dossierCosts(dossiers []domain.Dossier, runs []domain.Run, window domain.TimeRange, asOf time.Time) []domain.DossierCostRow {
	dossierByID := make(map[domain.ID]domain.Dossier, len(dossiers))
	included := make(map[domain.ID]bool)
	for _, d := range dossiers {
		dossierByID[d.ID] = d
		if d.State == domain.DossierConfirmed && d.ConfirmedAt != nil && InWindow(*d.ConfirmedAt, window) {
			included[d.ID] = true
		}
	}
	runsByDossier := make(map[domain.ID][]domain.Run)
	for _, run := range runs {
		if run.DossierID == nil || run.ShadowProposalID != nil || !runOverlaps(run, window) {
			continue
		}
		runsByDossier[*run.DossierID] = append(runsByDossier[*run.DossierID], run)
		included[*run.DossierID] = true
	}
	ids := make([]domain.ID, 0, len(included))
	for id := range included {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, cmp.Compare)

	rows := make([]domain.DossierCostRow, 0, len(ids))
	for _, id := range ids {
		dRuns := runsByDossier[id]
		row := domain.DossierCostRow{
			DossierID: id,
			Handle:    dossierByID[id].Handle.Handle,
			Title:     dossierByID[id].DisplayTitle(),
			State:     dossierByID[id].State,
			RunCount:  len(dRuns),
		}
		var total, meta float64
		var missing []domain.ID
		for _, run := range dRuns {
			amount, settled := settledAmount(run, window)
			if !settled {
				missing = append(missing, run.ID)
				continue
			}
			total += amount
			if isMetaRun(run) {
				meta += amount
			}
		}
		if len(dRuns) > 0 && len(missing) == len(dRuns) {
			reason := missingCostReason(missing)
			row.CostUSD = domain.Unavailable[float64](reason, asOf)
			row.MetaUSD = domain.Unavailable[float64](reason, asOf)
		} else {
			row.CostUSD = domain.Measured(total, asOf)
			row.MetaUSD = domain.Measured(meta, asOf)
		}
		rows = append(rows, row)
	}
	return rows
}

func missingCostReason(ids []domain.ID) string {
	slices.Sort(ids)
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = string(id)
	}
	return "run cost is unavailable for " + strings.Join(parts, ", ")
}
