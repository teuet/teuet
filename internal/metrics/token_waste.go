package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	TokenWasteRoot      = "token_waste:"
	TokenWasteShareRoot = TokenWasteRoot + "share:"
	TokenWasteBaseline  = 7 * 24 * time.Hour
	roundMedianMultiple = 3
)

type wasteKind struct {
	role domain.RunRole
	work string
	tier domain.ComplexityTier
}

func roundKind(d domain.Dossier, r domain.Run) wasteKind {
	k := wasteKind{role: r.Role, work: d.TaskType}
	if d.ComplexityTier != nil {
		k.tier = *d.ComplexityTier
	}
	return k
}

type wasteShare struct {
	domain.TokenWasteShare
	parts          map[string]*domain.TokenWastePart
	workers        int64
	workersMissing bool
	supervisors    map[domain.ID]domain.TokenWasteRun
}

func (s *wasteShare) add(cause string, r domain.TokenWasteRun, tokens int64) {
	if tokens <= 0 {
		return
	}
	p := s.parts[cause]
	if p == nil {
		p = &domain.TokenWastePart{Cause: cause}
		s.parts[cause] = p
	}
	p.Tokens += tokens
	s.Waste += tokens
	r.Waste = tokens
	p.Runs = append(p.Runs, r)
	slices.SortFunc(p.Runs, func(a, b domain.TokenWasteRun) int {
		return cmp.Or(cmp.Compare(b.Waste, a.Waste), cmp.Compare(a.RunID, b.RunID), cmp.Compare(a.Session, b.Session))
	})
	if len(p.Runs) > 3 {
		p.Runs = p.Runs[:3]
	}
}

func (s *wasteShare) round(d domain.Dossier, r domain.Run, round int, repeat string, median *float64) {
	if !tokenRound(r) {
		return
	}
	s.FinishedRounds++
	if median == nil {
		s.KindUnmeasured++
	}
	if r.Tokens == nil {
		s.Unmeasured++
		s.workersMissing = s.workersMissing || r.Role == domain.RunWorker
		return
	}
	if r.Role == domain.RunWorker {
		s.workers += *r.Tokens
	}
	tokens := *r.Tokens
	evidence := domain.TokenWasteRun{Item: d.ID, Handle: d.Handle.Handle, Round: round, RunID: r.ID,
		Tokens: tokens, ModelCalls: r.Turns, MedianTokensPerCall: r.MedianStepTokens, BeforeFirstWrite: r.TokensBeforeFirstWrite}
	var waiting, history int64
	if r.WaitingTokens != nil {
		waiting = min(tokens, *r.WaitingTokens)
	}
	if r.MedianStepTokens != nil && *r.MedianStepTokens > audit.TokenWasteHistoryMedian &&
		r.PeakStepTokens != nil && r.CacheRead != nil {
		history = max(0, min(tokens, *r.CacheRead)-min(tokens, *r.PeakStepTokens)-waiting)
	}
	if waiting <= tokens/audit.TokenWasteWaitDivisor {
		waiting = 0
	}
	s.add("waiting for commands", evidence, waiting)
	s.add("a long history", evidence, history)
	left := tokens - waiting - history
	switch {
	case repeat != "":
		s.add(repeat, evidence, left)
	case median != nil:
		allowance := roundMedianMultiple * (*median)
		if allowance < float64(left) {
			s.add("rounds above their kind", evidence, left-int64(allowance+0.5))
		}
	}
}

func tokenRound(r domain.Run) bool {
	return r.Role == domain.RunWorker || r.Role == domain.RunReviewer
}

func noRoundResult(r domain.Run) bool {
	return r.Outcome != nil && (*r.Outcome == domain.RunFailed || *r.Outcome == domain.RunCancelled || *r.Outcome == domain.RunLeaseLost)
}

func recentWaste(at, end time.Time, window time.Duration) bool {
	return !end.After(at) && end.After(at.Add(-window))
}

// MeasureTokenWaste attributes the last day's tokens once and ranks each part's contributors.
// The seven-day reference is shared across the project. Earlier runs of today's items
// supply round numbers and prior reviews.
func MeasureTokenWaste(dossiers []domain.Dossier, runs []domain.Run, usage []domain.AuditRow, at time.Time) []domain.TokenWasteShare {
	byItem := make(map[domain.ID][]domain.Run)
	items := make(map[domain.ID]domain.Dossier, len(dossiers))
	for _, d := range dossiers {
		items[d.ID] = d
	}
	recentItems := map[domain.ID]bool{}
	for _, r := range runs {
		if r.DossierID != nil && r.LeasedAt != nil && r.EndedAt != nil && recentWaste(at, *r.EndedAt, audit.TokenWasteWindow) {
			recentItems[*r.DossierID] = true
		}
	}
	samples := map[wasteKind][]float64{}
	for _, r := range runs {
		if r.DossierID == nil || r.LeasedAt == nil || r.EndedAt == nil || r.EndedAt.After(at) || r.Kind.In(domain.KindShadow, domain.KindSample) {
			continue
		}
		d, ok := items[*r.DossierID]
		if !ok {
			continue
		}
		if r.Tokens != nil && tokenRound(r) && recentWaste(at, *r.EndedAt, TokenWasteBaseline) {
			k := roundKind(d, r)
			samples[k] = append(samples[k], float64(*r.Tokens))
		}
		if recentItems[d.ID] {
			byItem[d.ID] = append(byItem[d.ID], r)
		}
	}
	medians := map[wasteKind]*float64{}
	for k, tokens := range samples {
		if len(tokens) >= audit.TokenWasteMinSample {
			slices.Sort(tokens)
			medians[k] = new(medianSorted(tokens))
		}
	}
	shares := map[domain.ID]*wasteShare{}
	share := func(owner domain.ID) *wasteShare {
		if shares[owner] == nil {
			shares[owner] = &wasteShare{TokenWasteShare: domain.TokenWasteShare{Owner: owner}, parts: map[string]*domain.TokenWastePart{}, supervisors: map[domain.ID]domain.TokenWasteRun{}}
		}
		return shares[owner]
	}
	for id, runs := range byItem {
		d := items[id]
		slices.SortFunc(runs, func(a, b domain.Run) int {
			return cmp.Or(a.QueuedAt.Compare(b.QueuedAt), cmp.Compare(a.ID, b.ID))
		})
		round, reviewed := 0, false
		for _, r := range runs {
			var repeat string
			switch {
			case r.Role == domain.RunWorker:
				round++
				switch r.Cause {
				case domain.RunCauseRejected, domain.RunCauseConflict, domain.RunCauseFailedCheck:
					repeat = "rounds repeated after " + strings.ReplaceAll(string(r.Cause), "_", " ")
				case domain.RunCauseFirst, domain.RunCauseGoalChanged:
					reviewed = false
				}
			case r.Role == domain.RunReviewer && !r.CommentReview():
				if reviewed {
					repeat = "repeated reviews"
				}
				reviewed = reviewed || !noRoundResult(r)
			}
			if !recentWaste(at, *r.EndedAt, audit.TokenWasteWindow) {
				continue
			}
			s := share(d.Owner)
			if r.Tokens != nil {
				s.Total += *r.Tokens
			}
			if repeat != "" && tokenRound(r) {
				s.RepeatedRounds++
			}
			if noRoundResult(r) {
				repeat = "rounds without a result"
			}
			s.round(d, r, max(round, 1), repeat, medians[roundKind(d, r)])
		}
	}
	for _, ev := range usage {
		up := ev.Detail.TokenIncrease
		if ev.Kind != domain.EventHostedTokenUsage || up == nil || up.Tokens == nil || !recentWaste(at, ev.At, audit.TokenWasteWindow) {
			continue
		}
		s := share(ev.EntityID)
		id := cmp.Or(domain.ID(up.Session), ev.EventID)
		r, exists := s.supervisors[id]
		if !exists {
			r.Session, r.Item = id, up.Item
		} else if r.Item != up.Item {
			r.Item = ""
		}
		r.Tokens += *up.Tokens
		s.Total += *up.Tokens
		s.supervisors[id] = r
	}
	var result []domain.TokenWasteShare
	for _, owner := range slices.Sorted(maps.Keys(shares)) {
		s := shares[owner]
		s.finish()
		result = append(result, s.TokenWasteShare)
	}
	return result
}

func (s *wasteShare) finish() {
	noWorkerTokens := s.workers == 0 && s.workersMissing && len(s.supervisors) > 0
	if !noWorkerTokens {
		allowance := s.workers * audit.TokenWasteSupervisorPercent / 100
		// Spend the allowance on the smallest sessions first.
		sessions := slices.SortedFunc(maps.Values(s.supervisors), func(a, b domain.TokenWasteRun) int {
			return cmp.Or(cmp.Compare(a.Tokens, b.Tokens), cmp.Compare(a.Session, b.Session))
		})
		for _, r := range sessions {
			covered := min(allowance, r.Tokens)
			allowance -= covered
			s.add("supervisor excess", r, r.Tokens-covered)
		}
	}
	switch {
	case s.FinishedRounds < audit.TokenWasteMinSample:
		s.Unavailable = fmt.Sprintf("%d finished rounds, %d needed", s.FinishedRounds, audit.TokenWasteMinSample)
	case s.Total == 0:
		s.Unavailable = "no run reported tokens"
	case noWorkerTokens:
		s.Unavailable = "no worker run reported tokens"
	}
	if s.Total > 0 {
		s.Share = 100 * float64(s.Waste) / float64(s.Total)
	}
	for _, p := range slices.SortedFunc(maps.Values(s.parts), func(a, b *domain.TokenWastePart) int {
		return cmp.Or(cmp.Compare(b.Tokens, a.Tokens), cmp.Compare(a.Cause, b.Cause))
	}) {
		p.Share = 100 * float64(p.Tokens) / float64(s.Total)
		s.Parts = append(s.Parts, *p)
	}
}

// TokenWasteUsage reads only hosted usage in the detector's reporting window.
func TokenWasteUsage(ctx context.Context, rd store.Reader, at time.Time) ([]domain.AuditRow, error) {
	return rd.Audit(ctx, store.AuditFilter{Window: domain.TimeRange{
		From: at.Add(-audit.TokenWasteWindow), To: at.Add(time.Microsecond),
	}, Kinds: []domain.EventKind{domain.EventHostedTokenUsage}})
}

// WasteMeasures counts the owner's rounds and confirmations in the same day as the token reading.
func WasteMeasures(ctx context.Context, rd store.Reader, s domain.TokenWasteShare, until time.Time) (*domain.TokenWasteMeasures, error) {
	m := &domain.TokenWasteMeasures{
		Waste:    countedShare(s.Waste, s.Total, s.Unavailable == "" && s.Unmeasured == 0),
		Repeated: countedShare(int64(s.RepeatedRounds), int64(s.FinishedRounds), s.FinishedRounds >= audit.TokenWasteMinSample),
	}
	rows, err := rd.Audit(ctx, store.AuditFilter{
		Kinds:  []domain.EventKind{domain.EventDossierStateChanged},
		Window: domain.TimeRange{From: until.Add(-audit.TokenWasteWindow).Add(time.Microsecond), To: until.Add(time.Microsecond)},
	})
	if err != nil {
		return nil, err
	}
	confirmed := map[domain.ID]time.Time{}
	for _, row := range rows {
		if row.DossierID != nil && slices.ContainsFunc(row.Detail.Changes, func(ch domain.FieldChange) bool {
			return ch.Field == "state" && string(ch.After) == `"confirmed"`
		}) {
			if _, seen := confirmed[*row.DossierID]; !seen {
				confirmed[*row.DossierID] = row.At
			}
		}
	}
	if len(confirmed) == 0 {
		return m, nil
	}
	items, err := rd.DossiersByID(ctx, slices.Collect(maps.Keys(confirmed)))
	if err != nil {
		return nil, err
	}
	var count, total int64
	for _, d := range items {
		if d.Owner != s.Owner {
			continue
		}
		total++
		bad, err := PostMergeProblem(ctx, rd, d, confirmed[d.ID], until)
		if err != nil {
			return nil, err
		}
		if bad {
			count++
		}
	}
	m.Problems = countedShare(count, total, total >= audit.TokenWasteMinSample)
	return m, nil
}

func countedShare(count, total int64, measured bool) domain.CountedShare {
	s := domain.CountedShare{Count: count, Total: total}
	if measured && total > 0 {
		s.Percent = new(100 * float64(count) / float64(total))
	}
	return s
}

// TokenWasteChanges projects each answer and its last recorded follow-up from the ledger.
func TokenWasteChanges(rows []domain.AuditRow) ([]domain.TokenWasteChange, error) {
	var changes []domain.TokenWasteChange
	latest := map[domain.ID]int{}
	for _, row := range rows {
		if row.EntityKind != domain.EntityAlert || !strings.HasPrefix(row.Detail.ReasonCode, TokenWasteRoot) {
			continue
		}
		for _, field := range row.Detail.Changes {
			if field.Field != "answer" {
				continue
			}
			change := domain.TokenWasteChange{AlertID: row.EntityID}
			if err := json.Unmarshal(field.After, &change.AlertAnswer); err != nil {
				return nil, err
			}
			if change.Option != "changed" {
				continue
			}
			if i, ok := latest[row.EntityID]; ok && row.Detail.ReasonCode != TokenWasteRoot+"changed" && changes[i].At.Equal(change.At) {
				changes[i] = change
				continue
			}
			latest[row.EntityID] = len(changes)
			changes = append(changes, change)
		}
	}
	return changes, nil
}
