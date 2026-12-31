package metrics

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

type evidenceKey struct {
	kind domain.EventKind
	id   domain.ID
}

type evidenceIndex map[evidenceKey][]*domain.AuditRow

func indexEvidence(events []domain.AuditRow, kinds []domain.EventKind) evidenceIndex {
	index := make(evidenceIndex)
	for i := range events {
		event := &events[i]
		if !slices.Contains(kinds, event.Kind) {
			continue
		}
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
			c.addEvent(*event)
		}
	}
}

func (e evidenceIndex) at(kind domain.EventKind, id domain.ID, at time.Time, c *cohort) {
	for _, event := range e[evidenceKey{kind, id}] {
		if event.At.Equal(at) {
			c.addEvent(*event)
		}
	}
}

func confirmations(dossiers []domain.Dossier, evidence evidenceIndex, window domain.TimeRange, byBasis map[domain.ConfirmBasis]int) cohort {
	var confirmed cohort
	for _, d := range dossiers {
		if d.State != domain.DossierConfirmed || d.ConfirmedAt == nil || !InWindow(*d.ConfirmedAt, window) {
			continue
		}
		if byBasis != nil && d.ConfirmBasis != nil {
			byBasis[*d.ConfirmBasis]++
		}
		confirmed.addConfirmation(d, evidence)
	}
	return confirmed
}

// confirmationCohorts also returns why the mature cohort is empty. An item is followed from its
// first confirmation, so a reopened one stays in the cohort it escaped from.
func confirmationCohorts(dossiers []domain.Dossier, evidence evidenceIndex, report *Report) (confirmed, mature, defects cohort, immature string) {
	report.ConfirmedByBasis = map[domain.ConfirmBasis]int{
		domain.ConfirmProbe: 0,
		domain.ConfirmHuman: 0,
	}
	confirmed = confirmations(dossiers, evidence, report.Window, report.ConfirmedByBasis)
	matureWindow := report.Window
	if !matureWindow.From.IsZero() {
		matureWindow.From = matureWindow.From.Add(-DefectMaturity)
	}
	if !matureWindow.To.IsZero() {
		matureWindow.To = matureWindow.To.Add(-DefectMaturity)
	}
	var firstMature time.Time
	for _, dossier := range dossiers {
		at, confirmation := firstConfirmation(dossier, evidence)
		if at.IsZero() {
			continue
		}
		end := at.Add(DefectMaturity)
		if end.After(report.AsOf) {
			if firstMature.IsZero() || end.Before(firstMature) {
				firstMature = end
			}
			continue
		}
		if !InWindow(at, matureWindow) {
			continue
		}
		if dossier.ConfirmedAt != nil && dossier.ConfirmedAt.Equal(at) {
			mature.addConfirmation(dossier, evidence)
		} else {
			mature.count++
			mature.dossiers = append(mature.dossiers, dossier.ID)
			if confirmation != nil {
				mature.addEvent(*confirmation)
			}
		}
		reported := false
		for _, kind := range []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened} {
			for _, event := range evidence[evidenceKey{kind, dossier.ID}] {
				if !event.At.Before(at) && event.At.Before(end) {
					defects.addEvent(*event)
					reported = true
				}
			}
		}
		if reported {
			defects.count++
		}
	}
	immature = "no mature confirmations for ledger-reported defects"
	if !firstMature.IsZero() {
		immature = ReasonCode("no_mature_confirmations", map[string]any{"days": int(DefectMaturity.Hours() / 24), "from": firstMature.Format(time.DateOnly)})
	}
	return confirmed, mature, defects, immature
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
		c.addEvent(*event)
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
	median.Reading.Value = new(MedianSorted(seconds))
	p95.Reading.Value = new(p95Sorted(seconds))
	return median, p95
}

// RuleComparisonProblem counts a problem once, even for an item still in rework.
func RuleComparisonProblem(ctx context.Context, r store.Reader, d domain.Dossier, cutoff time.Time) (bool, error) {
	problem, err := PostMergeProblem(ctx, r, d, d.CreatedAt, cutoff)
	if err != nil || problem {
		return problem, err
	}
	effects, err := r.SideEffects(ctx, store.SideEffectFilter{DossierID: &d.ID})
	if err != nil {
		return false, err
	}
	committed := make(map[domain.ID]domain.SideEffect)
	for _, se := range effects {
		if se.Action == domain.ActionMerge && se.State == domain.SideEffectCommitted && se.ResultRef != "" && !se.UpdatedAt.After(cutoff) {
			committed[domain.ID(se.OpID)] = se
		}
	}
	if len(committed) == 0 {
		return false, nil
	}

	window := domain.TimeRange{From: d.CreatedAt, To: cutoff.Add(time.Microsecond)}
	rows, err := r.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Window: window,
		Kinds: []domain.EventKind{domain.EventRunLeased, domain.EventDossierStateChanged,
			domain.EventSideEffectCommitted, domain.EventProbeRecorded, domain.EventVerdictRecorded,
			domain.EventIntentRevised, domain.EventDossierReopened},
		// A later revision can be the only record of which checks the earlier goal required.
		HistoryKinds: []domain.EventKind{domain.EventIntentRevised, domain.EventDossierReopened},
	})
	if err != nil {
		return false, err
	}
	failures, err := deliveryFailures(ctx, r, d, window, rows)
	if err != nil || len(failures) == 0 {
		return false, err
	}
	// Walk backwards so only later failures count, even on the same clock tick.
	// A person may record a landing first and name its commit in a second event.
	failed := make(map[deliveryKey]bool)
	for i, row := range slices.Backward(rows) {
		switch row.Kind {
		case domain.EventProbeRecorded, domain.EventVerdictRecorded:
			if key, ok := failures[row.EntityID]; ok {
				failed[key] = true
			}
		case domain.EventSideEffectCommitted:
			se, ok := committed[row.EntityID]
			if !ok {
				continue
			}
			delete(committed, row.EntityID)
			hash := dispatch.PublishedDelivery(se.RunID, rows[:i])
			if failed[deliveryKey{se.IntentRev, hash}] {
				return true, nil
			}
		}
	}
	return false, nil
}

type deliveryKey struct {
	rev  domain.Revision
	hash domain.Hash
}

func deliveryFailures(ctx context.Context, r store.Reader, d domain.Dossier, window domain.TimeRange, rows []domain.AuditRow) (map[domain.ID]deliveryKey, error) {
	intents := map[domain.Revision]domain.Intent{d.Intent.Rev: d.Intent}
	for _, row := range rows {
		if row.Kind != domain.EventIntentRevised && row.Kind != domain.EventDossierReopened {
			continue
		}
		for _, change := range row.Detail.Changes {
			if change.Field == "intent" {
				var before domain.Intent
				if err := json.Unmarshal(change.Before, &before); err != nil {
					return nil, err
				}
				intents[before.Rev] = before
			}
		}
	}
	probes, err := r.ProbeResultsIn(ctx, d.ID, window)
	if err != nil {
		return nil, err
	}
	failures := make(map[domain.ID]deliveryKey)
	for _, p := range probes {
		if p.Result == domain.VerificationFail && (p.CheckID == domain.ScopedCheckID ||
			slices.ContainsFunc(intents[p.IntentRev].Acceptance, func(c domain.Check) bool {
				return c.ID == p.CheckID && c.Required
			})) {
			failures[p.ID] = deliveryKey{p.IntentRev, p.DeliverySHA256}
		}
	}
	verdicts, err := r.VerdictsIn(ctx, d.ID, window)
	if err != nil {
		return nil, err
	}
	for _, v := range verdicts {
		if v.Decision == domain.DecisionReject && (v.DeniedAt == nil || !v.DeniedAt.Before(window.To)) {
			failures[v.ID] = deliveryKey{v.IntentRev, v.ArtifactSHA256}
		}
	}
	return failures, nil
}

// PostMergeProblem reads the evidence shared with the post-confirmation waste comparison.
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
