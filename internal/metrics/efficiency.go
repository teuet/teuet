package metrics

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

var m2EvidenceKinds = slices.Concat(findingEvidenceKinds, []domain.EventKind{
	domain.EventRunLeased, domain.EventIntentRevised,
	domain.EventSideEffectCommitted,
	domain.EventBlindSampleSelected, domain.EventBlindSampleReviewed,
	domain.EventSteerApplied, domain.EventVerdictRecorded,
	domain.EventPolicyPromoted, domain.EventPolicyRolledBack,
})

func (r *reporter) Efficiency(ctx context.Context, window domain.TimeRange) (domain.EfficiencyView, error) {
	return r.EfficiencyAt(ctx, window, window, nil)
}

// EfficiencyAt keeps resource intervals on the requested edges when other aggregates are minute-aligned.
func (r *reporter) EfficiencyAt(ctx context.Context, window, resources domain.TimeRange, profiles ProfileFunc) (domain.EfficiencyView, error) {
	var view domain.EfficiencyView
	_, err := r.measure(ctx, window, resources, &view, profiles)
	if err != nil {
		return domain.EfficiencyView{}, err
	}
	return view, nil
}

// priorWindowOf returns the window of equal length ending where w starts (SPEC §5.2 item 7).
// ok is false when w has no fixed length (an open bound), so no prior window is comparable.
func priorWindowOf(w domain.TimeRange) (domain.TimeRange, bool) {
	if w.From.IsZero() || w.To.IsZero() {
		return domain.TimeRange{}, false
	}
	length := w.To.Sub(w.From)
	return domain.TimeRange{From: w.From.Add(-length), To: w.From}, true
}

// metricGroups returns the three MetricReading slices every EfficiencyView carries, in order.
func metricGroups(view *domain.EfficiencyView) [][]domain.MetricReading {
	return [][]domain.MetricReading{view.Primary, view.Diagnostic, view.Weight}
}

// applyPrior copies each metric's prior-window reading from priorView onto view, by name.
// A reading that is too partial in either window is not compared (SPEC §14.1).
func applyPrior(view *domain.EfficiencyView, priorView domain.EfficiencyView) {
	byName := make(map[string]domain.Reading[float64])
	for _, group := range metricGroups(&priorView) {
		for _, m := range group {
			byName[m.Name] = m.Reading
		}
	}
	for _, group := range metricGroups(view) {
		for i := range group {
			if reading, ok := byName[group[i].Name]; !ok {
				group[i].Prior = domain.Unavailable[float64]("no prior-window measurement", view.AsOf)
			} else if !reading.Coverage.Comparable() || !group[i].Reading.Coverage.Comparable() {
				group[i].Prior = domain.Unavailable[float64]("below 80% complete in one of the windows", view.AsOf)
			} else {
				group[i].Prior = reading
			}
		}
	}
}

// fillPriorUnavailable marks every metric's Prior unavailable with reason (no comparable prior window).
func fillPriorUnavailable(view *domain.EfficiencyView, asOf time.Time, reason string) {
	for _, group := range metricGroups(view) {
		for i := range group {
			group[i].Prior = domain.Unavailable[float64](reason, asOf)
		}
	}
}

type decisions struct {
	steers    map[domain.ID]domain.Steer
	verdicts  map[domain.ID]domain.Verdict
	byDossier map[domain.ID]dossierDecisions
}

type dossierDecisions struct {
	steers   []domain.Steer
	verdicts []domain.Verdict
}

// loadDecisions reads every verdict (and, for Efficiency, every steer) in one bulk query each —
// never one query per dossier — so the cost of this read stays flat as the ledger's dossier count
// grows (a live-size ledger with thousands of dossiers runs the same two queries a seeded test
// ledger does).
func loadDecisions(ctx context.Context, rd store.Reader, dossiers []domain.Dossier, actions []domain.AuditRow, efficiency bool) (decisions, error) {
	var verdictDossiers map[domain.ID]bool
	if !efficiency {
		verdictDossiers = make(map[domain.ID]bool)
		for _, ev := range actions {
			if ev.EntityKind != domain.EntityVerdict || !ev.Detail.ActiveCorrection || ev.Detail.BlindSampleID != nil {
				continue
			}
			if ev.DossierID == nil || *ev.DossierID == "" {
				// Older evidence can name a verdict without its dossier.
				verdictDossiers = nil
				break
			}
			verdictDossiers[*ev.DossierID] = true
		}
	}
	allVerdicts, err := rd.VerdictsOf(ctx, nil)
	if err != nil {
		return decisions{}, fmt.Errorf("read all verdicts: %w", err)
	}
	d := decisions{
		steers: make(map[domain.ID]domain.Steer), verdicts: make(map[domain.ID]domain.Verdict),
		byDossier: make(map[domain.ID]dossierDecisions),
	}
	verdictsByDossier := make(map[domain.ID][]domain.Verdict, len(dossiers))
	for _, v := range allVerdicts {
		if verdictDossiers != nil && !verdictDossiers[v.DossierID] {
			continue
		}
		d.verdicts[v.ID] = v
		verdictsByDossier[v.DossierID] = append(verdictsByDossier[v.DossierID], v)
	}
	if !efficiency {
		return d, nil
	}
	allSteers, err := rd.AllSteers(ctx)
	if err != nil {
		return decisions{}, fmt.Errorf("read all steers: %w", err)
	}
	steersByDossier := make(map[domain.ID][]domain.Steer, len(dossiers))
	for _, s := range allSteers {
		d.steers[s.ID] = s
		steersByDossier[s.DossierID] = append(steersByDossier[s.DossierID], s)
	}
	for _, dossier := range dossiers {
		d.byDossier[dossier.ID] = dossierDecisions{steersByDossier[dossier.ID], verdictsByDossier[dossier.ID]}
	}
	return d, nil
}

func projectEfficiency(ctx context.Context, rd store.Reader, readFindings func() ([]domain.AuditFinding, error),
	readRules func() (Measurement, error), report Report, dossiers []domain.Dossier, runs []domain.Run,
	events []domain.AuditRow, evidence evidenceIndex, decisions decisions, corrections []Correction, confirmed cohort,
	prices Prices, metaOverheadTotals *domain.MetaOverheadTotals, details bool, pools []domain.PoolSnapshot, profiles ProfileFunc,
) (domain.EfficiencyView, error) {
	findings, err := readFindings()
	if err != nil {
		return domain.EfficiencyView{}, fmt.Errorf("read audit findings: %w", err)
	}
	window, asOf := report.Window, report.AsOf
	rules, err := readRules()
	if err != nil {
		return domain.EfficiencyView{}, err
	}
	overturns := aiOverturnRate(events, corrections, decisions.byDossier, findings, evidence, window, asOf)
	byName := map[Name]Measurement{ActiveGlobalRuleCount: rules, AIOverturnRate: overturns}
	for _, m := range report.Measurements {
		byName[m.Name] = m
	}
	rows := func(category string, names ...Name) []domain.MetricReading {
		out := make([]domain.MetricReading, 0, len(names))
		for _, name := range names {
			out = append(out, toMetricReading(byName[name], category))
		}
		return out
	}
	view := domain.EfficiencyView{
		ContractVersion: report.ContractVersion, MetricDefVer: report.MetricDefVer, AsOf: asOf, Window: window,
		Primary:              rows("primary", ActiveCorrections, ReportedDefectRate, CostPerConfirmed),
		Diagnostic:           rows("diagnostic", AskResponseMedian, AskResponseP95, HumanInterventions, AIOverturnRate),
		Weight:               rows("weight", MetaOverheadShare, LinkageRate, ActiveGlobalRuleCount),
		SharedSupervisorCost: report.SharedSupervisorCost,
	}
	if !details {
		return view, nil
	}
	samples, err := rd.BlindSamples(ctx, "")
	if err != nil {
		return domain.EfficiencyView{}, fmt.Errorf("read blind samples: %w", err)
	}
	passes, _, err := workerFirstPass(runs, events, maps.Values(decisions.verdicts), window.To)
	if err != nil {
		return domain.EfficiencyView{}, fmt.Errorf("compute worker first pass: %w", err)
	}
	probes, err := rd.ProbeResultsOf(ctx, nil)
	if err != nil {
		return domain.EfficiencyView{}, fmt.Errorf("read probe results: %w", err)
	}
	for _, ev := range events {
		if ev.Kind == domain.EventDossierReopened && InWindow(ev.At, window) {
			view.ReopenedCount++
		}
	}
	view.HistorySince = EarliestDossier(dossiers)
	view.ConfirmedByBasis, view.Repositories = report.ConfirmedByBasis, report.Repositories
	view.Predictability = TierPredictability(dossiers, runs, window, asOf)
	view.DossierCosts = dossierCosts(dossiers, runs, prices, window, asOf)
	view.ModelUse = modelUse(dossiers, runs, passes, prices, window, asOf)
	if profiles != nil {
		profiles(&view, dossiers, runs, passes, pools, prices)
	}
	health, auditEvidence := auditHealthMetrics(findings, samples, corrections, confirmed, evidence, window, asOf)
	view.AuditHealth = health
	view.MetaOverheadTotals = metaOverheadTotals
	view.CheckTimings = checkTimings(probes, window)
	allEvidence := []domain.Evidence{auditEvidence}
	for _, group := range [][]domain.MetricReading{view.Primary, view.Diagnostic, view.Weight} {
		for _, row := range group {
			allEvidence = append(allEvidence, row.Evidence)
		}
	}
	view.Evidence = mergeEvidence(allEvidence...)
	return view, nil
}

// TierPredictability computes per-complexity-tier actual/expected distributions for working time and tokens (SPEC §13.2).
// Expected is the historical median across confirmed dossiers in the tier up to window.To.
func TierPredictability(dossiers []domain.Dossier, runs []domain.Run, window domain.TimeRange, asOf time.Time) []domain.TierPredictability {
	runsByDossier := make(map[domain.ID][]domain.Run)
	for _, run := range runs {
		if run.DossierID == nil || run.Kind.In(domain.KindShadow, domain.KindSample) {
			continue
		}
		runsByDossier[*run.DossierID] = append(runsByDossier[*run.DossierID], run)
	}

	tiers := []domain.ComplexityTier{domain.ComplexityS, domain.ComplexityM, domain.ComplexityL}
	out := make([]domain.TierPredictability, 0, len(tiers))
	for _, tier := range tiers {
		var histWorking, histTokens []float64
		var winWorking, winTokens []float64
		var named []domain.ID

		for _, d := range dossiers {
			if d.State != domain.DossierConfirmed || d.ConfirmedAt == nil || d.ComplexityTier == nil || *d.ComplexityTier != tier {
				continue
			}
			if !window.To.IsZero() && !d.ConfirmedAt.Before(window.To) {
				continue
			}
			workingSec, hasWorking, tokens, hasTokens := dossierExecutionTotals(runsByDossier[d.ID])
			if hasWorking {
				histWorking = append(histWorking, workingSec)
			}
			if hasTokens {
				histTokens = append(histTokens, tokens)
			}
			if InWindow(*d.ConfirmedAt, window) {
				named = append(named, d.ID)
				if hasWorking {
					winWorking = append(winWorking, workingSec)
				}
				if hasTokens {
					winTokens = append(winTokens, tokens)
				}
			}
		}

		slices.Sort(named)
		expWorking, medWorking, p95Working := ratioDistribution(histWorking, winWorking, "working-time", asOf)
		expTok, medTok, p95Tok := ratioDistribution(histTokens, winTokens, "token", asOf)
		out = append(out, domain.TierPredictability{
			Tier:               tier,
			SampleSize:         len(named),
			ExpectedWorkingSec: expWorking,
			MedianWorkingRatio: medWorking,
			P95WorkingRatio:    p95Working,
			ExpectedTokens:     expTok,
			MedianTokensRatio:  medTok,
			P95TokensRatio:     p95Tok,
			NamedDossiers:      named,
		})
	}
	return out
}

func dossierExecutionTotals(runs []domain.Run) (workingSec float64, hasWorking bool, tokens float64, hasTokens bool) {
	if len(runs) == 0 {
		return 0, false, 0, false
	}
	hasWorking = true
	leasedAny := false
	var tokSum int64
	for _, run := range runs {
		if run.EndedAt == nil {
			hasWorking = false
		} else if hasWorking {
			if elapsed, ok := run.WorkingTime(*run.EndedAt); ok {
				leasedAny = true
				workingSec += elapsed.Seconds()
			}
		}
		if run.Tokens != nil && *run.Tokens >= 0 {
			hasTokens = true
			tokSum += *run.Tokens
		}
	}
	return workingSec, hasWorking && leasedAny, float64(tokSum), hasTokens
}

func checkTimings(probes []domain.ProbeResult, window domain.TimeRange) *domain.CheckTimings {
	checkMs, checkRuns := map[string]int64{}, map[string]int{}
	pkgMs, pkgRuns := map[string]int64{}, map[string]int{}
	var totalCheckMs, totalPkgMs int64
	for _, p := range probes {
		if !InWindow(p.RecordedAt, window) {
			continue
		}
		if p.DurationMs != nil && *p.DurationMs >= 0 {
			checkMs[string(p.CheckID)] += *p.DurationMs
			checkRuns[string(p.CheckID)]++
			totalCheckMs += *p.DurationMs
		}
		for pkg, ms := range p.PackageDurations {
			if ms < 0 {
				continue
			}
			pkgMs[pkg] += ms
			pkgRuns[pkg]++
			totalPkgMs += ms
		}
	}
	if len(checkMs) == 0 && len(pkgMs) == 0 {
		return nil
	}
	top := func(totals map[string]int64, counts map[string]int, sum int64) []domain.DurationShare {
		out := make([]domain.DurationShare, 0, len(totals))
		for name, ms := range totals {
			share := 0.0
			if sum > 0 {
				share = float64(ms) / float64(sum)
			}
			out = append(out, domain.DurationShare{
				Name: name, Runs: counts[name], WorkingSeconds: float64(ms) / 1000.0, Share: share,
			})
		}
		slices.SortFunc(out, func(a, b domain.DurationShare) int {
			return cmp.Or(cmp.Compare(b.WorkingSeconds, a.WorkingSeconds), cmp.Compare(a.Name, b.Name))
		})
		if len(out) > 10 {
			out = out[:10]
		}
		return out
	}
	return &domain.CheckTimings{
		TotalCheckSeconds:   float64(totalCheckMs) / 1000.0,
		SlowestChecks:       top(checkMs, checkRuns, totalCheckMs),
		TotalPackageSeconds: float64(totalPkgMs) / 1000.0,
		SlowestPackages:     top(pkgMs, pkgRuns, totalPkgMs),
	}
}

func ratioDistribution(hist, win []float64, kind string, asOf time.Time) (expected, medianRatio, p95Ratio domain.Reading[float64]) {
	kindCode := strings.ReplaceAll(kind, "-", "_")
	if len(hist) == 0 {
		reason := ReasonCode("no_historical_tier_measurements_"+kindCode, nil)
		return domain.Unavailable[float64](reason, asOf), domain.Unavailable[float64](reason, asOf), domain.Unavailable[float64](reason, asOf)
	}
	slices.Sort(hist)
	exp := MedianSorted(hist)
	expected = domain.Measured(exp, asOf)
	if len(win) == 0 {
		reason := ReasonCode("no_window_tier_measurements_"+kindCode, nil)
		return expected, domain.Unavailable[float64](reason, asOf), domain.Unavailable[float64](reason, asOf)
	}
	if exp <= 0 {
		reason := ReasonCode("tier_expected_median_zero_"+kindCode, nil)
		return expected, domain.Unavailable[float64](reason, asOf), domain.Unavailable[float64](reason, asOf)
	}
	ratios := make([]float64, len(win))
	for i, actual := range win {
		ratios[i] = actual / exp
	}
	slices.Sort(ratios)
	return expected, domain.Measured(MedianSorted(ratios), asOf), domain.Measured(p95Sorted(ratios), asOf)
}

// aiOverturnRate computes SPEC §13.2: decisions by L2/L3/reviewer/auditor/router later overturned by a human / decisions.
func aiOverturnRate(
	events []domain.AuditRow,
	corrections []Correction,
	byDossier map[domain.ID]dossierDecisions,
	findings []domain.AuditFinding,
	evidence evidenceIndex,
	window domain.TimeRange,
	asOf time.Time,
) Measurement {
	var decisions, overturns cohort

	// Index human active corrections by dossier for L2 and provisional-dismissal overturn checks.
	corrsByDossier := make(map[domain.ID][]Correction)
	for _, c := range corrections {
		if c.DossierID != "" {
			corrsByDossier[c.DossierID] = append(corrsByDossier[c.DossierID], c)
		}
	}

	// 1. L2 coordinator decisions (EventL2Decision) and 5. Router updates (EventRouterUpdated).
	var humanRouterRollbacks []domain.AuditRow
	for _, ev := range events {
		if ev.Kind == domain.EventRouterRolledBack && ev.Actor.Kind == domain.PrincipalHuman && InWindow(ev.At, window) {
			humanRouterRollbacks = append(humanRouterRollbacks, ev)
		}
	}
	for _, ev := range events {
		if !InWindow(ev.At, window) {
			continue
		}
		switch ev.Kind {
		case domain.EventL2Decision:
			decisions.count++
			decisions.addEvent(ev)
			var did domain.ID
			if ev.DossierID != nil {
				did = *ev.DossierID
				decisions.dossiers = append(decisions.dossiers, did)
			}
			for _, c := range corrsByDossier[did] {
				if c.Event.At.After(ev.At) {
					overturns.count++
					overturns.addEvent(ev)
					overturns.addEvent(c.Event)
					if did != "" {
						overturns.dossiers = append(overturns.dossiers, did)
					}
					break
				}
			}
		case domain.EventRouterUpdated:
			if ev.Actor.Kind == domain.PrincipalHuman {
				continue
			}
			decisions.count++
			decisions.addEvent(ev)
			for _, rb := range humanRouterRollbacks {
				if rb.At.After(ev.At) {
					overturns.count++
					overturns.addEvent(ev)
					overturns.addEvent(rb)
					break
				}
			}
		}
	}

	// 2a. L3 state-mutating steers overturned by a later human steer in the same scope.
	for dossierID, d := range byDossier {
		for _, s := range d.steers {
			if s.Author.Kind != domain.PrincipalL3 || s.Kind != domain.SteerStateMutating ||
				s.Disposition != domain.SteerApplied || !InWindow(s.CreatedAt, window) {
				continue
			}
			decisions.count++
			decisions.dossiers = append(decisions.dossiers, dossierID)
			evidence.add(&decisions, s.ID, domain.EventSteerApplied)
			if l3SteerOverturned(s, d.steers) {
				overturns.count++
				overturns.dossiers = append(overturns.dossiers, dossierID)
				evidence.add(&overturns, s.ID, domain.EventSteerApplied)
			}
		}
	}

	// 2b. L3 delegated verdicts & 3. Reviewer agent verdicts overturned by human denial or disagreeing later human verdict.
	for dossierID, d := range byDossier {
		for _, v := range d.verdicts {
			if (v.Provenance != domain.VerdictL3Delegated && v.Provenance != domain.VerdictAgent) || !InWindow(v.CreatedAt, window) {
				continue
			}
			decisions.count++
			decisions.dossiers = append(decisions.dossiers, dossierID)
			evidence.add(&decisions, v.ID, domain.EventVerdictRecorded)
			if VerdictDenied(v, asOf) || slices.ContainsFunc(d.verdicts, func(other domain.Verdict) bool {
				return HumanVerdictOverrides(v, other, asOf)
			}) {
				overturns.count++
				overturns.dossiers = append(overturns.dossiers, dossierID)
				evidence.add(&overturns, v.ID, domain.EventVerdictRecorded)
			}
		}
	}

	// 2c. L3 provisional finding dismissals & 4. Auditor findings verbatim-dismissed by human.
	for _, f := range findings {
		if InWindow(f.CreatedAt, window) {
			decisions.count++
			if f.DossierID != "" {
				decisions.dossiers = append(decisions.dossiers, f.DossierID)
			}
			addFindingEvidence(f.ID, evidence, &decisions)
			if f.State == domain.FindingDismissed && f.DismissalSource == domain.DismissalHumanVerbatim {
				overturns.count++
				if f.DossierID != "" {
					overturns.dossiers = append(overturns.dossiers, f.DossierID)
				}
				addFindingEvidence(f.ID, evidence, &overturns)
			}
		}
		if f.State == domain.FindingDismissed && f.DismissalSource == domain.DismissalL3Provisional &&
			f.DecidedAt != nil && InWindow(*f.DecidedAt, window) {
			decisions.count++
			if f.DossierID != "" {
				decisions.dossiers = append(decisions.dossiers, f.DossierID)
			}
			addFindingEvidence(f.ID, evidence, &decisions)
			for _, c := range corrsByDossier[f.DossierID] {
				if c.Category == f.Category && c.Event.At.After(f.CreatedAt) && c.Event.At.Sub(f.CreatedAt) <= HitWindow {
					overturns.count++
					if f.DossierID != "" {
						overturns.dossiers = append(overturns.dossiers, f.DossierID)
					}
					addFindingEvidence(f.ID, evidence, &overturns)
					overturns.addEvent(c.Event)
					break
				}
			}
		}
	}

	return rate(AIOverturnRate, overturns, decisions, asOf, "no AI decisions in the window")
}

func l3SteerOverturned(l3 domain.Steer, steers []domain.Steer) bool {
	for _, other := range steers {
		if other.Disposition == domain.SteerApplied && HumanSteerOverrides(l3, other) {
			return true
		}
	}
	return false
}

func activeGlobalRuleCount(ctx context.Context, rd store.Reader, evidence evidenceIndex, asOf time.Time) (Measurement, error) {
	m := measurement(ActiveGlobalRuleCount, asOf, cohort{}, cohort{})
	gv, err := rd.ActiveGenome(ctx, domain.TrackPolicyPack)
	if errors.Is(err, store.ErrNotFound) {
		m.Reading.Unavailable = "no active policy_pack genome version"
		return m, nil
	}
	if err != nil {
		return Measurement{}, fmt.Errorf("read active policy_pack genome: %w", err)
	}
	var payload domain.PolicyPackPayload
	if err := json.Unmarshal([]byte(gv.PayloadJSON), &payload); err != nil {
		return Measurement{}, fmt.Errorf("decode active policy_pack payload: %w", err)
	}
	var ev cohort
	evidence.add(&ev, domain.ID(gv.Label), domain.EventPolicyPromoted, domain.EventPolicyRolledBack)
	m = measurement(ActiveGlobalRuleCount, asOf, cohort{}, ev)
	m.Reading.Value = new(float64(len(payload.GlobalRules)))
	return m, nil
}

func toMetricReading(m Measurement, category string) domain.MetricReading {
	ev := domain.EmptyEvidence()
	if len(m.Evidence.EventIDs) > 0 {
		ev.EventIDs = m.Evidence.EventIDs
	}
	if len(m.Evidence.ArtifactHashes) > 0 {
		ev.ArtifactHashes = m.Evidence.ArtifactHashes
	}
	return domain.MetricReading{
		Name:           string(m.Name),
		Category:       category,
		Reading:        m.Reading,
		Ratio:          (*domain.MetricRatio)(m.Ratio),
		SampleSize:     m.SampleSize,
		NamedDossiers:  m.NamedDossiers,
		ObservationIDs: m.ObservationIDs,
		Evidence:       ev,
	}
}

// EarliestDossier returns the ledger's oldest dossier creation time, nil when there are none yet
// (SPEC §5.2 item 7): every window reaching further back than this sees the same data as one
// starting here, which the UI reports rather than leaving windows looking identical for no reason.
func EarliestDossier(dossiers []domain.Dossier) *time.Time {
	var earliest *time.Time
	for _, d := range dossiers {
		if earliest == nil || d.CreatedAt.Before(*earliest) {
			created := d.CreatedAt
			earliest = &created
		}
	}
	return earliest
}

func mergeEvidence(items ...domain.Evidence) domain.Evidence {
	ev := domain.EmptyEvidence()
	for _, item := range items {
		ev.EventIDs = append(ev.EventIDs, item.EventIDs...)
		ev.ArtifactHashes = append(ev.ArtifactHashes, item.ArtifactHashes...)
	}
	slices.Sort(ev.EventIDs)
	slices.Sort(ev.ArtifactHashes)
	ev.EventIDs = slices.Compact(ev.EventIDs)
	ev.ArtifactHashes = slices.Compact(ev.ArtifactHashes)
	return ev
}

// actionCounts tallies order, runtime, restart and replay actions in window by supervisor, L2 and rules.
func actionCounts(actions []domain.AuditRow, asks []domain.Ask, window domain.TimeRange) []domain.ActionCounts {
	out := []domain.ActionCounts{{Kind: "order"}, {Kind: "runtime"}, {Kind: "restart"}, {Kind: "replay"}}
	byKind := map[string]*domain.ActionCounts{"order": &out[0], "runtime": &out[1], "restart": &out[2], "replay": &out[3]}
	add := func(kind string, actor domain.Principal) {
		row := byKind[kind]
		switch actor.Kind {
		case domain.PrincipalL3:
			row.Supervisor++
		case domain.PrincipalRun:
			row.L2++
		case domain.PrincipalKernel:
			row.Rules++
		}
	}
	askByID := make(map[domain.ID]domain.Ask, len(asks))
	for _, a := range asks {
		askByID[a.ID] = a
	}
	for _, ev := range actions {
		if !InWindow(ev.At, window) {
			continue
		}
		switch ev.Kind {
		case domain.EventDependencyChanged, domain.EventDossierFirstSet, domain.EventLimitSet:
			add("order", ev.Actor)
		case domain.EventRunFailover:
			add("runtime", domain.Principal{Kind: domain.PrincipalKernel})
		case domain.EventDossierSteered, domain.EventIntentRevised:
			if slices.ContainsFunc(ev.Detail.Changes, func(ch domain.FieldChange) bool {
				return ch.Field == "required_capabilities" || ch.Field == "min_model_tier"
			}) {
				add("runtime", ev.Actor)
			} else if ev.Kind == domain.EventDossierSteered && ev.Actor.Kind == domain.PrincipalL3 &&
				(ev.Detail.ReasonCode == string(domain.SteerReactivate) || ev.Detail.ReasonCode == string(domain.SteerApproach)) {
				add("restart", ev.Actor)
			}
		case domain.EventRunRevoked:
			if ev.Actor.Kind == domain.PrincipalRun {
				switch ev.Detail.ReasonCode {
				case "coordinator_restart", "coordinator_patch", "coordinator_redesign":
					add("restart", ev.Actor)
				}
			}
		case domain.EventRuleApplied:
			_, did, _ := strings.Cut(ev.Detail.ReasonCode, ":")
			switch did {
			case "restarted", "resumed", "requeued":
				add("restart", domain.Principal{Kind: domain.PrincipalKernel})
			case "replayed":
				add("replay", domain.Principal{Kind: domain.PrincipalKernel})
			}
		case domain.EventL2Decision:
			if (ev.Detail.ReasonCode == string(domain.CoordPatch) || ev.Detail.ReasonCode == string(domain.CoordRedesign)) &&
				l2CauseContains(ev, string(domain.WakeMergeConflict)) {
				add("replay", ev.Actor)
			}
		case domain.EventAskAnswered:
			if ev.Actor.Kind != domain.PrincipalL3 {
				continue
			}
			ask := askByID[ev.EntityID]
			if ask.AnswerOption != nil && *ask.AnswerOption == "retry" {
				if ask.Is(domain.AboutMergeRefused) || ask.Is(domain.AboutMergeScope) {
					add("replay", ev.Actor)
				} else {
					add("restart", ev.Actor)
				}
			}
		}
	}
	return out
}

func l2CauseContains(ev domain.AuditRow, cause string) bool {
	for _, ch := range ev.Detail.Changes {
		if ch.Field == domain.L2CauseField {
			var s string
			if json.Unmarshal(ch.After, &s) == nil {
				return strings.Contains(s, cause)
			}
		}
	}
	return false
}
