package evolution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

const (
	calibrationPolicy = "proposal-eligible"
	calibrationHuman  = "forbidden zone"
	calibrationOp     = "operator-only"
	calibrationDay    = 24 * time.Hour
	// SPEC Appendix A requires two UTC days of samples and cap evidence.
	calibrationMinDays = 2
)

// CalibrationParameter reports observed values in Unit and a recommendation
// only when the sample meets the existing tier-median minimum.
type CalibrationParameter struct {
	Name           string   `json:"parameter"`
	Unit           string   `json:"unit"`
	Eligibility    string   `json:"eligibility"`
	N              int      `json:"n"`
	P50            *float64 `json:"p50"`
	P90            *float64 `json:"p90"`
	Recommendation *float64 `json:"recommendation"`
	Rationale      string   `json:"rationale"`
}

// Calibration is a read-only report over one ledger snapshot.
type Calibration struct {
	From       time.Time              `json:"from"`
	AsOf       time.Time              `json:"as_of"`
	MinSamples int                    `json:"min_samples"`
	Parameters []CalibrationParameter `json:"parameters"`

	diff     domain.PolicyDiff
	evidence map[domain.ID]bool
}

// calibrationCases are dossiers that show a default matters, with the time
// the evidence was observed.
type calibrationCases struct {
	ids []domain.ID
	at  []time.Time
}

func (s *calibrationCases) add(id domain.ID, at time.Time) {
	if id == "" || at.IsZero() {
		return
	}
	s.ids = append(s.ids, id)
	s.at = append(s.at, at.UTC())
}

type calibrationSamples struct {
	values []float64
	at     []time.Time
	// relaxed: the cap fired, a human released it, and the dossier was confirmed.
	relaxed calibrationCases
	// futile: work continued after the outcome was already failure, at measured cost.
	futile calibrationCases
}

func (s *calibrationSamples) add(value float64, at time.Time) {
	s.values = append(s.values, value)
	s.at = append(s.at, at)
}

func (c *Calibration) parameter(name, unit, eligibility string, values []float64) *CalibrationParameter {
	row := CalibrationParameter{Name: name, Unit: unit, Eligibility: eligibility, N: len(values)}
	if row.N > 0 {
		sorted := slices.Clone(values)
		slices.Sort(sorted)
		row.P50 = new(sorted[(row.N-1)/2]/2 + sorted[row.N/2]/2)
		row.P90 = new(sorted[row.N-1-row.N/10])
	}
	if row.N < c.MinSamples {
		row.Rationale = "insufficient data"
	} else {
		row.Rationale = fmt.Sprintf("default not binding (%d, %.6g, %.6g)", row.N, *row.P50, *row.P90)
	}
	c.Parameters = append(c.Parameters, row)
	return &c.Parameters[len(c.Parameters)-1]
}

// threshold recommends a one-step change when recorded cap outcomes recur.
func (c *Calibration) threshold(name, unit string, samples calibrationSamples, current int, change *int) {
	row := c.parameter(name, unit, calibrationPolicy, samples.values)
	if row.N < c.MinSamples {
		return
	}
	// SPEC §6.3: three occurrences across two dossiers is a pattern, not an anecdote.
	raise := recurring(samples.relaxed.ids)
	cut := recurring(samples.futile.ids) && current > 1
	if !raise && !cut {
		return
	}
	days := distinctDays(samples.at)
	if raise {
		days = min(days, distinctDays(samples.relaxed.at))
	}
	if cut {
		days = min(days, distinctDays(samples.futile.at))
	}
	switch {
	case days < calibrationMinDays:
		row.Rationale = fmt.Sprintf("sample spans %d distinct days; need %d", days, calibrationMinDays)
	case raise && cut:
		row.Rationale = fmt.Sprintf("evidence conflicts (%d, %.6g, %.6g)", row.N, *row.P50, *row.P90)
	case raise:
		c.advise(row, current+1, samples.relaxed.ids, change)
		row.Rationale = "Cap bound, and the dossiers confirmed after a human relaxed it. Raise the default by one."
	default:
		c.advise(row, current-1, samples.futile.ids, change)
		row.Rationale = "Rounds continued after the outcome was already failure and spent measured cost. Cut the default by one."
	}
}

func (c *Calibration) advise(row *CalibrationParameter, next int, ids []domain.ID, change *int) {
	row.Recommendation = new(float64(next))
	*change = next
	c.diff.TargetFields = append(c.diff.TargetFields, row.Name)
	for _, id := range ids {
		c.evidence[id] = true
	}
}

func recurring(ids []domain.ID) bool {
	if len(ids) < ProposalMinOccurrences {
		return false
	}
	seen := make(map[domain.ID]struct{}, len(ids))
	for _, id := range ids {
		if id != "" {
			seen[id] = struct{}{}
		}
	}
	return len(seen) >= ProposalMinDossiers
}

func distinctDays(times []time.Time) int {
	seen := make(map[time.Time]struct{}, len(times))
	for _, at := range times {
		if at.IsZero() {
			continue
		}
		seen[at.UTC().Truncate(calibrationDay)] = struct{}{}
	}
	return len(seen)
}

// Calibrate reads telemetry as of now. Times delimiting a sample are recorded
// ledger times. Incomplete observations do not enter completed distributions.
func Calibrate(ctx context.Context, r store.Reader, lookback time.Duration, now time.Time) (Calibration, error) {
	if lookback <= 0 {
		return Calibration{}, errors.New("calibration window must be positive")
	}
	now = domain.UTC(now)
	c := Calibration{
		From: now.Add(-lookback), AsOf: now, MinSamples: dispatch.TierMedianMinSamples,
		diff: domain.PolicyDiff{Thresholds: &domain.PolicyThresholds{}}, evidence: make(map[domain.ID]bool),
	}
	w := domain.TimeRange{From: c.From, To: now.Add(time.Microsecond)}
	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return Calibration{}, err
	}
	runs, err := r.Runs(ctx, nil)
	if err != nil {
		return Calibration{}, err
	}
	events, err := r.Audit(ctx, store.AuditFilter{Window: domain.TimeRange{To: w.To}})
	if err != nil {
		return Calibration{}, err
	}
	// Preserve the ledger's cursor order for simultaneous events.
	slices.SortStableFunc(events, func(a, b domain.AuditRow) int { return a.At.Compare(b.At) })
	asks, err := r.Asks(ctx, nil)
	if err != nil {
		return Calibration{}, err
	}
	versions, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
	if err != nil {
		return Calibration{}, err
	}
	var current domain.PolicyThresholds
	for _, version := range versions {
		if version.Active {
			payload, err := decodePolicy(version)
			if err != nil {
				return Calibration{}, err
			}
			current = payload.Thresholds
			break
		}
	}

	inactivity, waits, stalls, shardPeaks := calibrationActivity(events, dossiers, asks, w)
	reworks, reviews, delivery, costs := calibrationExecution(dossiers, runs, w)
	claims, defects := calibrationFollowup(events, dossiers, w)
	cooldown, ruleGaps, err := calibrationLineage(versions, w)
	if err != nil {
		return Calibration{}, err
	}
	reworkCap := calibrationDefault(current.ReworkEscalationThreshold, dispatch.ReworkEscalationThreshold)
	inactivity.relaxed, reworks.relaxed, reworks.futile = calibrationCapEvidence(events, dossiers, runs, reworkCap, w)
	t := c.diff.Thresholds
	c.threshold("auto_park_days", "days", inactivity,
		calibrationDefault(current.AutoParkDays, audit.InactivityPolicy(nil).Days(domain.Dossier{})), &t.AutoParkDays)
	c.threshold("rework_escalation_threshold", "reworks", reworks, reworkCap, &t.ReworkEscalationThreshold)
	c.parameter("review_rounds_max", "rounds", calibrationPolicy, reviews)
	c.parameter("promotion_cooldown_days", "days", calibrationPolicy, cooldown)
	c.parameter("rule_expiry_days", "days", calibrationPolicy, ruleGaps)
	c.parameter("observation_window_days", "days", calibrationPolicy, defects)

	c.parameter("hot_shard_active_dossiers", "dossiers", calibrationOp, shardPeaks)
	triggers, err := r.WakeTriggers(ctx, "", false)
	if err != nil {
		return Calibration{}, err
	}
	coalesced, revisionWakes, shardWakes := calibrationCoordination(triggers, runs, w)
	c.parameter("l2_coalesce_window", "seconds", calibrationOp, coalesced)
	c.parameter("l2_wakes_per_dossier_rev", "wakes", calibrationPolicy, revisionWakes)
	c.parameter("l2_wakes_per_shard_hour", "wakes", calibrationPolicy, shardWakes)
	c.parameter("unclaimed_ttl", "days", calibrationOp, claims)
	c.parameter("defect_maturity_window", "days", calibrationHuman, defects)
	for _, row := range []struct {
		name    string
		samples []float64
	}{
		{"idle_wait_l2", waits[domain.WaitL2]},
		{"idle_wait_l3", waits[domain.WaitL3]},
		{"delivered_unconfirmed", delivery},
		{"ready_unrunnable", waits[domain.WaitNode]},
		{"dispatch_stall", stalls},
	} {
		c.parameter(row.name, "hours", calibrationHuman, row.samples)
	}
	for _, tier := range []domain.ComplexityTier{domain.ComplexityS, domain.ComplexityM, domain.ComplexityL} {
		for _, cap := range []struct {
			name       string
			multiplier float64
		}{
			{"run_cost_cap", dispatch.RunCapMultiplier},
			{"dossier_cost_cap", dispatch.DossierCapMultiplier},
		} {
			row := c.parameter(cap.name+"["+string(tier)+"]", "USD", calibrationHuman, costs[tier])
			if row.N >= c.MinSamples {
				row.Recommendation = new(*row.P50 * cap.multiplier)
				row.Rationale = "Apply the existing cap multiplier to the window median measured worker/reviewer cost."
			}
		}
	}
	findings, err := r.AuditFindings(ctx, nil)
	if err != nil {
		return Calibration{}, err
	}
	c.calibrateAudit(asks, findings, w)
	return c, nil
}

func calibrationDefault(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

// Proposal forms one normal draft from changed policy thresholds. The existing
// recurrence check supplies the named failure cluster and enforces throttling.
func (c Calibration) Proposal(ctx context.Context, r store.Reader) (*ProposalDraft, string, error) {
	if len(c.diff.TargetFields) == 0 {
		return nil, "no policy threshold changes with sufficient data", nil
	}
	version, err := r.ActiveGenome(ctx, domain.TrackPolicyPack)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, "", err
	}
	policy, err := decodePolicy(version)
	if err != nil {
		return nil, "", err
	}
	th := thresholds(policy.Thresholds)
	triggers, _, err := (&engine{}).proposerTriggers(ctx, r, c.AsOf, th)
	if err != nil {
		return nil, "", err
	}
	for _, trigger := range triggers {
		var named []domain.ID
		for _, id := range trigger.Cluster.DossierIDs {
			if c.evidence[id] {
				named = append(named, id)
			}
		}
		if len(named) >= th.minDossiers {
			return &ProposalDraft{
				Track: domain.TrackPolicyPack, Layer: domain.LayerPolicy, LadderRung: domain.LadderProbe,
				Title: "Calibrate policy thresholds from ledger telemetry", Diff: c.diff, NamedFailures: named,
			}, "", nil
		}
	}
	return nil, "no matching recurrence available under the proposal gates", nil
}

func (c *Calibration) calibrateAudit(asks []domain.Ask, findings []domain.AuditFinding, w domain.TimeRange) {
	answerTimes := make(map[domain.AskKind][]float64)
	for _, a := range asks {
		if a.State == domain.AskAnswered && a.ClosedAt != nil && metrics.InWindow(*a.ClosedAt, w) &&
			!a.OpenedAt.IsZero() && !a.ClosedAt.Before(a.OpenedAt) {
			answerTimes[a.Kind] = append(answerTimes[a.Kind], a.ClosedAt.Sub(a.OpenedAt).Hours())
		}
	}
	for _, kind := range []domain.AskKind{domain.AskAuthorization, domain.AskIrreversibleRisk, domain.AskProductTradeoff, domain.AskFieldAcceptance} {
		c.parameter("ask_deadline["+string(kind)+"]", "hours", calibrationHuman, answerTimes[kind])
	}
	type findingPair struct {
		dossier  domain.ID
		category domain.AuditCategory
	}
	groups := make(map[findingPair][]time.Time)
	var decisions, gaps []float64
	for _, f := range findings {
		if f.CreatedAt.IsZero() || !f.CreatedAt.Before(w.To) {
			continue
		}
		key := findingPair{f.DossierID, f.Category}
		groups[key] = append(groups[key], f.CreatedAt)
		if f.DecidedAt != nil && metrics.InWindow(*f.DecidedAt, w) && !f.DecidedAt.Before(f.CreatedAt) &&
			(f.State == domain.FindingActed || f.State == domain.FindingDismissed) {
			decisions = append(decisions, f.DecidedAt.Sub(f.CreatedAt).Hours())
		}
	}
	for _, times := range groups {
		slices.SortFunc(times, time.Time.Compare)
		for i := 1; i < len(times); i++ {
			if metrics.InWindow(times[i], w) {
				gaps = append(gaps, times[i].Sub(times[i-1]).Hours())
			}
		}
	}
	c.parameter("finding_ttl", "hours", calibrationHuman, decisions)
	c.parameter("finding_cooldown", "hours", calibrationHuman, gaps)
}
