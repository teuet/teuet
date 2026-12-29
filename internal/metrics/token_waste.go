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

type wasteWeight struct {
	tokens int64
	usd    float64
}

func (w wasteWeight) value(priced bool) float64 {
	if priced {
		return w.usd
	}
	return float64(w.tokens)
}

func (w wasteWeight) add(v wasteWeight) wasteWeight {
	return wasteWeight{w.tokens + v.tokens, w.usd + v.usd}
}

type wasteEvidence struct {
	domain.TokenWasteRun
	weight, waste wasteWeight
	unpriced      bool
}

type wastePart struct {
	weight wasteWeight
	runs   []wasteEvidence
}

type wasteShare struct {
	domain.TokenWasteShare
	total, waste, workers                   wasteWeight
	parts                                   map[string]*wastePart
	workersMissing                          bool
	supervisors                             map[domain.ID]wasteEvidence
	counted, unpricedRuns, unpricedSessions int
	priceReasons                            map[string]bool
	tokenKindMissing, priceKindMissing      int
}

func (s *wasteShare) add(cause string, r wasteEvidence, waste wasteWeight) {
	if waste.tokens <= 0 && waste.usd <= 0 {
		return
	}
	p := s.parts[cause]
	if p == nil {
		p = &wastePart{}
		s.parts[cause] = p
	}
	p.weight = p.weight.add(waste)
	s.waste = s.waste.add(waste)
	r.waste = waste
	p.runs = append(p.runs, r)
}

type wasteMedian struct {
	tokens, usd *float64
}

type wastePrice struct {
	usd, cacheRate float64
	reason         string
}

func (prices Prices) wastePrice(r domain.Run) wastePrice {
	if r.Tokens == nil || *r.Tokens == 0 {
		return wastePrice{}
	}
	model := ""
	if r.Model != nil {
		model = strings.TrimSpace(*r.Model)
	}
	if model == "" {
		return wastePrice{reason: "model missing"}
	}
	name := model
	if r.Runtime != "" {
		name = r.Runtime + "/" + model
	}
	price, declared := prices[[2]string{r.Runtime, model}]
	switch {
	case !declared:
		return wastePrice{reason: "no price for " + name}
	case price == nil:
		return wastePrice{reason: "conflicting prices for " + name}
	}
	amount := prices.estimatedRunAmount(r)
	if amount.Value == nil {
		return wastePrice{reason: "token split unavailable for " + name}
	}
	return wastePrice{usd: *amount.Value, cacheRate: price.CacheRead}
}

func (s *wasteShare) count(tokens int64, price wastePrice) wasteWeight {
	s.counted++
	if price.reason != "" {
		s.unpricedRuns++
		s.priceReasons[price.reason] = true
	}
	weight := wasteWeight{tokens, price.usd}
	s.total = s.total.add(weight)
	return weight
}

func (s *wasteShare) round(d domain.Dossier, r domain.Run, round int, repeat string, median wasteMedian, price wastePrice) {
	if !tokenRound(r) {
		return
	}
	s.FinishedRounds++
	if median.tokens == nil {
		s.tokenKindMissing++
	}
	if median.usd == nil {
		s.priceKindMissing++
	}
	if r.Tokens == nil {
		s.Unmeasured++
		s.workersMissing = s.workersMissing || r.Role == domain.RunWorker
		return
	}
	tokens := *r.Tokens
	weight := wasteWeight{tokens, price.usd}
	if r.Role == domain.RunWorker {
		s.workers = s.workers.add(weight)
	}
	evidence := wasteEvidence{TokenWasteRun: domain.TokenWasteRun{Item: d.ID, Handle: d.Handle.Handle, Round: round, RunID: r.ID,
		ModelCalls: r.Turns, MedianTokensPerCall: r.MedianStepTokens, BeforeFirstWrite: r.TokensBeforeFirstWrite}, weight: weight}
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
	var cachedWaiting int64
	if r.CacheRead != nil {
		cachedWaiting = min(waiting, *r.CacheRead)
	}
	waitUSD, historyUSD := tokenAmount(cachedWaiting, price.cacheRate), tokenAmount(history, price.cacheRate)
	s.add("waiting for commands", evidence, wasteWeight{waiting, waitUSD})
	s.add("a long history", evidence, wasteWeight{history, historyUSD})
	left := wasteWeight{tokens - waiting - history, max(0, price.usd-(waitUSD+historyUSD))}
	if repeat != "" {
		s.add(repeat, evidence, left)
		return
	}
	var excess wasteWeight
	if median.tokens != nil {
		allowance := roundMedianMultiple * *median.tokens
		if allowance < float64(left.tokens) {
			excess.tokens = left.tokens - int64(allowance+0.5)
		}
	}
	if median.usd != nil {
		excess.usd = max(0, left.usd-roundMedianMultiple**median.usd)
	}
	s.add("rounds above their kind", evidence, excess)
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

// MeasureTokenWaste attributes the last day's usage once and ranks it in a single unit per person.
// The seven-day reference is shared across the project. Earlier runs of today's items
// supply round numbers and prior reviews.
func MeasureTokenWaste(dossiers []domain.Dossier, runs []domain.Run, usage []domain.AuditRow, prices Prices, at time.Time) []domain.TokenWasteShare {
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
	type sample struct{ tokens, usd []float64 }
	samples := map[wasteKind]sample{}
	runPrices := map[domain.ID]wastePrice{}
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
			sample := samples[k]
			sample.tokens = append(sample.tokens, float64(*r.Tokens))
			price := prices.wastePrice(r)
			runPrices[r.ID] = price
			if price.reason == "" {
				sample.usd = append(sample.usd, price.usd)
			}
			samples[k] = sample
		}
		if recentItems[d.ID] {
			byItem[d.ID] = append(byItem[d.ID], r)
		}
	}
	median := func(values []float64) *float64 {
		if len(values) < audit.TokenWasteMinSample {
			return nil
		}
		slices.Sort(values)
		return new(medianSorted(values))
	}
	medians := map[wasteKind]wasteMedian{}
	for k, sample := range samples {
		medians[k] = wasteMedian{median(sample.tokens), median(sample.usd)}
	}
	shares := map[domain.ID]*wasteShare{}
	share := func(owner domain.ID) *wasteShare {
		if shares[owner] == nil {
			shares[owner] = &wasteShare{TokenWasteShare: domain.TokenWasteShare{Owner: owner},
				parts: map[string]*wastePart{}, supervisors: map[domain.ID]wasteEvidence{}, priceReasons: map[string]bool{}}
		}
		return shares[owner]
	}
	for _, id := range slices.Sorted(maps.Keys(byItem)) {
		d, runs := items[id], byItem[id]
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
			price, known := runPrices[r.ID]
			if r.Tokens != nil {
				if !known {
					price = prices.wastePrice(r)
				}
				s.count(*r.Tokens, price)
			}
			if repeat != "" && tokenRound(r) {
				s.RepeatedRounds++
			}
			if noRoundResult(r) {
				repeat = "rounds without a result"
			}
			s.round(d, r, max(round, 1), repeat, medians[roundKind(d, r)], price)
		}
	}
	hostedPrices := prices.byModel()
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
		price := hostedPrices.wastePrice(domain.Run{Model: &up.Model, Tokens: up.Tokens, TokenParts: up.TokenParts, EndedAt: &ev.At})
		if price.reason != "" {
			// Multiple increases for one session count as one unpriced session.
			s.priceReasons[price.reason] = true
			if !r.unpriced {
				s.unpricedSessions++
			}
			r.unpriced = true
		}
		if !exists {
			s.counted++
		}
		r.weight = r.weight.add(wasteWeight{*up.Tokens, price.usd})
		s.total = s.total.add(wasteWeight{*up.Tokens, price.usd})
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

func (s *wasteShare) supervisorExcess(priced bool) {
	sessions := slices.SortedFunc(maps.Values(s.supervisors), func(a, b wasteEvidence) int {
		return cmp.Or(cmp.Compare(a.weight.tokens, b.weight.tokens), cmp.Compare(a.Session, b.Session))
	})
	tokenAllowance := s.workers.tokens * audit.TokenWasteSupervisorPercent / 100
	usdAllowance := s.workers.usd * audit.TokenWasteSupervisorPercent / 100
	// Each allowance covers the smallest sessions in its own unit.
	for i := range sessions {
		r := &sessions[i]
		covered := min(tokenAllowance, r.weight.tokens)
		tokenAllowance -= covered
		r.waste.tokens = r.weight.tokens - covered
	}
	if priced {
		// Keep the token counts for the token reading's original allocation.
		slices.SortFunc(sessions, func(a, b wasteEvidence) int {
			return cmp.Or(cmp.Compare(a.weight.usd, b.weight.usd), cmp.Compare(a.Session, b.Session))
		})
		for i := range sessions {
			r := &sessions[i]
			covered := min(usdAllowance, r.weight.usd)
			usdAllowance -= covered
			r.waste.usd = r.weight.usd - covered
		}
	}
	for _, r := range sessions {
		s.add("supervisor excess", r, r.waste)
	}
}

func (s *wasteShare) finish() {
	priced := s.unpricedRuns+s.unpricedSessions == 0 && s.counted > 0
	s.Unit = domain.WasteTokens
	s.KindUnmeasured = s.tokenKindMissing
	if priced {
		s.Unit, s.Basis = domain.WasteUSD, domain.BasisEstimated
		s.KindUnmeasured = s.priceKindMissing
		s.TotalUSD = new(s.total.usd)
	}
	if len(s.priceReasons) > 0 {
		var counts []string
		for _, group := range []struct {
			n     int
			label string
		}{{s.unpricedRuns, "run"}, {s.unpricedSessions, "supervisor session"}} {
			if group.n > 0 {
				label := group.label
				if group.n > 1 {
					label += "s"
				}
				counts = append(counts, fmt.Sprintf("%d %s", group.n, label))
			}
		}
		reasons := strings.Join(slices.Sorted(maps.Keys(s.priceReasons)), ", ")
		s.PricingReason = fmt.Sprintf("Could not price %s (%s).", strings.Join(counts, " and "), reasons)
	}
	noWorkerTokens := s.workers.tokens == 0 && s.workersMissing && len(s.supervisors) > 0
	if !noWorkerTokens && len(s.supervisors) > 0 {
		s.supervisorExcess(priced)
	}
	s.Total, s.Waste = s.total.tokens, s.waste.tokens
	if priced {
		s.WasteUSD = new(s.waste.usd)
	}
	switch {
	case s.FinishedRounds < audit.TokenWasteMinSample:
		s.Unavailable = fmt.Sprintf("%d finished rounds, %d needed", s.FinishedRounds, audit.TokenWasteMinSample)
	case s.Total == 0 && !priced:
		s.Unavailable = "no run reported tokens"
	case noWorkerTokens:
		s.Unavailable = "no worker run reported tokens"
	case priced && s.total.usd == 0:
		s.Unavailable = "estimated cost is zero"
	}
	total := s.total.value(priced)
	if total > 0 {
		s.Share = 100 * s.waste.value(priced) / total
	}
	for _, cause := range slices.Sorted(maps.Keys(s.parts)) {
		p := s.parts[cause]
		if total == 0 || p.weight.value(priced) <= 0 {
			continue
		}
		part := domain.TokenWastePart{Cause: cause, Tokens: p.weight.tokens, Share: 100 * p.weight.value(priced) / total}
		if priced {
			part.USD = new(p.weight.usd)
		}
		slices.SortFunc(p.runs, func(a, b wasteEvidence) int {
			return cmp.Or(cmp.Compare(b.waste.value(priced), a.waste.value(priced)), cmp.Compare(a.RunID, b.RunID), cmp.Compare(a.Session, b.Session))
		})
		for _, r := range p.runs {
			if len(part.Runs) == 3 || r.waste.value(priced) <= 0 {
				break
			}
			run := r.TokenWasteRun
			run.Tokens, run.Waste = r.weight.tokens, r.waste.tokens
			if priced {
				run.USD, run.WasteUSD = new(r.weight.usd), new(r.waste.usd)
			}
			part.Runs = append(part.Runs, run)
		}
		s.Parts = append(s.Parts, part)
	}
	slices.SortStableFunc(s.Parts, func(a, b domain.TokenWastePart) int { return cmp.Compare(b.Share, a.Share) })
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
		Unit: s.Unit.Unit(), WasteUSD: s.WasteUSD, TotalUSD: s.TotalUSD,
		Waste:    domain.CountedShare{Count: s.Waste, Total: s.Total},
		Repeated: countedShare(int64(s.RepeatedRounds), int64(s.FinishedRounds), s.FinishedRounds >= audit.TokenWasteMinSample),
	}
	if s.Unavailable == "" && s.Unmeasured == 0 {
		m.Waste.Percent = new(s.Share)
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
