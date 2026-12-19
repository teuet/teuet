package evolution

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

func (e *engine) StartExperiment(ctx context.Context, tx store.Tx, actor domain.Principal, req StartExperimentRequest, now time.Time) (domain.Experiment, error) {
	p, err := tx.Proposal(ctx, req.ProposalID)
	if err != nil {
		return domain.Experiment{}, err
	}
	active, err := tx.Experiments(ctx, true)
	if err != nil {
		return domain.Experiment{}, err
	}
	for _, x := range active {
		if x.ProposalID == p.ID {
			return x, nil
		}
		if x.Layer == p.Layer || x.Layer == domain.LayerAudit || p.Layer == domain.LayerAudit {
			return domain.Experiment{}, ErrExperimentConflict
		}
	}
	if p.State != domain.ProposalShadowing || !now.Before(p.ExpiresAt) ||
		p.ReplayReport == nil || !p.ReplayReport.Passed || p.ShadowReport == nil || !p.ShadowReport.Passed {
		return domain.Experiment{}, ErrEvidenceGateUnmet
	}
	if (req.DefectMarginPP != 0 && req.DefectMarginPP != DefaultDefectMarginPP) ||
		(req.CorrectionMarginRel != 0 && req.CorrectionMarginRel != DefaultCorrectionMarginRel) ||
		(req.Alpha != 0 && req.Alpha != DefaultAlpha) {
		return domain.Experiment{}, fmt.Errorf("canary guardrail parameters are fixed")
	}
	share := cmp.Or(req.CanaryShare, DefaultCanaryShare)
	window := req.ObservationWindow
	if !(share > 0 && share <= 0.5) || window < 0 || !(req.MinMeaningfulEffect > 0 && req.MinMeaningfulEffect <= 1) ||
		!(req.StopLossLine > 0 && req.StopLossLine <= 1) {
		return domain.Experiment{}, fmt.Errorf("canary requires valid share, window, minimum effect and stop-loss")
	}
	control, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
	if err != nil {
		return domain.Experiment{}, err
	}
	if control.Version != p.BaseGenomeVer {
		return domain.Experiment{}, store.ErrConflict
	}
	if window == 0 {
		payload, err := decodePolicy(control)
		if err != nil {
			return domain.Experiment{}, err
		}
		window = thresholds(payload.Thresholds).obsWindow
	}
	if window <= 0 {
		return domain.Experiment{}, fmt.Errorf("canary requires a positive observation window")
	}
	x := domain.Experiment{
		ID: e.ids.NewID(), ProposalID: p.ID, Layer: p.Layer, State: domain.ExperimentActive,
		ControlInstructionDigest: strings.TrimSpace(req.ControlInstructionDigest), TreatmentInstructionDigest: strings.TrimSpace(req.TreatmentInstructionDigest),
		ControlVer: control.Label, TreatmentVer: "proposal:" + string(p.ID),
		FrozenMetricDefVer: metrics.DefinitionVersion, FrozenOpposingVer: control.Label,
		CanaryShare: share, MinMeaningfulEffect: req.MinMeaningfulEffect, ObservationWindow: window,
		StopLossLine: req.StopLossLine, DefectMarginPP: DefaultDefectMarginPP, CorrectionMarginRel: DefaultCorrectionMarginRel,
		Alpha: DefaultAlpha, StartedAt: now, WindowEndsAt: now.Add(window),
	}
	if x.ControlInstructionDigest == "" || x.TreatmentInstructionDigest == "" {
		pools, err := tx.Pools(ctx, nil)
		if err != nil {
			return domain.Experiment{}, err
		}
		var digest string
		for _, pool := range pools {
			if pool.InstructionSurfaceDigest == "" {
				continue
			}
			if digest != "" && digest != pool.InstructionSurfaceDigest {
				digest = ""
				break
			}
			digest = pool.InstructionSurfaceDigest
		}
		x.ControlInstructionDigest = cmp.Or(x.ControlInstructionDigest, digest)
		x.TreatmentInstructionDigest = cmp.Or(x.TreatmentInstructionDigest, digest)
	}
	ev := e.newEvent(domain.EventExperimentStarted, domain.EntityExperiment, x.ID, nil, actor, now, domain.EventDetail{RelatedIDs: []domain.ID{p.ID}})
	if err := tx.InsertExperiment(ctx, x, ev); err != nil {
		return domain.Experiment{}, err
	}
	if err := e.cancelShadowRuns(ctx, tx, p.ID, "canary_started", actor, now); err != nil {
		return domain.Experiment{}, err
	}
	_, err = e.updateProposal(ctx, tx, p, domain.ProposalCanary, "canary_started", actor, now)
	return x, err
}

func (e *engine) AssignDossier(ctx context.Context, tx store.Tx, d domain.Dossier, now time.Time) (string, *domain.ExperimentAssignment, error) {
	active, err := tx.Experiments(ctx, true)
	if err != nil {
		return "", nil, err
	}
	// The dossier has one policy pin. A routing-layer experiment consumes
	// that same pin, so only one such experiment can enroll a dossier.
	for _, x := range active {
		if !now.Before(x.WindowEndsAt) {
			continue
		}
		tier := "unspecified"
		if d.ComplexityTier != nil {
			tier = string(*d.ComplexityTier)
		}
		a := domain.ExperimentAssignment{
			ExperimentID: x.ID, DossierID: d.ID, ClusterKey: "KR:" + string(d.KRID),
			Stratum:    tier + "/" + strings.ToLower(strings.TrimSpace(d.TaskType)),
			AssignedAt: now, Arm: domain.ArmControl, AssignedPolicyVer: x.ControlVer,
		}
		sum := sha256.Sum256([]byte(string(x.ID) + "|" + a.ClusterKey + "|" + a.Stratum))
		draw := float64(binary.BigEndian.Uint64(sum[:8])>>11) / (1 << 53)
		if draw < x.CanaryShare {
			a.Arm, a.AssignedPolicyVer = domain.ArmTreatment, x.TreatmentVer
		}
		return a.AssignedPolicyVer, &a, nil
	}
	v, err := tx.ActiveGenome(ctx, domain.TrackPolicyPack)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil, nil
	}
	return v.Label, nil, err
}

func (e *engine) cancelExperiment(ctx context.Context, tx store.Tx, proposalID domain.ID, reason string, actor domain.Principal, now time.Time) error {
	active, err := tx.Experiments(ctx, true)
	if err != nil {
		return err
	}
	for _, x := range active {
		if x.ProposalID == proposalID {
			return e.stopExperiment(ctx, tx, x, domain.ExperimentCancelled, reason, actor, now)
		}
	}
	return nil
}

func (e *engine) stopExperiment(ctx context.Context, tx store.Tx, x domain.Experiment, state domain.ExperimentState, reason string, actor domain.Principal, now time.Time) error {
	x.State, x.StopReason, x.EndedAt = state, reason, &now
	ev := e.newEvent(domain.EventExperimentStopped, domain.EntityExperiment, x.ID, nil, actor, now,
		domain.EventDetail{RelatedIDs: []domain.ID{x.ProposalID}, ReasonCode: reason})
	return tx.UpdateExperiment(ctx, domain.ExperimentActive, x, ev)
}

func (e *engine) EvaluateExperiments(ctx context.Context, tx store.Tx, now time.Time) ([]domain.CanaryReport, error) {
	active, err := tx.Experiments(ctx, true)
	if err != nil {
		return nil, err
	}
	var reports []domain.CanaryReport
	for _, x := range active {
		p, err := tx.Proposal(ctx, x.ProposalID)
		if err != nil {
			return nil, err
		}
		if !now.Before(p.ExpiresAt) {
			if err := e.stopExperiment(ctx, tx, x, domain.ExperimentCancelled, "proposal_expired", l0Actor, now); err != nil {
				return nil, err
			}
			continue
		}
		simpler := proposalSimpler(p)
		r, err := evaluateCanary(ctx, tx, x, simpler, now)
		if err != nil {
			return nil, err
		}
		cutoff, weight := canaryLook(x, now)
		if weight > 0 && !r.StopLossTripped {
			look := r
			if !cutoff.Equal(now) {
				look, err = evaluateCanary(ctx, tx, x, simpler, cutoff)
				if err != nil {
					return nil, err
				}
			}
			r.DefectTest, r.CorrectionTest = look.DefectTest, look.CorrectionTest
			for _, test := range []*domain.SequentialTestResult{&r.DefectTest, &r.CorrectionTest} {
				test.EValue *= weight
				test.NonInferior = !test.Insufficient && test.EValue >= test.Threshold
			}
			r.Passed = !r.InsufficientSample && r.DefectTest.NonInferior && r.CorrectionTest.NonInferior && look.CostLowerOrSimpler && r.Treatment.ActivatedCount > 0
		} else {
			r.DefectTest.EValue, r.CorrectionTest.EValue = 0, 0
			r.DefectTest.NonInferior, r.CorrectionTest.NonInferior = false, false
		}
		state, next := domain.ExperimentActive, domain.ProposalCanary
		switch {
		case r.StopLossTripped:
			state, next, r.Summary = domain.ExperimentStopped, domain.ProposalRejected, "stop_loss"
		case r.Passed:
			state, next, r.Summary = domain.ExperimentPassed, domain.ProposalAwaitingApproval, "canary_passed"
		case !now.Before(x.WindowEndsAt) && !r.InsufficientSample && r.Treatment.ActivatedCount == 0:
			// Enough confirmed samples to compare, but the candidate was never in force on any
			// of them: the result is uninformative, not a measured tie, so it cannot promote.
			state, next, r.Summary = domain.ExperimentFailed, domain.ProposalRejected, "uninformative"
		case !now.Before(x.WindowEndsAt):
			state, next, r.Summary = domain.ExperimentFailed, domain.ProposalRejected, "insufficient_evidence"
		default:
			r.Summary = "canary_collecting_evidence"
		}
		reports = append(reports, r)
		if state != domain.ExperimentActive {
			if err := e.stopExperiment(ctx, tx, x, state, r.Summary, l0Actor, now); err != nil {
				return nil, err
			}
		} else if p.CanaryReport != nil {
			// Avoid an audit write on a sweep with identical evidence.
			prior := *p.CanaryReport
			r.EvaluatedAt = prior.EvaluatedAt
			if sameCanaryEvidence(r, prior) {
				continue
			}
			r.EvaluatedAt = now
		}
		p.CanaryReport = &r
		if _, err := e.updateProposal(ctx, tx, p, next, r.Summary, l0Actor, now); err != nil {
			return nil, err
		}
	}
	return reports, nil
}

func sameCanaryEvidence(a, b domain.CanaryReport) bool {
	for _, pair := range [][2]domain.ArmITTStats{{a.Control, b.Control}, {a.Treatment, b.Treatment}} {
		x, y := pair[0], pair[1]
		if x.EnrolledCount != y.EnrolledCount || x.ActivatedCount != y.ActivatedCount || x.ConfirmedWithinWindow != y.ConfirmedWithinWindow ||
			x.EscapedDefects != y.EscapedDefects || x.ActiveCorrections != y.ActiveCorrections ||
			x.PinDeviationCount != y.PinDeviationCount || x.InstructionDeviationCount != y.InstructionDeviationCount ||
			x.InstructionUnavailableCount != y.InstructionUnavailableCount ||
			(x.MeanCostUSD.Value == nil) != (y.MeanCostUSD.Value == nil) ||
			(x.MeanCostUSD.Value != nil && *x.MeanCostUSD.Value != *y.MeanCostUSD.Value) {
			return false
		}
	}
	return a.DefectTest == b.DefectTest && a.CorrectionTest == b.CorrectionTest && a.CostLowerOrSimpler == b.CostLowerOrSimpler &&
		a.InsufficientSample == b.InsufficientSample
}

type armOutcomes struct {
	domain.ArmITTStats
	totalCost            float64
	unknownCost          bool
	clusterConfirmations map[string]int
}

type canaryArms map[domain.ExperimentArm]*armOutcomes

func newCanaryArms() canaryArms {
	arms := canaryArms{}
	for _, arm := range []domain.ExperimentArm{domain.ArmControl, domain.ArmTreatment} {
		arms[arm] = &armOutcomes{ArmITTStats: domain.ArmITTStats{Arm: arm}, clusterConfirmations: make(map[string]int)}
	}
	return arms
}

func (a *armOutcomes) add(other *armOutcomes) {
	a.EnrolledCount += other.EnrolledCount
	a.ActivatedCount += other.ActivatedCount
	a.ConfirmedWithinWindow += other.ConfirmedWithinWindow
	a.EscapedDefects += other.EscapedDefects
	a.ActiveCorrections += other.ActiveCorrections
	a.PinDeviationCount += other.PinDeviationCount
	a.InstructionDeviationCount += other.InstructionDeviationCount
	a.InstructionUnavailableCount += other.InstructionUnavailableCount
	a.NamedDossiers = append(a.NamedDossiers, other.NamedDossiers...)
	a.totalCost += other.totalCost
	a.unknownCost = a.unknownCost || other.unknownCost
}

func proposalSimpler(p domain.Proposal) bool {
	return p.DeletesRuleID != nil ||
		len(p.Diff.RemoveGlobalRuleIDs) > len(p.Diff.AddGlobalRules) ||
		len(p.Diff.RemoveAntiPatternIDs) > len(p.Diff.AddAntiPatterns) ||
		len(p.Diff.RemoveVerifierIDs) > len(p.Diff.AddVerifierScripts)
}

func evaluateCanary(ctx context.Context, r store.Reader, x domain.Experiment, simpler bool, now time.Time) (domain.CanaryReport, error) {
	cutoff := now
	if cutoff.After(x.WindowEndsAt) {
		cutoff = x.WindowEndsAt
	}
	assignments, err := r.ExperimentAssignments(ctx, x.ID)
	if err != nil {
		return domain.CanaryReport{}, err
	}
	totals := newCanaryArms()
	slots := make(map[time.Duration]canaryArms)
	for _, a := range assignments {
		if a.AssignedAt.After(cutoff) {
			continue
		}
		// Enrollment precedes pool selection. It keeps every dossier in its
		// original block, including those that are never leased or fail over.
		slot := a.AssignedAt.Sub(x.StartedAt).Truncate(canaryInterval)
		if slots[slot] == nil {
			slots[slot] = newCanaryArms()
		}
		if err := measureDossier(ctx, r, a, slots[slot][a.Arm], x.InstructionDigest(a.Arm), cutoff); err != nil {
			return domain.CanaryReport{}, err
		}
	}
	report := compareCanary(x, newCanaryArms(), simpler, now)
	for i, slot := range slices.Sorted(maps.Keys(slots)) {
		arms := slots[slot]
		for arm, total := range totals {
			total.add(arms[arm])
		}
		within := compareCanary(x, arms, simpler, now)
		if i == 0 {
			report = within
			continue
		}
		// Every enrolled block must support promotion. A strong result in
		// one quota window cannot offset weak or missing evidence in another.
		strictestTest(&report.DefectTest, within.DefectTest)
		strictestTest(&report.CorrectionTest, within.CorrectionTest)
		report.InsufficientSample = report.InsufficientSample || within.InsufficientSample
		report.CostLowerOrSimpler = report.CostLowerOrSimpler && within.CostLowerOrSimpler
		report.StopLossTripped = report.StopLossTripped || within.StopLossTripped
	}
	report.Control = totals[domain.ArmControl].summarize(now)
	report.Treatment = totals[domain.ArmTreatment].summarize(now)
	return report, nil
}

func strictestTest(result *domain.SequentialTestResult, within domain.SequentialTestResult) {
	result.EValue = min(result.EValue, within.EValue)
	result.NonInferior = result.NonInferior && within.NonInferior
	result.Insufficient = result.Insufficient || within.Insufficient
}

func (a armOutcomes) summarize(now time.Time) domain.ArmITTStats {
	a.UnresolvedCount = a.EnrolledCount - a.ConfirmedWithinWindow
	a.ConfirmedRate = mean(float64(a.ConfirmedWithinWindow), a.EnrolledCount, "no_enrollment", now)
	a.DefectRate = mean(float64(a.EscapedDefects), a.ConfirmedWithinWindow, "no_confirmed_dossiers", now)
	a.CorrectionsPerConfirm = mean(float64(a.ActiveCorrections), a.ConfirmedWithinWindow, "no_confirmed_dossiers", now)
	a.MeanCostUSD = mean(a.totalCost, a.EnrolledCount, "no_enrollment", now)
	if a.unknownCost {
		a.MeanCostUSD = domain.Unavailable[float64]("run_cost_unavailable", now)
	}
	if a.EnrolledCount >= 10 {
		a.NamedDossiers = nil
	} else {
		slices.Sort(a.NamedDossiers)
	}
	return a.ArmITTStats
}

func compareCanary(x domain.Experiment, arms canaryArms, simpler bool, now time.Time) domain.CanaryReport {
	c, t := *arms[domain.ArmControl], *arms[domain.ArmTreatment]
	c.ArmITTStats, t.ArmITTStats = c.summarize(now), t.summarize(now)
	report := domain.CanaryReport{ExperimentID: x.ID, EvaluatedAt: now}
	report.InsufficientSample = min(c.ConfirmedWithinWindow, t.ConfirmedWithinWindow) < minCanarySamplePerArm ||
		min(len(c.clusterConfirmations), len(t.clusterConfirmations)) < 2 ||
		c.InstructionDeviationCount+t.InstructionDeviationCount+c.InstructionUnavailableCount+t.InstructionUnavailableCount > 0
	report.DefectTest = defectTest(x, &c, &t, report.InsufficientSample)
	report.CorrectionTest = correctionTest(x, &c, &t, report.InsufficientSample)
	if simpler {
		report.CostLowerOrSimpler = true
	} else if c.MeanCostUSD.Value != nil && t.MeanCostUSD.Value != nil {
		report.CostLowerOrSimpler = *t.MeanCostUSD.Value < *c.MeanCostUSD.Value
	}
	if min(c.EnrolledCount, t.EnrolledCount) >= minStopLossSample {
		report.StopLossTripped = *c.ConfirmedRate.Value-*t.ConfirmedRate.Value >= x.StopLossLine
	}
	if min(c.ConfirmedWithinWindow, t.ConfirmedWithinWindow) >= minStopLossSample {
		report.StopLossTripped = report.StopLossTripped || *t.DefectRate.Value-*c.DefectRate.Value >= x.StopLossLine ||
			*t.CorrectionsPerConfirm.Value-*c.CorrectionsPerConfirm.Value >= x.StopLossLine
	}

	return report
}

func measureDossier(ctx context.Context, r store.Reader, a domain.ExperimentAssignment, arm *armOutcomes, instructionPin string, cutoff time.Time) error {
	d, err := r.Dossier(ctx, a.DossierID)
	if err != nil {
		return err
	}
	arm.EnrolledCount++
	arm.NamedDossiers = append(arm.NamedDossiers, d.ID)
	arm.PinDeviationCount += a.PinDeviations
	confirmed := d.ConfirmedAt != nil && !d.ConfirmedAt.Before(a.AssignedAt) && !d.ConfirmedAt.After(cutoff)
	if confirmed {
		arm.ConfirmedWithinWindow++
		arm.clusterConfirmations[a.ClusterKey+"|"+a.Stratum]++
	}
	window := domain.TimeRange{From: a.AssignedAt, To: cutoff.Add(time.Nanosecond)}
	rows, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, Window: window})
	if err != nil {
		return err
	}
	verdicts, err := r.Verdicts(ctx, d.ID)
	if err != nil {
		return err
	}
	byID := make(map[domain.ID]domain.Verdict, len(verdicts))
	for _, v := range verdicts {
		byID[v.ID] = v
	}
	defect := false
	for _, ev := range rows {
		if !metrics.InWindow(ev.At, window) {
			continue
		}
		if _, ok := metrics.ClassifyCorrection(ev, domain.Steer{}, byID[ev.EntityID], cutoff); ok {
			arm.ActiveCorrections++
		}
		if confirmed && ev.Kind == domain.EventDefectReported && !ev.At.Before(*d.ConfirmedAt) {
			defect = true
		}
	}
	if defect {
		arm.EscapedDefects++
	}
	runs, err := r.Runs(ctx, &d.ID)
	if err != nil {
		return err
	}
	activated := false
	for _, run := range runs {
		if run.ShadowProposalID != nil || run.LeaseEpoch == 0 || run.StartedAt.Before(a.AssignedAt) || run.StartedAt.After(cutoff) {
			continue
		}
		// The candidate was in force on this dossier only if a real run executed under the
		// pin it was assigned. A run that deviated to another pin leaves it enrolled but
		// unactivated, so a comparison built on it is uninformative, not a measured tie.
		if run.Role != domain.RunMerge && run.Role != domain.RunVerifier && run.EndedAt != nil && !run.EndedAt.After(cutoff) {
			deviation := InstructionPinDeviation(instructionPin, run.InstructionSurfaceDigest, cutoff)
			switch {
			case deviation.Value == nil:
				arm.InstructionUnavailableCount++
			case *deviation.Value:
				arm.InstructionDeviationCount++
				arm.PinDeviationCount++
			case run.PolicyPackVer == a.AssignedPolicyVer:
				activated = true
			}
		}
		switch {
		case run.EndedAt != nil && !run.EndedAt.After(cutoff) && run.Cost != nil:
			arm.totalCost += *run.Cost
		case run.ReservedCost > 0:
			arm.totalCost += run.ReservedCost
		default:
			arm.unknownCost = true
		}
	}
	if activated {
		arm.ActivatedCount++
	}
	return nil
}

func defectTest(x domain.Experiment, c, t *armOutcomes, insufficient bool) domain.SequentialTestResult {
	r := sequentialResult("post_confirmation_defect_rate", x.DefectMarginPP, x.Alpha, insufficient)
	if !insufficient {
		// An assignment cluster may have perfectly correlated outcomes.
		// Hoeffding's variance bound weights each cluster by its exposure.
		gap := x.DefectMarginPP + *c.DefectRate.Value - *t.DefectRate.Value
		variance := 0.25 * (squaredClusterWeights(c) + squaredClusterWeights(t))
		r.EValue = mixture(gap, variance, max(x.MinMeaningfulEffect, x.DefectMarginPP))
		r.NonInferior = r.EValue >= r.Threshold
	}
	return r
}

func correctionTest(x domain.Experiment, c, t *armOutcomes, insufficient bool) domain.SequentialTestResult {
	r := sequentialResult("active_corrections_per_confirmed", x.CorrectionMarginRel, x.Alpha, insufficient)
	if !insufficient {
		// A conditional Poisson rate-ratio likelihood uses confirmed dossiers
		// as exposure and includes corrections from all enrolled dossiers.
		cn, tn := float64(c.ConfirmedWithinWindow), float64(t.ConfirmedWithinWindow)
		null := (1 + x.CorrectionMarginRel) * tn / (cn + (1+x.CorrectionMarginRel)*tn)
		control := float64(c.ActiveCorrections)
		treatment := float64(t.ActiveCorrections)
		for _, factor := range []float64{0.05, 0.25, 0.5, 0.75, 0.95} {
			alt := factor * null
			r.EValue += math.Exp(min(700, treatment*math.Log(alt/null)+control*math.Log((1-alt)/(1-null)))) / 5
		}
		r.NonInferior = r.EValue >= r.Threshold
	}
	return r
}

const canaryInterval = 24 * time.Hour

// Each fixed look spends at most alpha/[k(k+1)]. A union bound protects
// against stopping on any passing look without assuming independent looks.
func canaryLook(x domain.Experiment, now time.Time) (time.Time, float64) {
	elapsed := now.Sub(x.StartedAt)
	if !now.Before(x.WindowEndsAt) {
		k := math.Ceil(float64(x.ObservationWindow) / float64(canaryInterval))
		return x.WindowEndsAt, 1 / k
	}
	k := elapsed / canaryInterval
	if k <= 0 {
		return time.Time{}, 0
	}
	return x.StartedAt.Add(k * canaryInterval), 1 / (float64(k) * float64(k+1))
}

func squaredClusterWeights(a *armOutcomes) float64 {
	var sum int
	for _, n := range a.clusterConfirmations {
		sum += n * n
	}
	n := float64(a.ConfirmedWithinWindow)
	return float64(sum) / (n * n)
}

func sequentialResult(metric string, margin, alpha float64, insufficient bool) domain.SequentialTestResult {
	return domain.SequentialTestResult{Metric: metric, Margin: margin, Alpha: alpha, Threshold: 1 / alpha, Insufficient: insufficient}
}

func mixture(gap, variance, effect float64) float64 {
	var result float64
	for _, alternative := range []float64{effect, 0.1, 0.25, 0.5, 0.9} {
		result += math.Exp(min(700, (alternative*gap-alternative*alternative/2)/variance)) / 5
	}
	return result
}
