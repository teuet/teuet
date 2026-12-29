package metrics

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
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

// RunAmount resolves a completed run's USD amount. An empty reading indicates
// no billable usage was recorded. A reason indicates usage that could not be priced.
func (prices Prices) RunAmount(run domain.Run) domain.Reading[float64] {
	if run.EndedAt == nil {
		return domain.Reading[float64]{}
	}
	at := *run.EndedAt
	if run.Role == domain.RunVerifier || run.Role == domain.RunMerge {
		return domain.Measured(0.0, at)
	}
	neverStarted := run.Outcome != nil && *run.Outcome == domain.RunCancelled && run.NodeID == "" && run.LeasedAt == nil
	// Revoking an unleased run records a zero reservation, not a runtime receipt.
	if run.Cost != nil && run.CostBasis != nil && *run.CostBasis == domain.BasisMeasured &&
		*run.Cost >= 0 && !math.IsInf(*run.Cost, 0) && !(*run.Cost == 0 && neverStarted) {
		return domain.Measured(*run.Cost, at)
	}
	return prices.estimatedRunAmount(run)
}

func modelLabel(runtime, model string) string {
	if runtime == "" {
		return model
	}
	return runtime + "/" + model
}

func (prices Prices) estimatedRunAmount(run domain.Run) domain.Reading[float64] {
	at := *run.EndedAt
	if run.Input == nil && run.CacheWrite == nil && run.CacheRead == nil && run.Output == nil && run.Tokens == nil {
		return domain.Reading[float64]{}
	}
	model := ""
	if run.Model != nil {
		model = strings.TrimSpace(*run.Model)
	}
	if model == "" {
		return domain.Unavailable[float64](fmt.Sprintf("run %s did not record a model", run.ID), at)
	}
	label := modelLabel(run.Runtime, model)
	price, declared := prices[[2]string{run.Runtime, model}]
	switch {
	case !declared:
		return domain.Unavailable[float64](fmt.Sprintf("no price declared for %s", label), at)
	case price == nil:
		return domain.Unavailable[float64](fmt.Sprintf("conflicting prices for %s", label), at)
	}
	var amount float64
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
			return domain.Unavailable[float64](reason, at)
		}
		tokens += *count
		amount += tokenAmount(*count, rates[i])
	}
	if (missing && run.Tokens == nil) || (run.Tokens != nil && *run.Tokens != tokens) || math.IsInf(amount, 0) {
		return domain.Unavailable[float64](reason, at)
	}
	return domain.Reading[float64]{Value: &amount, Basis: new(domain.BasisEstimated), Freshness: &at, Note: note}
}

func (prices Prices) hostedAmount(ev domain.AuditRow) domain.Reading[float64] {
	up := ev.Detail.TokenIncrease
	if up == nil {
		return domain.Reading[float64]{}
	}
	if up.Input == nil && up.CacheWrite == nil && up.CacheRead == nil && up.Output == nil {
		if up.Tokens == nil {
			return domain.Reading[float64]{}
		}
		if *up.Tokens == 0 {
			return domain.Measured(0.0, ev.At)
		}
	}
	return prices.estimatedRunAmount(domain.Run{
		ID: ev.EventID, Model: &up.Model, Tokens: up.Tokens, TokenParts: up.TokenParts, EndedAt: &ev.At,
	})
}

type costTotal struct {
	total, meta                float64
	settled, hosted            int
	missingModel, settledModel bool
	estimated                  bool
	note                       string
	missing                    []string
	reasons                    []string
}

func (c *costTotal) add(run domain.Run, amount domain.Reading[float64]) {
	if amount.Value == nil {
		c.missing = append(c.missing, string(run.ID))
		if amount.Unavailable != "" {
			c.reasons = append(c.reasons, amount.Unavailable)
		}
		if run.Role != domain.RunVerifier && run.Role != domain.RunMerge {
			c.missingModel = true
		}
		return
	}
	c.settled++
	c.settledModel = c.settledModel || (run.Role != domain.RunVerifier && run.Role != domain.RunMerge)
	c.total += *amount.Value
	if run.Overhead() {
		c.meta += *amount.Value
	}
	c.estimated = c.estimated || *amount.Basis == domain.BasisEstimated
	c.note = cmp.Or(c.note, amount.Note)
}

func (c *costTotal) addHosted(amount domain.Reading[float64]) {
	if amount.Value == nil {
		if amount.Unavailable != "" {
			c.reasons = append(c.reasons, amount.Unavailable)
		}
		return
	}
	c.hosted++
	c.settledModel = true
	c.total += *amount.Value
	c.estimated = c.estimated || (amount.Basis != nil && *amount.Basis == domain.BasisEstimated)
	c.note = cmp.Or(c.note, amount.Note)
}

func (c costTotal) reading(value float64, at time.Time) domain.Reading[float64] {
	switch {
	case len(c.reasons) > 0:
		reasons := slices.Clone(c.reasons)
		slices.Sort(reasons)
		return domain.Unavailable[float64](strings.Join(slices.Compact(reasons), "; "), at)
	case c.settled == 0 && c.hosted == 0 && len(c.missing) > 0, !c.settledModel && c.missingModel:
		slices.Sort(c.missing)
		return domain.Unavailable[float64]("run cost is unavailable for "+strings.Join(c.missing, ", "), at)
	case c.settled == 0 && c.hosted == 0:
		return domain.Unavailable[float64]("no settled cost in the window", at)
	case math.IsInf(c.total, 0):
		return domain.Unavailable[float64]("total cost exceeds the supported range", at)
	case c.estimated:
		return domain.Reading[float64]{Value: &value, Basis: new(domain.BasisEstimated), Freshness: &at, Note: c.note}
	default:
		return domain.Measured(value, at)
	}
}

func (c costTotal) ratio() *Ratio {
	if len(c.missing) == 0 {
		return nil
	}
	return &Ratio{Numerator: c.settled, Denominator: c.settled + len(c.missing)}
}

func (prices Prices) settledAmount(run domain.Run, window domain.TimeRange) domain.Reading[float64] {
	if run.EndedAt == nil || !InWindow(*run.EndedAt, window) {
		return domain.Reading[float64]{}
	}
	return prices.RunAmount(run)
}

// CostPerConfirmed counts all non-shadow runs of items confirmed in window (whenever they ran,
// up to window.To), non-item non-shadow runs overlapping window, and hosted supervisor usage
// (item-tied for those confirmed items up to window.To, plus untied usage in window, which is
// also returned on its own). Shadow runs are excluded from CostPerConfirmed and included in
// MetaOverheadShare.
func costMetrics(runs []domain.Run, events []domain.AuditRow, prices Prices, confirmed cohort, evidence evidenceIndex, window domain.TimeRange, asOf time.Time) (Measurement, Measurement, *domain.MetaOverheadTotals, *domain.Reading[float64]) {
	var primary, overhead, sharedSupervisor costTotal
	var shareNames []domain.ID
	var primaryEvidence, shareEvidence cohort
	confirmedIDs := make(map[domain.ID]bool, len(confirmed.dossiers))
	for _, id := range confirmed.dossiers {
		confirmedIDs[id] = true
	}
	throughWindow := domain.TimeRange{To: window.To}
	for _, run := range runs {
		isShadow := run.Kind == domain.KindShadow
		if runOverlaps(run, window) {
			amount := prices.settledAmount(run, window)
			overhead.add(run, amount)
			if run.EndedAt != nil {
				evidence.at(domain.EventRunCompleted, run.ID, *run.EndedAt, &shareEvidence)
				evidence.at(domain.EventRunReceipt, run.ID, *run.EndedAt, &shareEvidence)
			}
			if amount.Value != nil && run.DossierID != nil {
				shareNames = append(shareNames, *run.DossierID)
			}
		}
		if isShadow {
			continue
		}
		var primaryWindow domain.TimeRange
		switch {
		case run.DossierID != nil:
			if !confirmedIDs[*run.DossierID] {
				continue
			}
			primaryWindow = throughWindow
		default:
			primaryWindow = window
		}
		if !runOverlaps(run, primaryWindow) {
			continue
		}
		primary.add(run, prices.settledAmount(run, primaryWindow))
		if run.EndedAt != nil {
			evidence.at(domain.EventRunCompleted, run.ID, *run.EndedAt, &primaryEvidence)
			evidence.at(domain.EventRunReceipt, run.ID, *run.EndedAt, &primaryEvidence)
		}
	}
	hostedPrices := prices.byModel()
	for _, ev := range events {
		up := ev.Detail.TokenIncrease
		if ev.Kind != domain.EventHostedTokenUsage || up == nil {
			continue
		}
		if up.Item != "" {
			if !confirmedIDs[up.Item] || !InWindow(ev.At, throughWindow) {
				continue
			}
			amount := hostedPrices.hostedAmount(ev)
			if amount.Value == nil && amount.Unavailable == "" {
				continue
			}
			primary.addHosted(amount)
			primaryEvidence.addEvent(ev)
			continue
		}
		if !InWindow(ev.At, window) {
			continue
		}
		amount := hostedPrices.hostedAmount(ev)
		if amount.Value == nil && amount.Unavailable == "" {
			continue
		}
		primary.addHosted(amount)
		sharedSupervisor.addHosted(amount)
		primaryEvidence.addEvent(ev)
	}
	var sharedCost *domain.Reading[float64]
	if sharedSupervisor.hosted > 0 || len(sharedSupervisor.reasons) > 0 {
		r := sharedSupervisor.reading(sharedSupervisor.total, asOf)
		sharedCost = &r
	}
	cost := measurement(CostPerConfirmed, asOf, confirmed, primaryEvidence)
	cost.Ratio = primary.ratio()
	if confirmed.count == 0 {
		cost.Reading = domain.Unavailable[float64]("no confirmed dossiers in the window", asOf)
	} else {
		cost.Reading = primary.reading(primary.total/float64(confirmed.count), asOf)
	}
	share := measurement(MetaOverheadShare, asOf, cohort{
		count: overhead.settled + len(overhead.missing), dossiers: shareNames, evidence: shareEvidence.evidence,
	}, cohort{})
	share.Ratio = overhead.ratio()
	share.Reading = overhead.reading(0, asOf)
	if share.Reading.Value == nil {
		return cost, share, nil, sharedCost
	}
	if overhead.total == 0 {
		share.Reading = domain.Unavailable[float64]("settled cost in the window is zero", asOf)
		return cost, share, nil, sharedCost
	}
	share.Reading.Value = new(overhead.meta / overhead.total)
	return cost, share, &domain.MetaOverheadTotals{
		SettledUSD: overhead.total, MetaUSD: overhead.meta, Basis: share.Reading.Basis, Note: share.Reading.Note,
	}, sharedCost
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
			total.add(run, prices.RunAmount(run))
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
