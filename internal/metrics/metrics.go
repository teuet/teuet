// Package metrics computes baseline ledger measurements in L0 (SPEC §13).
package metrics

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// Metric definitions and reporting thresholds are fixed by SPEC §13 and Appendix A.
const (
	DefinitionVersion = 8 // 8: landings count in the linkage rate; defects follow the first confirmation
	Window            = 28 * 24 * time.Hour
	DefectMaturity    = 30 * 24 * time.Hour
	HitWindow         = 24 * time.Hour
	MinSample         = 10
)

// Name identifies a metric or confirmation breakdown (SPEC §13.1–§13.3).
type Name string

const (
	ActiveCorrections Name = "active_corrections_per_confirmed"
	// ReportedDefectRate measures ledger-reported defects.
	ReportedDefectRate Name = "post_confirmation_defect_rate"
	HumanInterventions Name = "human_interventions_per_confirmed"
	AskResponseMedian  Name = "ask_response_median_seconds"
	AskResponseP95     Name = "ask_response_p95_seconds"
	LinkageRate        Name = "linkage_rate"

	// Cost and meta-overhead metrics (SPEC §13.1, §13.3).
	CostPerConfirmed  Name = "cost_per_confirmed_dossier"
	MetaOverheadShare Name = "meta_overhead_share"

	// Diagnostic and structure metrics (SPEC §5.5–§5.6, §13.2–§13.3).
	AuditPrecision         Name = "audit_precision"
	AuditCatchRate         Name = "audit_catch_rate"
	FindingsPer100Dossiers Name = "findings_per_100_dossiers"
	BlindSampleMissRate    Name = "blind_sample_miss_rate"
	AIOverturnRate         Name = "ai_decision_overturn_rate"
	ActiveGlobalRuleCount  Name = "active_global_rule_count"
)

// Measurement carries a value or reason, raw counts for ratios, and source evidence.
// Rates below MinSample show raw counts. Cost ratios describe coverage (SPEC §13.4).
type Measurement struct {
	Name           Name
	Reading        domain.Reading[float64]
	Ratio          *Ratio
	SampleSize     int
	NamedDossiers  []domain.ID
	ObservationIDs []domain.ID
	Evidence       domain.Evidence
}

// Ratio gives the ledger counts behind a rate, even when displayed without a percentage (SPEC §13.4).
type Ratio struct {
	Numerator   int
	Denominator int
}

// Report is the versioned baseline with its cohort window and confirmation breakdown (SPEC §13–§14).
type Report struct {
	ContractVersion         int
	MetricDefVer            int
	AsOf                    time.Time
	Window                  domain.TimeRange
	RepoIDs                 []domain.ID
	Repositories            []domain.RepositoryStatus
	BaselineExcluded        int
	BaselineExclusionReason string
	ConfirmedByBasis        map[domain.ConfirmBasis]int
	Measurements            []Measurement
	SharedSupervisorCost    *domain.Reading[float64]
}

// ProfileFunc projects the kernel's scorecard from the same facts as model use.
type ProfileFunc func(*domain.EfficiencyView, []domain.Dossier, []domain.Run, map[domain.ID]bool, []domain.PoolSnapshot, Prices)

// Reporter reads one consistent L0 measurement snapshot (SPEC §1.3 K4, §13, §14.1).
// A zero window requests the default window ending at the injected clock.
type Reporter interface {
	Report(context.Context, domain.TimeRange) (Report, error)
	// Efficiency reports cost, predictability, and governance (SPEC §5.5–§5.6, §13, §14.1–§14.2).
	Efficiency(context.Context, domain.TimeRange) (domain.EfficiencyView, error)
	EfficiencyAt(ctx context.Context, window, resources domain.TimeRange, profiles ProfileFunc) (domain.EfficiencyView, error)
}

// New constructs a read-only reporter using ledger snapshots and deterministic time (SPEC §1.3 K2, §13).
// scanInterval is the observer's scan interval; repository scan readings go stale past a multiple of it.
func New(db store.Store, clock domain.Clock, scanInterval time.Duration) Reporter {
	return &reporter{db: db, clock: clock, scanInterval: scanInterval}
}

type reporter struct {
	db interface {
		View(context.Context, func(store.Reader) error) error
	}
	clock        domain.Clock
	scanInterval time.Duration
}

// Earlier openings, scans and run events can supply evidence for a window.
var historicalEvidence = []domain.EventKind{
	domain.EventDossierStateChanged, domain.EventDefectReported, domain.EventDossierReopened,
	domain.EventAskOpened, domain.EventRepoScanned, domain.EventSideEffectCommitted,
	domain.EventRunCompleted, domain.EventRunReceipt, domain.EventHostedTokenUsage,
}

var windowEvidence = []domain.EventKind{
	domain.EventAskAnswered, domain.EventAskTimedOut, domain.EventObservationRecorded,
}

func efficiencyEvidence(window domain.TimeRange) (store.AuditFilter, []domain.EventKind) {
	history := slices.Concat(historicalEvidence, m2EvidenceKinds)
	current := slices.Concat(windowEvidence, []domain.EventKind{
		domain.EventL2Decision, domain.EventRouterUpdated, domain.EventRouterRolledBack,
	})
	return store.AuditFilter{
		Window:       window,
		HistoryKinds: append(history, domain.EventRunQueued, domain.EventRunFailover),
		MetricActions: append(current,
			domain.EventDependencyChanged, domain.EventDossierFirstSet, domain.EventLimitSet, domain.EventRunFailover,
			domain.EventDossierSteered, domain.EventIntentRevised, domain.EventRunRevoked, domain.EventRuleApplied,
		),
	}, slices.Concat(history, current)
}

func (r *reporter) Report(ctx context.Context, window domain.TimeRange) (Report, error) {
	return r.measure(ctx, window, window, nil, nil)
}

// measure uses one ledger snapshot for the selected window and its comparison.
func (r *reporter) measure(ctx context.Context, window, resources domain.TimeRange, efficiency *domain.EfficiencyView, profiles ProfileFunc) (Report, error) {
	asOf := domain.UTC(r.clock.Now())
	window, err := normalizeWindow(window, asOf)
	if err != nil {
		return Report{}, err
	}
	var report Report
	err = r.db.View(ctx, func(rd store.Reader) error {
		dossiers, err := rd.MetricDossiers(ctx)
		if err != nil {
			return fmt.Errorf("read dossiers: %w", err)
		}
		asks, err := rd.Asks(ctx, nil)
		if err != nil {
			return fmt.Errorf("read Asks: %w", err)
		}
		kinds := slices.Concat(historicalEvidence, windowEvidence)
		prior, hasPrior := priorWindowOf(window)
		actionWindow := window
		if efficiency != nil && window.To.Equal(asOf) {
			actionWindow.To = asOf.Add(time.Microsecond)
		}
		filter := store.AuditFilter{Kinds: kinds}
		if efficiency != nil {
			filter, kinds = efficiencyEvidence(actionWindow)
			if hasPrior {
				filter.Window.From = prior.From
			}
		}
		auditRows, err := rd.Audit(ctx, filter)
		if err != nil {
			return fmt.Errorf("read metric evidence: %w", err)
		}
		evidence := indexEvidence(auditRows, kinds)
		bounds := window
		if hasPrior && efficiency != nil {
			bounds.From = prior.From
		}
		var history []domain.ID
		for _, d := range dossiers {
			confirmed := d.ConfirmedAt != nil && InWindow(*d.ConfirmedAt, bounds)
			if efficiency != nil && !confirmed {
				first, _ := firstConfirmation(d, evidence)
				confirmed = !first.IsZero() && InWindow(first, bounds) || d.State == domain.DossierConfirmed &&
					d.ComplexityTier != nil && d.ConfirmedAt != nil && (window.To.IsZero() || d.ConfirmedAt.Before(window.To))
			}
			if confirmed {
				history = append(history, d.ID)
			}
		}
		waste := wasteWindow(asOf)
		runs, err := rd.MetricRuns(ctx, bounds, history, waste)
		if err != nil {
			return fmt.Errorf("read runs: %w", err)
		}
		pools, err := rd.Pools(ctx, nil)
		if err != nil {
			return fmt.Errorf("read model prices: %w", err)
		}
		prices := ModelPrices(pools)
		// The waste measure keeps the recorded runs, as its alert does; every other figure
		// prices a total without a breakdown with the mix of its runtime and model.
		recorded := runs
		runs = domain.EstimateTokenParts(runs)
		// Both windows share the same facts. Only the actions and cohorts differ.
		repos := sync.OnceValues(func() ([]domain.Repository, error) { return rd.Repositories(ctx) })
		observations := sync.OnceValues(func() ([]domain.Observation, error) { return rd.Observations(ctx, nil) })
		findings := sync.OnceValues(func() ([]domain.AuditFinding, error) { return rd.AuditFindings(ctx, nil) })
		rules := sync.OnceValues(func() (Measurement, error) { return activeGlobalRuleCount(ctx, rd, evidence, asOf) })
		var decisions decisions
		sideEffects := sync.OnceValues(func() ([]domain.SideEffect, error) {
			return rd.SideEffects(ctx, store.SideEffectFilter{})
		})

		project := func(window domain.TimeRange, report *Report, efficiency *domain.EfficiencyView, includeUsage bool) error {
			*report = Report{
				ContractVersion: domain.ReadContractVersion,
				MetricDefVer:    DefinitionVersion,
				AsOf:            asOf,
				Window:          window,
			}
			var actions []domain.AuditRow
			if efficiency == nil {
				actions, err = rd.Audit(ctx, store.AuditFilter{Window: window, MetricActions: []domain.EventKind{}})
				if err != nil {
					return fmt.Errorf("read metric audit facts: %w", err)
				}
			} else {
				bounds := window
				if includeUsage {
					bounds = actionWindow
				}
				for _, row := range auditRows {
					if InWindow(row.At, bounds) && filter.IncludesAction(row) {
						actions = append(actions, row)
					}
				}
			}
			if decisions.verdicts == nil {
				decisions, err = loadDecisions(ctx, rd, dossiers, actions, efficiency != nil)
				if err != nil {
					return err
				}
			}

			confirmed, mature, defects, immature := confirmationCohorts(dossiers, evidence, report)
			var corrections, interventions cohort
			var active []Correction
			for _, event := range actions {
				if !InWindow(event.At, window) {
					continue
				}
				if c, ok := ClassifyCorrection(event, decisions.steers[event.EntityID], decisions.verdicts[event.EntityID], asOf); ok {
					corrections.count++
					corrections.addEvent(event)
					if efficiency != nil && event.EntityKind != domain.EntityGenome { // no audit finding could predict a rule
						active = append(active, c)
					}
				}
				if event.Detail.HumanIntervention {
					interventions.count++
					interventions.addEvent(event)
				}
			}
			median, p95 := askResponseTimes(asks, evidence, window, asOf)
			linkage, err := linkageRate(repos, observations, sideEffects, evidence, auditRows, window, asOf, r.scanInterval, report)
			if err != nil {
				return err
			}
			costPer, metaShare, metaOverheadTotals, sharedSupervisor := costMetrics(runs, auditRows, prices, confirmed, evidence, window, asOf)
			report.SharedSupervisorCost = sharedSupervisor
			report.Measurements = []Measurement{
				rate(ActiveCorrections, corrections, confirmed, asOf, "no confirmed dossiers in the window"),
				rate(HumanInterventions, interventions, confirmed, asOf, "no confirmed dossiers in the window"),
				rate(ReportedDefectRate, defects, mature, asOf, immature),
				median, p95, linkage, costPer, metaShare,
			}
			if efficiency == nil {
				return nil
			}
			*efficiency, err = projectEfficiency(ctx, rd, findings, rules, *report, dossiers, runs, auditRows, evidence, decisions, active, confirmed, prices, metaOverheadTotals, includeUsage, pools, profiles)
			if err != nil || !includeUsage {
				return err
			}
			efficiency.Actions = actionCounts(actions, asks, window)
			usageWindow := window
			if usageWindow.To.IsZero() || usageWindow.To.After(asOf) {
				usageWindow.To = asOf
			}
			if resources == (domain.TimeRange{}) {
				resources = usageWindow
			} else if resources.To.IsZero() || resources.To.After(asOf) {
				resources.To = asOf
			}
			usage := store.TokenReport(usageWindow, dossiers, runs, auditRows, decisions.verdicts)
			usage.Resources, err = rd.ResourceReport(ctx, resources)
			if err != nil {
				return fmt.Errorf("read resources: %w", err)
			}
			efficiency.TokenReport = &usage
			var hosted []domain.AuditRow
			for _, row := range auditRows {
				if row.Kind == domain.EventHostedTokenUsage && InWindow(row.At, waste) {
					hosted = append(hosted, row)
				}
			}
			efficiency.TokenWaste = MeasureTokenWaste(dossiers, recorded, hosted, prices, asOf)
			efficiency.TokenWasteChanges, err = TokenWasteChanges(actions)
			return err
		}
		if err := project(window, &report, efficiency, true); err != nil || efficiency == nil {
			return err
		}
		elapsed, elapsedEvidence := itemElapsed(dossiers, runs, evidence, window, asOf)
		efficiency.ItemElapsed = &domain.ItemElapsed{Current: elapsed}
		effects, err := sideEffects()
		if err != nil {
			return fmt.Errorf("read landing side effects: %w", err)
		}
		landing, landingEvidence := landingToConfirmation(dossiers, effects, auditRows, window, asOf)
		efficiency.LandingToConfirmation = &landing
		efficiency.Evidence = mergeEvidence(efficiency.Evidence, elapsedEvidence, landingEvidence)
		if !hasPrior {
			const reason = "window has no fixed length"
			fillPriorUnavailable(efficiency, asOf, reason)
			efficiency.ItemElapsed.PriorUnavailable = reason
			return nil
		}
		var priorView domain.EfficiencyView
		var priorReport Report
		if err := project(prior, &priorReport, &priorView, false); err != nil {
			return err
		}
		applyPrior(efficiency, priorView)
		priorElapsed, priorEvidence := itemElapsed(dossiers, runs, evidence, prior, asOf)
		efficiency.ItemElapsed.Prior = &priorElapsed
		efficiency.Evidence = mergeEvidence(efficiency.Evidence, priorEvidence)
		return nil
	})
	if err != nil {
		name := "report"
		if efficiency != nil {
			name = "efficiency"
		}
		return Report{}, fmt.Errorf("%s metrics: %w", name, err)
	}
	return report, nil
}

func normalizeWindow(window domain.TimeRange, asOf time.Time) (domain.TimeRange, error) {
	if window.From.IsZero() && window.To.IsZero() {
		return domain.TimeRange{From: asOf.Add(-Window), To: asOf}, nil
	}
	window = domain.TimeRange{From: window.From.UTC(), To: window.To.UTC()}
	if !window.From.IsZero() && !window.To.IsZero() && window.From.After(window.To) {
		return domain.TimeRange{}, errors.New("metrics window starts after it ends")
	}
	return window, nil
}

type cohort struct {
	count        int
	dossiers     []domain.ID
	observations []domain.ID
	evidence     domain.Evidence
}

func (c *cohort) addEvent(event domain.AuditRow) {
	c.evidence.EventIDs = append(c.evidence.EventIDs, event.EventID)
	c.evidence.ArtifactHashes = append(c.evidence.ArtifactHashes, event.Detail.ArtifactHashes...)
}

func rate(name Name, numerator, denominator cohort, freshness time.Time, emptyReason string) Measurement {
	m := measurement(name, freshness, denominator, numerator)
	if m.SampleSize == 0 {
		m.Reading.Unavailable = emptyReason
		return m
	}
	m.Ratio = &Ratio{Numerator: numerator.count, Denominator: denominator.count}
	if m.SampleSize >= MinSample {
		m.Reading.Value = new(float64(numerator.count) / float64(denominator.count))
	}
	return m
}

func measurement(name Name, freshness time.Time, samples, extra cohort) Measurement {
	measured := domain.BasisMeasured
	return Measurement{
		Name:           name,
		Reading:        domain.Reading[float64]{Basis: &measured, Freshness: &freshness},
		SampleSize:     samples.count,
		NamedDossiers:  orderedUnion(samples.dossiers, extra.dossiers),
		ObservationIDs: orderedUnion(samples.observations, extra.observations),
		Evidence: domain.Evidence{
			EventIDs:       orderedUnion(samples.evidence.EventIDs, extra.evidence.EventIDs),
			ArtifactHashes: orderedUnion(samples.evidence.ArtifactHashes, extra.evidence.ArtifactHashes),
		},
	}
}

func orderedUnion[T cmp.Ordered](a, b []T) []T {
	result := slices.Concat(a, b)
	slices.Sort(result)
	return slices.Compact(result)
}

// InWindow checks exact half-open bounds; zero endpoints are unbounded.
func InWindow(at time.Time, window domain.TimeRange) bool {
	return (window.From.IsZero() || !at.Before(window.From)) && (window.To.IsZero() || at.Before(window.To))
}

func MedianSorted(values []float64) float64 {
	n := len(values)
	return (values[(n-1)/2] + values[n/2]) / 2
}

func p95Sorted(values []float64) float64 {
	n := len(values)
	return values[n-1-n/20] // ceil(0.95 * n), converted to a zero-based index.
}
