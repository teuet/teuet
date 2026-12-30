package metrics

import (
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

type elapsedPart struct {
	name string
	role domain.RunRole
}

// Active parts follow precedence, with waiting at index zero for display.
var elapsedParts = [...]elapsedPart{
	{name: "waiting"},
	{"writing", domain.RunWorker},
	{"checks", domain.RunVerifier},
	{"review", domain.RunReviewer},
	{"merge", domain.RunMerge},
}

func itemElapsed(dossiers []domain.Dossier, runs []domain.Run, evidence evidenceIndex, window domain.TimeRange, asOf time.Time) (domain.ItemElapsedWindow, domain.Evidence) {
	type item struct {
		at   time.Time
		runs []*domain.Run
	}
	items := make(map[domain.ID]*item)
	var facts cohort
	for _, d := range dossiers {
		at, event := firstConfirmation(d, evidence)
		if at.IsZero() || !InWindow(at, window) {
			continue
		}
		items[d.ID] = &item{at: at}
		if event != nil {
			facts.addEvent(*event)
		}
	}
	for i := range runs {
		run := &runs[i]
		if run.Kind != domain.KindItem || run.LeasedAt == nil {
			continue
		}
		if item := items[*run.DossierID]; item != nil && !run.LeasedAt.After(item.at) {
			item.runs = append(item.runs, run)
		}
	}

	out := domain.ItemElapsedWindow{Confirmed: len(items)}
	whole := make([]float64, 0, len(items))
	var seconds [len(elapsedParts)][]float64
	for _, item := range items {
		start := item.at
		hasStart := false
		for _, run := range item.runs {
			if run.Role == domain.RunWorker {
				if run.LeasedAt.Before(start) {
					start = *run.LeasedAt
				}
				hasStart = true
			}
		}
		if !hasStart {
			continue
		}
		whole = append(whole, item.at.Sub(start).Seconds())
		for i, duration := range elapsedByPart(item.runs, start, item.at, evidence, &facts) {
			seconds[i] = append(seconds[i], duration.Seconds())
		}
	}
	out.Measured = len(whole)
	out.P90Seconds = domain.Unavailable[float64]("fewer than 5 items with a recorded worker start", asOf)
	if len(whole) == 0 {
		reason := "no first confirmations in the window"
		if out.Confirmed != 0 {
			reason = "no confirmed items with a recorded worker start"
		}
		out.MedianSeconds = domain.Unavailable[float64](reason, asOf)
		return out, facts.evidence
	}
	slices.Sort(whole)
	out.MedianSeconds = domain.Measured(MedianSorted(whole), asOf)
	if n := len(whole); n >= 5 {
		out.P90Seconds = domain.Measured(whole[n-1-n/10], asOf) // nearest rank: ceil(0.9*n)
	}
	for i, part := range elapsedParts {
		slices.Sort(seconds[i])
		var total float64
		for _, value := range seconds[i] {
			total += value
		}
		out.Parts = append(out.Parts, domain.ItemElapsedPart{Name: part.name, MedianSeconds: MedianSorted(seconds[i]), TotalSeconds: total})
	}
	return out, facts.evidence
}

func firstConfirmation(d domain.Dossier, evidence evidenceIndex) (time.Time, *domain.AuditRow) {
	var first *domain.AuditRow
	for _, event := range evidence[evidenceKey{domain.EventDossierStateChanged, d.ID}] {
		if isConfirmation(event) && (first == nil || event.At.Before(first.At)) {
			first = &event
		}
	}
	if first != nil {
		return first.At, first
	}
	if d.ConfirmedAt != nil && len(evidence[evidenceKey{domain.EventDossierReopened, d.ID}]) == 0 {
		return *d.ConfirmedAt, nil
	}
	return time.Time{}, nil
}

func isConfirmation(event domain.AuditRow) bool {
	return event.Kind == domain.EventDossierStateChanged && (event.Detail.ReasonCode == "acceptance_satisfied" ||
		slices.ContainsFunc(event.Detail.Changes, func(ch domain.FieldChange) bool {
			return ch.Field == "state" && string(ch.After) == `"confirmed"`
		}))
}

func elapsedByPart(runs []*domain.Run, start, confirmed time.Time, evidence evidenceIndex, facts *cohort) [len(elapsedParts)]time.Duration {
	type boundary struct {
		at    time.Time
		part  int
		delta int
	}
	bounds := make([]boundary, 0, 2*len(runs)+1)
	for _, run := range runs {
		part := slices.IndexFunc(elapsedParts[:], func(p elapsedPart) bool { return p.role == run.Role })
		if part < 1 {
			continue
		}
		from, to := *run.LeasedAt, confirmed
		if from.Before(start) {
			from = start
		}
		if run.EndedAt != nil && run.EndedAt.Before(to) {
			to = *run.EndedAt
		}
		if to.After(from) {
			bounds = append(bounds, boundary{from, part, 1}, boundary{to, part, -1})
		}
		if to.After(from) || (run.Role == domain.RunWorker && run.LeasedAt.Equal(start)) {
			evidence.add(facts, run.ID, domain.EventRunLeased, domain.EventRunCompleted, domain.EventRunReceipt)
		}
	}
	bounds = append(bounds, boundary{at: confirmed})
	slices.SortFunc(bounds, func(a, b boundary) int { return a.at.Compare(b.at) })
	var totals [len(elapsedParts)]time.Duration
	var live [len(elapsedParts)]int
	prev := start
	for _, b := range bounds {
		part := 0
		for i, n := range live[1:] {
			if n > 0 {
				part = i + 1
				break
			}
		}
		totals[part] += b.at.Sub(prev)
		live[b.part] += b.delta
		prev = b.at
	}
	return totals
}
