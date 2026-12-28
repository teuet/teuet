package metrics

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type evidenceKey struct {
	kind domain.EventKind
	id   domain.ID
}

type evidenceIndex map[evidenceKey][]domain.AuditRow

func indexEvidence(events []domain.AuditRow) evidenceIndex {
	index := make(evidenceIndex)
	for _, event := range events {
		id := event.EntityID
		if (event.Kind == domain.EventDossierStateChanged || event.Kind == domain.EventDefectReported || event.Kind == domain.EventDossierReopened) && event.DossierID != nil {
			id = *event.DossierID
		}
		key := evidenceKey{event.Kind, id}
		index[key] = append(index[key], event)
	}
	return index
}

func (e evidenceIndex) add(c *cohort, id domain.ID, kinds ...domain.EventKind) {
	for _, kind := range kinds {
		for _, event := range e[evidenceKey{kind, id}] {
			c.addEvent(event)
		}
	}
}

func (e evidenceIndex) at(kind domain.EventKind, id domain.ID, at time.Time, c *cohort) {
	for _, event := range e[evidenceKey{kind, id}] {
		if event.At.Equal(at) {
			c.addEvent(event)
		}
	}
}

func confirmationCohorts(dossiers []domain.Dossier, evidence evidenceIndex, report *Report) (confirmed, mature, defects cohort) {
	report.ConfirmedByBasis = map[domain.ConfirmBasis]int{
		domain.ConfirmProbe: 0,
		domain.ConfirmHuman: 0,
	}
	matureWindow := report.Window
	if !matureWindow.From.IsZero() {
		matureWindow.From = matureWindow.From.Add(-DefectMaturity)
	}
	if !matureWindow.To.IsZero() {
		matureWindow.To = matureWindow.To.Add(-DefectMaturity)
	}
	for _, dossier := range dossiers {
		if dossier.State != domain.DossierConfirmed || dossier.ConfirmedAt == nil {
			continue
		}
		at := *dossier.ConfirmedAt
		if InWindow(at, report.Window) {
			if dossier.ConfirmBasis != nil {
				report.ConfirmedByBasis[*dossier.ConfirmBasis]++
			}
			confirmed.addConfirmation(dossier, evidence)
		}
		end := at.Add(DefectMaturity)
		if end.After(report.AsOf) || !InWindow(at, matureWindow) {
			continue
		}
		mature.addConfirmation(dossier, evidence)
		reported := false
		for _, kind := range []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened} {
			for _, event := range evidence[evidenceKey{kind, dossier.ID}] {
				if !event.At.Before(at) && event.At.Before(end) {
					defects.addEvent(event)
					reported = true
				}
			}
		}
		if reported {
			defects.count++
		}
	}
	return confirmed, mature, defects
}

func (c *cohort) addConfirmation(dossier domain.Dossier, evidence evidenceIndex) {
	c.count++
	c.dossiers = append(c.dossiers, dossier.ID)
	if dossier.Delivery != nil {
		c.evidence.ArtifactHashes = append(c.evidence.ArtifactHashes, dossier.Delivery.ArtifactSHA256)
	}
	for _, event := range evidence[evidenceKey{domain.EventDossierStateChanged, dossier.ID}] {
		if !event.At.Equal(*dossier.ConfirmedAt) {
			continue
		}
		// Several lifecycle transitions can share one UTC timestamp. Where the audit has
		// the explicit state delta, only T4 supports membership in this cohort.
		if slices.ContainsFunc(event.Detail.Changes, func(change domain.FieldChange) bool {
			return change.Field == "state" && string(change.After) != `"confirmed"`
		}) {
			continue
		}
		c.addEvent(event)
	}
}

func askResponseTimes(asks []domain.Ask, evidence evidenceIndex, window domain.TimeRange, asOf time.Time) (Measurement, Measurement) {
	var samples cohort
	var seconds []float64
	for _, ask := range asks {
		if ask.ClosedAt == nil || !InWindow(*ask.ClosedAt, window) {
			continue
		}
		var closeKind domain.EventKind
		switch ask.State {
		case domain.AskAnswered:
			closeKind = domain.EventAskAnswered
		case domain.AskTimedOut:
			closeKind = domain.EventAskTimedOut
		default:
			continue
		}
		seconds = append(seconds, ask.ClosedAt.Sub(ask.OpenedAt).Seconds())
		samples.dossiers = append(samples.dossiers, ask.DossierIDs...)
		evidence.at(domain.EventAskOpened, ask.ID, ask.OpenedAt, &samples)
		evidence.at(closeKind, ask.ID, *ask.ClosedAt, &samples)
	}
	slices.Sort(seconds)
	n := len(seconds)
	samples.count = n
	median := measurement(AskResponseMedian, asOf, samples, cohort{})
	p95 := measurement(AskResponseP95, asOf, samples, cohort{})
	if n == 0 {
		median.Reading.Unavailable = "no Asks answered or timed out in the window"
		p95.Reading.Unavailable = median.Reading.Unavailable
		return median, p95
	}
	median.Reading.Value = new(medianSorted(seconds))
	p95.Reading.Value = new(p95Sorted(seconds))
	return median, p95
}

// PostMergeProblem includes manual defects, reopens, and repeated post-merge check failures.
func PostMergeProblem(ctx context.Context, r store.Reader, d domain.Dossier, from, cutoff time.Time) (bool, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Window: domain.TimeRange{From: from, To: cutoff.Add(time.Microsecond)},
		Kinds: []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened, domain.EventRuleApplied},
	})
	if err != nil {
		return false, err
	}
	wakePrefix := string(domain.WakePostMergeFailure) + ":"
	for _, row := range rows {
		if !row.At.After(cutoff) && (row.Kind != domain.EventRuleApplied || strings.HasPrefix(row.Detail.ReasonCode, wakePrefix)) {
			return true, nil
		}
	}
	asks, err := r.Asks(ctx, &d.ID)
	return slices.ContainsFunc(asks, func(a domain.Ask) bool {
		return a.Is(domain.AboutRegression) && !a.OpenedAt.Before(from) && !a.OpenedAt.After(cutoff)
	}), err
}
