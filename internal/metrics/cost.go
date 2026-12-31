package metrics

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// Prices indexes declared prices by runtime and model. A nil entry means declarations disagree.
type Prices map[[2]string]*domain.ModelPrice

func ModelPrices(pools []domain.PoolSnapshot) Prices {
	prices := make(Prices)
	for _, pool := range pools {
		for _, model := range pool.ModelCapabilities {
			if model.Price == nil {
				continue
			}
			key := [2]string{pool.Runtime, model.Name}
			prices.declare(key, model.Price)
		}
	}
	return prices
}

func (prices Prices) declare(key [2]string, price *domain.ModelPrice) {
	if previous, ok := prices[key]; !ok {
		prices[key] = price
	} else if price == nil || previous != nil && !previous.Equal(*price) {
		prices[key] = nil
	}
}

// byModel resolves names across runtimes for hosted sessions, whose launcher name
// need not match the runtime that declares their model.
func (prices Prices) byModel() Prices {
	models := make(Prices)
	for key, price := range prices {
		models.declare([2]string{"", key[1]}, price)
	}
	return models
}

func tokenAmount(tokens int64, rate float64) float64 {
	return float64(tokens) / 1e6 * rate
}

// Keep the cause independent of the run and model named in an individual reading.
type amount struct {
	domain.Reading[float64]
	cause     string
	cacheRate float64
}

func unpriced(at time.Time, cause, detail string) amount {
	return amount{Reading: domain.Unavailable[float64](detail, at), cause: cause}
}

// RunAmount resolves a completed run's USD amount. An empty reading indicates
// no billable usage was recorded. A reason indicates usage that could not be priced.
func (prices Prices) RunAmount(run domain.Run) domain.Reading[float64] {
	return prices.runAmount(run).Reading
}

func (prices Prices) runAmount(run domain.Run) amount {
	if run.EndedAt == nil {
		return amount{cause: "unsettled run"}
	}
	at := *run.EndedAt
	if run.Role == domain.RunVerifier || run.Role == domain.RunMerge {
		return amount{Reading: domain.Measured(0.0, at)}
	}
	neverStarted := run.Outcome != nil && *run.Outcome == domain.RunCancelled && run.NodeID == "" && run.LeasedAt == nil
	// Revoking an unleased run records a zero reservation, not a runtime receipt.
	if run.Cost != nil && run.CostBasis != nil && *run.CostBasis == domain.BasisMeasured &&
		*run.Cost >= 0 && !math.IsInf(*run.Cost, 0) && !(*run.Cost == 0 && neverStarted) {
		return amount{Reading: domain.Measured(*run.Cost, at)}
	}
	return prices.estimatedRunAmount(run)
}

func modelLabel(runtime, model string) string {
	if runtime == "" {
		return model
	}
	return runtime + "/" + model
}

func (prices Prices) estimatedRunAmount(run domain.Run) amount {
	at := *run.EndedAt
	if run.Input == nil && run.CacheWrite == nil && run.CacheRead == nil && run.Output == nil && run.Tokens == nil {
		return amount{cause: "missing run cost"}
	}
	model := ""
	if run.Model != nil {
		model = strings.TrimSpace(*run.Model)
	}
	if model == "" {
		return unpriced(at, "missing model", fmt.Sprintf("run %s did not record a model", run.ID))
	}
	label := modelLabel(run.Runtime, model)
	price, declared := prices[[2]string{run.Runtime, model}]
	switch {
	case !declared:
		return unpriced(at, "no price declared", fmt.Sprintf("no price declared for %s", label))
	case price == nil:
		return unpriced(at, "conflicting prices", fmt.Sprintf("conflicting prices for %s", label))
	}
	var usd float64
	// An unknown count of cache writes is not a missing part: Input includes them then.
	writes, writeRate, note := int64(0), price.Input, ""
	if run.CacheWrite != nil {
		writes = *run.CacheWrite
	}
	if price.CacheWrite != nil {
		writeRate = *price.CacheWrite
	} else if writes > 0 {
		note = domain.NoteCacheWritesAsInput
	}
	counts := [...]*int64{run.Input, &writes, run.CacheRead, run.Output}
	rates := [...]float64{price.Input, writeRate, price.CacheRead, price.Output}
	var tokens int64
	missing := false
	reason := fmt.Sprintf("token breakdown is unavailable for %s (run %s)", label, run.ID)
	for i, count := range counts {
		if count == nil {
			missing = true
			continue
		}
		if *count < 0 || *count > math.MaxInt64-tokens {
			return unpriced(at, "missing token breakdown", reason)
		}
		tokens += *count
		usd += tokenAmount(*count, rates[i])
	}
	if (missing && run.Tokens == nil) || (run.Tokens != nil && *run.Tokens != tokens) || math.IsInf(usd, 0) {
		return unpriced(at, "missing token breakdown", reason)
	}
	r := domain.Reading[float64]{Value: &usd, Basis: new(domain.BasisEstimated), Freshness: &at, Note: note}
	if run.PartsEstimated {
		r.Coverage = &domain.Coverage{Counted: 1, Estimated: 1, Of: 1}
	}
	return amount{Reading: r, cacheRate: price.CacheRead}
}

func (prices Prices) hostedAmount(ev domain.AuditRow) amount {
	up := ev.Detail.TokenIncrease
	if up.Input == nil && up.CacheWrite == nil && up.CacheRead == nil && up.Output == nil {
		if up.Tokens == nil {
			return amount{}
		}
		if *up.Tokens == 0 {
			return amount{Reading: domain.Measured(0.0, ev.At)}
		}
	}
	return prices.estimatedRunAmount(domain.Run{
		ID: ev.EventID, Model: &up.Model, Tokens: up.Tokens, TokenParts: up.TokenParts, EndedAt: &ev.At,
	})
}

// Keep one record per missing amount. Individual totals identify runs and models,
// while the headline metrics count the same failures by cause.
type costFailure struct {
	cause, detail string
	runID         domain.ID
}

type costTotal struct {
	total, meta                float64
	settled, mixed             int // mixed: settled runs whose breakdown was estimated from the mix
	missingModel, settledModel bool
	estimated                  bool
	note                       string
	missing                    []costFailure
}

func (c *costTotal) add(run domain.Run, a amount) {
	model := run.Role != domain.RunVerifier && run.Role != domain.RunMerge
	if a.Value == nil {
		c.missing = append(c.missing, costFailure{a.cause, a.Unavailable, run.ID})
		c.missingModel = c.missingModel || model
		return
	}
	c.settled++
	if a.Coverage != nil {
		c.mixed += a.Coverage.Estimated
	}
	c.settledModel = c.settledModel || model
	c.total += *a.Value
	if run.Overhead() {
		c.meta += *a.Value
	}
	c.estimated = c.estimated || *a.Basis == domain.BasisEstimated
	c.note = cmp.Or(c.note, a.Note)
}

func (c costTotal) reason() string {
	counts := make(map[string]int)
	for _, failure := range c.missing {
		counts[failure.cause]++
	}
	keys := slices.Sorted(maps.Keys(counts))
	slices.SortStableFunc(keys, func(a, b string) int { return cmp.Compare(counts[b], counts[a]) })
	keys = keys[:min(3, len(keys))]
	for i, key := range keys {
		keys[i] = fmt.Sprintf("%s (%d)", key, counts[key])
	}
	return strings.Join(keys, ", ")
}

func (c costTotal) coverage() domain.Coverage {
	return domain.Coverage{Counted: c.settled, Estimated: c.mixed, Of: c.settled + len(c.missing)}
}

// Attributable and per-model totals add the runs with an amount and carry their coverage.
// They are unavailable, naming the runs or models, when no model run has an amount.
func (c costTotal) reading(value float64, at time.Time) domain.Reading[float64] {
	if len(c.missing) == 0 || c.settled > 0 && (c.settledModel || !c.missingModel) {
		return c.priced(value, at)
	}
	var details, ids []string
	for _, failure := range c.missing {
		ids = append(ids, string(failure.runID))
		if failure.detail != "" {
			details = append(details, failure.detail)
		}
	}
	if len(details) == 0 {
		slices.Sort(ids)
		return domain.Unavailable[float64]("run cost is unavailable for "+strings.Join(ids, ", "), at)
	}
	slices.Sort(details)
	return domain.Unavailable[float64](strings.Join(slices.Compact(details), "; "), at)
}

func (c costTotal) priced(value float64, at time.Time) domain.Reading[float64] {
	if c.settled == 0 {
		return domain.Unavailable[float64](cmp.Or(c.reason(), "no settled cost in the window"), at)
	}
	if math.IsInf(value, 0) {
		return domain.Unavailable[float64]("total cost exceeds the supported range", at)
	}
	r := domain.Measured(value, at)
	if c.estimated {
		r.Basis = new(domain.BasisEstimated)
	}
	r.Note, r.Coverage = c.note, c.coverage().Mark()
	return r
}

func (prices Prices) settledAmount(run domain.Run, window domain.TimeRange) amount {
	if run.EndedAt != nil && !InWindow(*run.EndedAt, window) {
		return amount{cause: "unsettled run"}
	}
	return prices.runAmount(run)
}

// ConfirmedCost uses the same cohort and pricing as Efficiency without collecting
// evidence or calculating overhead. Only hosted usage and prices are missing from Fleet.
func ConfirmedCost(ctx context.Context, rd store.Reader, dossiers []domain.Dossier, runs []domain.Run, window domain.TimeRange, at time.Time) (domain.MetricReading, error) {
	confirmed := confirmations(dossiers, nil, window, nil)
	if confirmed.count == 0 {
		return domain.MetricReading{Reading: domain.Unavailable[float64]("no confirmed dossiers in the window", at)}, nil
	}
	pools, err := rd.Pools(ctx, nil)
	if err != nil {
		return domain.MetricReading{}, err
	}
	events, err := rd.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventHostedTokenUsage}, Window: domain.TimeRange{To: window.To}})
	if err != nil {
		return domain.MetricReading{}, err
	}
	cost, _, _, _ := costMetrics(runs, events, ModelPrices(pools), confirmed, nil, window, at)
	return toMetricReading(cost, "primary"), nil
}

// CostPerConfirmed counts all non-shadow runs of items confirmed in window (whenever they ran,
// up to window.To), non-item non-shadow runs overlapping window, and hosted supervisor usage
// (item-tied for those confirmed items up to window.To, plus untied usage in window, which is
// also returned on its own). Shadow runs are excluded from CostPerConfirmed and included in
// MetaOverheadShare.
func costMetrics(runs []domain.Run, events []domain.AuditRow, prices Prices, confirmed cohort, evidence evidenceIndex, window domain.TimeRange, asOf time.Time) (Measurement, Measurement, *domain.MetaOverheadTotals, *domain.Reading[float64]) {
	var overhead, sharedRuns, sharedSupervisor costTotal
	var shareNames []domain.ID
	var primaryEvidence, shareEvidence cohort
	items := make(map[domain.ID]*costTotal, len(confirmed.dossiers))
	for _, id := range confirmed.dossiers {
		items[id] = &costTotal{}
	}
	throughWindow := domain.TimeRange{To: window.To}
	for _, run := range runs {
		inWindow := runOverlaps(run, window)
		var target *costTotal
		if run.Kind != domain.KindShadow {
			if run.DossierID == nil && inWindow {
				target = &sharedRuns
			} else if run.DossierID != nil && runOverlaps(run, throughWindow) {
				target = items[*run.DossierID]
			}
		}
		if target == nil && (!inWindow || evidence == nil) {
			continue
		}
		bounds := throughWindow
		if inWindow {
			bounds = window
		}
		a := prices.settledAmount(run, bounds)
		if inWindow && evidence != nil {
			overhead.add(run, a)
			evidence.addRun(run, &shareEvidence)
			if a.Value != nil && run.DossierID != nil {
				shareNames = append(shareNames, *run.DossierID)
			}
		}
		if target == nil {
			continue
		}
		target.add(run, a)
		evidence.addRun(run, &primaryEvidence)
	}
	hostedPrices := prices.byModel()
	for _, ev := range events {
		up := ev.Detail.TokenIncrease
		if ev.Kind != domain.EventHostedTokenUsage || up == nil {
			continue
		}
		target := items[up.Item]
		bounds := throughWindow
		if up.Item == "" {
			target, bounds = &sharedSupervisor, window
		}
		if target == nil || !InWindow(ev.At, bounds) {
			continue
		}
		amount := hostedPrices.hostedAmount(ev)
		if amount.Value == nil && amount.cause == "" {
			continue
		}
		target.add(domain.Run{}, amount)
		primaryEvidence.addEvent(ev)
	}
	cost := measurement(CostPerConfirmed, asOf, confirmed, primaryEvidence)
	cost.Ratio, cost.Reading = confirmedCost(confirmed, items, sharedRuns, sharedSupervisor, asOf)
	if evidence == nil {
		return cost, Measurement{}, nil, nil
	}
	var sharedCost *domain.Reading[float64]
	if sharedSupervisor.settled+len(sharedSupervisor.missing) > 0 {
		r := sharedSupervisor.priced(sharedSupervisor.total, asOf)
		if r.Value != nil {
			r.Note = missingSharedNote(r.Note, "supervisor usage", sharedSupervisor)
		}
		sharedCost = &r
	}
	share := measurement(MetaOverheadShare, asOf, cohort{
		count: overhead.settled + len(overhead.missing), dossiers: shareNames, evidence: shareEvidence.evidence,
	}, cohort{})
	if share.SampleSize > 0 {
		share.Ratio = &Ratio{Numerator: overhead.settled, Denominator: share.SampleSize}
	}
	share.Reading = overhead.priced(overhead.total, asOf)
	if share.Reading.Value == nil {
		return cost, share, nil, sharedCost
	}
	if overhead.total == 0 {
		share.Reading = domain.Unavailable[float64](cmp.Or(overhead.reason(), "settled cost in the window is zero"), asOf)
		return cost, share, nil, sharedCost
	}
	share.Reading.Value = new(overhead.meta / overhead.total)
	return cost, share, &domain.MetaOverheadTotals{
		SettledUSD: overhead.total, MetaUSD: overhead.meta, Basis: share.Reading.Basis, Note: share.Reading.Note,
	}, sharedCost
}

func (e evidenceIndex) addRun(run domain.Run, sample *cohort) {
	if run.EndedAt != nil {
		e.at(domain.EventRunCompleted, run.ID, *run.EndedAt, sample)
		e.at(domain.EventRunReceipt, run.ID, *run.EndedAt, sample)
	}
}

func missingSharedNote(note, label string, shared costTotal) string {
	if len(shared.missing) == 0 {
		return note
	}
	if note != "" {
		note += ", "
	}
	return note + "missing shared " + label + ": " + shared.reason()
}

func confirmedCost(confirmed cohort, items map[domain.ID]*costTotal, runs, supervisor costTotal, at time.Time) (*Ratio, domain.Reading[float64]) {
	if confirmed.count == 0 {
		return nil, domain.Unavailable[float64]("no confirmed dossiers in the window", at)
	}
	ratio := &Ratio{Denominator: confirmed.count}
	var known costTotal
	for _, id := range confirmed.dossiers {
		item := items[id]
		if item.settled+len(item.missing) == 0 {
			known.missing = append(known.missing, costFailure{cause: "no settled cost"})
			continue
		}
		if len(item.missing) > 0 {
			known.missing = append(known.missing, item.missing...)
			continue
		}
		known.settled++
		known.mixed += min(item.mixed, 1)
		known.total += item.total
		known.estimated = known.estimated || item.estimated
		known.note = cmp.Or(known.note, item.note)
	}
	ratio.Numerator = known.settled
	if known.settled == 0 {
		return ratio, known.priced(0, at)
	}
	// Shared spending is allocated to every confirmation, including excluded items.
	known.estimated = known.estimated || runs.estimated || supervisor.estimated
	known.note = cmp.Or(known.note, runs.note, supervisor.note)
	known.note = missingSharedNote(known.note, "run cost", runs)
	known.note = missingSharedNote(known.note, "supervisor usage", supervisor)
	mean := known.total/float64(ratio.Numerator) + (runs.total+supervisor.total)/float64(ratio.Denominator)
	r := known.priced(mean, at)
	// The headline counts items: one with a run that cannot be counted is left out whole.
	r.Coverage = domain.Coverage{Counted: known.settled, Estimated: known.mixed, Of: confirmed.count}.Mark()
	return ratio, r
}

func runOverlaps(run domain.Run, window domain.TimeRange) bool {
	if !window.To.IsZero() && !run.QueuedAt.Before(window.To) {
		return false
	}
	if run.EndedAt == nil || window.From.IsZero() {
		return true
	}
	return !run.EndedAt.Before(window.From)
}

// DossierCost reports attributable cost, excluding shadow runs.
func (prices Prices) DossierCost(runs []domain.Run, asOf time.Time) domain.Reading[float64] {
	var total costTotal
	for _, run := range runs {
		if run.Kind != domain.KindShadow {
			total.add(run, prices.runAmount(run))
		}
	}
	return total.reading(total.total, asOf)
}

func dossierCosts(dossiers []domain.Dossier, runs []domain.Run, prices Prices, window domain.TimeRange, asOf time.Time) []domain.DossierCostRow {
	dossierByID := make(map[domain.ID]domain.Dossier, len(dossiers))
	costs := make(map[domain.ID]costTotal)
	for _, d := range dossiers {
		dossierByID[d.ID] = d
		if d.State == domain.DossierConfirmed && d.ConfirmedAt != nil && InWindow(*d.ConfirmedAt, window) {
			costs[d.ID] = costTotal{}
		}
	}
	for _, run := range runs {
		if run.DossierID == nil || run.Kind == domain.KindShadow || !runOverlaps(run, window) {
			continue
		}
		total := costs[*run.DossierID]
		total.add(run, prices.settledAmount(run, window))
		costs[*run.DossierID] = total
	}
	rows := make([]domain.DossierCostRow, 0, len(costs))
	for id, total := range costs {
		d := dossierByID[id]
		rows = append(rows, domain.DossierCostRow{
			DossierID: id, Handle: d.Handle.Handle, Title: d.DisplayTitle(), State: d.State,
			RunCount: total.settled + len(total.missing),
			CostUSD:  total.reading(total.total, asOf),
			MetaUSD:  total.reading(total.meta, asOf),
		})
	}
	slices.SortFunc(rows, func(a, b domain.DossierCostRow) int { return cmp.Compare(a.DossierID, b.DossierID) })
	return rows
}
