package genome

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

const (
	defaultArmPriorWeight    = 0.5
	minArmWeight             = 0.05
	maxArmWeight             = 1.0
	defaultCrossVendorWeight = 1.0
	defaultSameVendorWeight  = 0.5
	minReviewerWeight        = 0.25
	maxReviewerWeight        = 1.5
)

func (m *manager) ScoreArms(ctx context.Context, r store.Reader, req ScoreRequest) ([]ScoredArm, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Candidates) == 0 {
		return []ScoredArm{}, nil
	}

	var payload domain.RouterStatePayload
	active, err := r.ActiveGenome(ctx, domain.TrackRouterState)
	if err == nil {
		payload, err = decodeRouterPayload(active)
		if err != nil {
			return nil, err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("read active router_state: %w", err)
	} else {
		payload = defaultRouterStatePayload()
	}
	routerVer := active.Label

	ordered := slices.Clone(req.Candidates)
	slices.SortFunc(ordered, compareCandidates)

	bucket := contextBucket(req.Dossier, req.Role)
	armIndex, bucketRuns, hasExplicitWeights := indexBucketArms(payload.Arms, bucket)

	enabled, err := LearnedRoutingEnabled(ctx, r)
	if err != nil {
		return nil, err
	}
	if !enabled || bucketRuns < payload.MinRunsForAutoRouting {
		weights := payload.ReviewerWeights
		if !enabled {
			weights = nil
		}
		scored := make([]ScoredArm, len(ordered))
		for i, cand := range ordered {
			scored[i] = ScoredArm{
				Candidate:  cand,
				Score:      crossVendorMultiplier(weights, req.Role, req.WorkerRuntime, cand.Runtime),
				StaticUsed: true,
				RouterVer:  routerVer,
			}
		}
		return scored, nil
	}

	rng := newDeterministicRNG(req.RunID)
	halfLife := halfLifeDuration(payload.HalfLifeDays)
	now := domain.UTC(req.Now)

	workerPool := domain.PoolSnapshot{Runtime: req.WorkerRuntime, Vendor: req.WorkerVendor}
	scored := make([]ScoredArm, len(ordered))
	if rng.Float64() < payload.ExplorationShare {
		exploreIdx := pickExploreIndex(rng, ordered, req.Role, workerPool)
		for i, cand := range ordered {
			mult := crossVendorMultiplier(payload.ReviewerWeights, req.Role, req.WorkerRuntime, cand.Runtime)
			if i == exploreIdx {
				scored[i] = ScoredArm{
					Candidate: cand,
					Score:     1.0 * mult,
					Explored:  true,
					RouterVer: routerVer,
				}
				continue
			}
			a, b := decayedBeta(armIndex[armKey{cand.Runtime, cand.Model, cand.Effort}], now, halfLife)
			mean := a / (a + b)
			scored[i] = ScoredArm{
				Candidate: cand,
				Score:     0.5 * mean * mult,
				Explored:  false,
				RouterVer: routerVer,
			}
		}
	} else {
		for i, cand := range ordered {
			arm, found := armIndex[armKey{cand.Runtime, cand.Model, cand.Effort}]
			a, b := decayedBeta(arm, now, halfLife)
			sample := sampleBeta(rng, a, b)
			weight := 1.0
			if found && arm.Weight > 0 {
				weight = arm.Weight
			} else if hasExplicitWeights {
				weight = defaultArmPriorWeight
			}
			mult := crossVendorMultiplier(payload.ReviewerWeights, req.Role, req.WorkerRuntime, cand.Runtime)
			scored[i] = ScoredArm{
				Candidate: cand,
				Score:     sample * weight * mult,
				RouterVer: routerVer,
			}
		}
	}

	return scored, nil
}

func (m *manager) UpdateRouterState(ctx context.Context, tx store.Tx, in RouterUpdateInput) (domain.GenomeVersion, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.GenomeVersion{}, false, err
	}
	if m.ids == nil {
		return domain.GenomeVersion{}, false, errors.New("genome ID generator is not configured")
	}
	active, err := tx.ActiveGenome(ctx, domain.TrackRouterState)
	if err != nil {
		return domain.GenomeVersion{}, false, fmt.Errorf("read active router_state: %w", err)
	}
	at := domain.UTC(in.Now)
	enabled, err := LearnedRoutingEnabled(ctx, tx)
	if err != nil {
		return domain.GenomeVersion{}, false, err
	}
	until, err := coldStartEnd(ctx, tx)
	if err != nil {
		return domain.GenomeVersion{}, false, err
	}

	o := routerObservation{Bucket: contextBucket(in.Dossier, in.Run.Role), Runtime: in.Run.Runtime, Effort: in.Run.Effort}
	if in.Run.Model != nil {
		o.Model = *in.Run.Model
	}
	if in.FirstPassOK {
		o.Reward = clampFloat(1-max(0.0, in.NormalizedCost), 0, 1)
	}
	if (in.Run.Role == domain.RunReviewer || in.Run.Role == domain.RunAuditor) && in.Dossier.ID != "" {
		authorPool, err := AuthorPool(ctx, tx, in.Dossier, in.Run.Role)
		if err != nil {
			return domain.GenomeVersion{}, false, err
		}
		o.WorkerRuntime = authorPool.Runtime
		o.WorkerVendor = authorPool.Vendor
		reviewerPool, err := resolvePool(ctx, tx, in.Run.PoolID, in.Run.Runtime)
		if err != nil {
			return domain.GenomeVersion{}, false, err
		}
		o.Vendor = reviewerPool.Vendor
	}
	var dossierID *domain.ID
	if in.Dossier.ID != "" {
		dossierID = &in.Dossier.ID
	}
	event := domain.AuditRow{
		Kind: domain.EventRouterUpdated, DossierID: dossierID,
		Detail: domain.EventDetail{RelatedIDs: nonEmptyIDs(in.Run.ID)},
	}
	if !enabled || at.Before(until) {
		raw, err := json.Marshal(o)
		if err != nil {
			return domain.GenomeVersion{}, false, err
		}
		event.EventID, event.EntityKind, event.EntityID = m.ids.NewID(), domain.EntityGenome, domain.ID(active.Label)
		event.Actor, event.At, event.Detail.ReasonCode = kernelPrincipal, at, coldStartObservation
		event.Detail.Changes = []domain.FieldChange{{Field: "observation", Before: json.RawMessage("null"), After: raw}}
		return active, false, tx.AppendEvent(ctx, event)
	}

	versions, err := tx.GenomeVersions(ctx, domain.TrackRouterState)
	if err != nil {
		return domain.GenomeVersion{}, false, err
	}
	payload, last, samples, err := routerLearning(ctx, tx, active, versions)
	if err != nil {
		return domain.GenomeVersion{}, false, err
	}
	oldWeight, newWeight, overflows := o.apply(&payload, last, at)
	diff := map[string]any{
		"bucket": o.Bucket, "runtime": o.Runtime, "model": o.Model,
		"reward": o.Reward, "old_weight": oldWeight, "new_weight": newWeight,
	}
	if samples > 0 {
		diff["shadow_observations"] = samples
	}
	event.Detail.ReasonCode = "online_bandit"
	// The step cap is never weakened: excess beyond it is clamped here and only made
	// visible on the event, so a recurring pattern can later be evaluated as evidence
	// for a routing-layer proposal (SPEC §6.7).
	if len(overflows) > 0 {
		raw, err := json.Marshal(overflows)
		if err != nil {
			return domain.GenomeVersion{}, false, err
		}
		event.Detail.Changes = []domain.FieldChange{{Field: RouterOverflowField, Before: json.RawMessage("null"), After: raw}}
	}
	gv, err := m.publishRouter(ctx, tx, active, versions, payload, diff, event, at)
	return gv, gv.Active, err
}

// RouterOverflowField names the router.updated event FieldChange carrying step-cap overflow
// evidence (SPEC §6.7). It is attached only when a requested weight was clamped.
const RouterOverflowField = "router_overflow"

// RouterOverflowEvidence records one step-cap-clamped weight update: the bandit asked for
// Requested but the fast track applied Applied. PatternKey identifies the affected arm
// ("arm:<bucket>|<runtime>|<model>") or reviewer pair ("reviewer:<worker>|<reviewer>") so
// recurring overflow on the same target can be clustered into proposal evidence (SPEC §6.2, §6.7).
type RouterOverflowEvidence struct {
	PatternKey string  `json:"pattern_key"`
	Requested  float64 `json:"requested_weight"`
	Applied    float64 `json:"applied_weight"`
}

// DecodeRouterOverflows extracts step-cap overflow evidence from a router.updated audit event,
// if any was attached (SPEC §6.7).
func DecodeRouterOverflows(ev domain.AuditRow) ([]RouterOverflowEvidence, bool) {
	if ev.Kind != domain.EventRouterUpdated {
		return nil, false
	}
	for _, ch := range ev.Detail.Changes {
		if ch.Field != RouterOverflowField {
			continue
		}
		var out []RouterOverflowEvidence
		if err := json.Unmarshal(ch.After, &out); err != nil || len(out) == 0 {
			return nil, false
		}
		return out, true
	}
	return nil, false
}

const coldStartObservation = "cold_start_observation"

type routerObservation struct {
	Bucket        string  `json:"bucket"`
	Runtime       string  `json:"runtime"`
	Vendor        string  `json:"vendor,omitempty"`
	Model         string  `json:"model"`
	Effort        string  `json:"effort,omitempty"`
	Reward        float64 `json:"reward"`
	WorkerRuntime string  `json:"worker_runtime,omitempty"`
	WorkerVendor  string  `json:"worker_vendor,omitempty"`
}

func (o routerObservation) apply(payload *domain.RouterStatePayload, last, at time.Time) (oldWeight, newWeight float64, overflows []RouterOverflowEvidence) {
	stepCap := payload.StepCapPerHour
	idx := -1
	for i := range payload.Arms {
		a := payload.Arms[i]
		if a.Runtime == o.Runtime && a.Model == o.Model && a.Effort == o.Effort && a.Bucket == o.Bucket {
			idx = i
			break
		}
	}

	// The router_overflow evidence pattern key stays the SPEC §6.7 arm:<bucket>|<runtime>|<model>
	// form (an external/documented wire shape), even though the arm match above also keys on
	// Effort: the effort step is encoded in the arm itself, not the clamp evidence's own name.
	armKey := fmt.Sprintf("arm:%s|%s|%s", o.Bucket, o.Runtime, o.Model)
	if idx < 0 {
		arm := domain.RouterArmState{
			Runtime:       o.Runtime,
			Model:         o.Model,
			Effort:        o.Effort,
			Bucket:        o.Bucket,
			Alpha:         1.0 + o.Reward,
			Beta:          1.0 + (1.0 - o.Reward),
			Runs:          1,
			LastUpdatedAt: at,
		}
		oldWeight = defaultArmPriorWeight
		target := arm.Alpha / (arm.Alpha + arm.Beta)
		var requested float64
		newWeight, requested = stepCapWeight(oldWeight, target, stepCap, 1.0, minArmWeight, maxArmWeight)
		arm.Weight = newWeight
		payload.Arms = append(payload.Arms, arm)
		overflows = appendOverflow(overflows, armKey, requested, newWeight)
	} else {
		arm := payload.Arms[idx]
		alphaEff, betaEff := decayedBeta(arm, at, halfLifeDuration(payload.HalfLifeDays))
		arm.Alpha = alphaEff + o.Reward
		arm.Beta = betaEff + (1.0 - o.Reward)
		arm.Runs++
		oldWeight = arm.Weight
		if oldWeight <= 0 {
			oldWeight = defaultArmPriorWeight
		}
		hours := clampFloat(at.Sub(arm.LastUpdatedAt).Hours(), 0.0, 1.0)
		target := arm.Alpha / (arm.Alpha + arm.Beta)
		var requested float64
		newWeight, requested = stepCapWeight(oldWeight, target, stepCap, hours, minArmWeight, maxArmWeight)
		arm.Weight = newWeight
		arm.LastUpdatedAt = at
		payload.Arms[idx] = arm
		overflows = appendOverflow(overflows, armKey, requested, newWeight)
	}

	if o.WorkerRuntime != "" {
		hours := clampFloat(at.Sub(last).Hours(), 0.0, 1.0)
		sameVendor := domain.SamePoolVendor(
			domain.PoolSnapshot{Runtime: o.WorkerRuntime, Vendor: o.WorkerVendor},
			domain.PoolSnapshot{Runtime: o.Runtime, Vendor: o.Vendor},
		)
		overflows = append(overflows, updateReviewerWeight(payload, o.WorkerRuntime, o.Runtime, sameVendor, o.Reward, stepCap, hours)...)
	}
	return oldWeight, newWeight, overflows
}

// appendOverflow records PatternKey's evidence when the step cap clamped the bandit's
// requested weight away from its target (SPEC §6.7).
func appendOverflow(overflows []RouterOverflowEvidence, patternKey string, requested, applied float64) []RouterOverflowEvidence {
	if math.Abs(requested-applied) <= 1e-9 {
		return overflows
	}
	return append(overflows, RouterOverflowEvidence{PatternKey: patternKey, Requested: requested, Applied: applied})
}

// routerLearning folds durable observations over the last legacy shadow version.
// Observations belong to their live baseline, so a rollback starts a fresh series.
func routerLearning(ctx context.Context, r store.Reader, active domain.GenomeVersion, versions []domain.GenomeVersion) (domain.RouterStatePayload, time.Time, int, error) {
	base := selectRouterUpdateBase(active, versions)
	payload, err := decodeRouterPayload(base)
	last := base.CreatedAt
	samples := int(base.Version - active.Version)
	if err != nil {
		return payload, last, samples, err
	}
	events, err := r.Audit(ctx, store.AuditFilter{
		Window: domain.TimeRange{From: active.CreatedAt},
		Kinds:  []domain.EventKind{domain.EventRouterUpdated},
	})
	if err != nil {
		return payload, last, samples, err
	}
	for _, event := range events {
		if event.EntityID != domain.ID(active.Label) || event.Detail.ReasonCode != coldStartObservation {
			continue
		}
		var observation routerObservation
		if len(event.Detail.Changes) != 1 {
			return payload, last, samples, fmt.Errorf("missing router observation in event %s", event.EventID)
		}
		if err := json.Unmarshal(event.Detail.Changes[0].After, &observation); err != nil {
			return payload, last, samples, fmt.Errorf("decode router observation %s: %w", event.EventID, err)
		}
		observation.apply(&payload, last, event.At)
		last = event.At
		samples++
	}
	return payload, last, samples, nil
}

func (m *manager) publishRouter(ctx context.Context, tx store.Tx, active domain.GenomeVersion, versions []domain.GenomeVersion, payload domain.RouterStatePayload, diff map[string]any, event domain.AuditRow, at time.Time) (domain.GenomeVersion, error) {
	sortRouterPayload(&payload)
	payloadJSON, err := marshalJSON(payload)
	if err != nil {
		return domain.GenomeVersion{}, err
	}
	diffJSON, err := marshalJSON(diff)
	if err != nil {
		return domain.GenomeVersion{}, err
	}
	layer := domain.LayerRouting
	return m.appendVersion(ctx, tx, versions, domain.GenomeVersion{
		Track: domain.TrackRouterState, ParentVer: &active.Version, CreatedBy: kernelPrincipal,
		Layer: &layer, Active: true, DiffJSON: diffJSON, PayloadJSON: payloadJSON, CreatedAt: at,
	}, event)
}

func (m *manager) publishColdStart(ctx context.Context, tx store.Tx, active domain.GenomeVersion, now time.Time) (bool, error) {
	until, err := coldStartEnd(ctx, tx)
	if err != nil || now.Before(until) {
		return false, err
	}
	versions, err := tx.GenomeVersions(ctx, domain.TrackRouterState)
	if err != nil {
		return false, err
	}
	payload, _, samples, err := routerLearning(ctx, tx, active, versions)
	if err != nil || samples == 0 {
		return false, err
	}
	_, err = m.publishRouter(ctx, tx, active, versions, payload, map[string]any{"shadow_observations": samples}, domain.AuditRow{
		Kind: domain.EventRouterUpdated, Detail: domain.EventDetail{ReasonCode: "cold_start_complete"},
	}, domain.UTC(now))
	return err == nil, err
}

func (m *manager) CheckRouterRegression(ctx context.Context, tx store.Tx, now time.Time) (*domain.GenomeVersion, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.ids == nil {
		return nil, errors.New("genome ID generator is not configured")
	}
	enabled, enabledSince, err := learnedRoutingSince(ctx, tx)
	if err != nil || !enabled {
		return nil, err
	}
	active, err := tx.ActiveGenome(ctx, domain.TrackRouterState)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read active router_state: %w", err)
	}
	if published, err := m.publishColdStart(ctx, tx, active, now); err != nil || published {
		return nil, err
	}
	if active.ParentVer == nil {
		return nil, nil
	}
	parent, err := tx.GenomeVersion(ctx, domain.TrackRouterState, *active.ParentVer)
	if err != nil {
		return nil, fmt.Errorf("read parent router_state v%d: %w", *active.ParentVer, err)
	}

	runs, err := tx.Runs(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	dossiers, err := tx.Dossiers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list dossiers: %w", err)
	}
	defectEvents, err := tx.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDefectReported}})
	if err != nil {
		return nil, fmt.Errorf("list defect events: %w", err)
	}

	at := domain.UTC(now)
	windowStart := at.Add(-RouterRollbackWindow)
	dossierByID := make(map[domain.ID]domain.Dossier, len(dossiers))
	failedRunIDs := make(map[domain.ID]bool)
	for _, d := range dossiers {
		dossierByID[d.ID] = d
		for _, a := range d.Attempts {
			if a.Verification.Result == domain.VerificationFail || (a.FailureClass != nil && a.CountsAgainstBudget) {
				for _, rid := range a.RunIDs {
					failedRunIDs[rid] = true
				}
			}
		}
	}
	defectiveDossiers := make(map[domain.ID]bool)
	for _, ev := range defectEvents {
		if ev.DossierID != nil && !ev.At.After(at) {
			defectiveDossiers[*ev.DossierID] = true
		}
	}

	var currentRuns, parentRuns, otherPriorRuns []domain.Run
	for _, r := range runs {
		if !isCompletedLiveRun(r) || r.EndedAt.After(at) {
			continue
		}
		switch r.RouterStateVer {
		case active.Label:
			if !r.EndedAt.Before(windowStart) && !r.QueuedAt.Before(enabledSince) {
				currentRuns = append(currentRuns, r)
			}
		case parent.Label:
			parentRuns = append(parentRuns, r)
		default:
			if r.RouterStateVer != "" {
				otherPriorRuns = append(otherPriorRuns, r)
			}
		}
	}
	if len(currentRuns) < RouterRollbackMinSamples {
		return nil, nil
	}

	baselineRuns := parentRuns
	if len(baselineRuns) < RouterRollbackMinSamples && len(otherPriorRuns) > 0 {
		baselineRuns = append(slices.Clone(parentRuns), otherPriorRuns...)
	}

	_, policy, _ := ReadPolicyPack(ctx, tx, "")
	mult := policy.Thresholds.RouterRollbackMultiplier
	if mult <= 0 {
		mult = RouterRollbackMultiplier
	}
	activeFailRate := runFailureRate(currentRuns, failedRunIDs)
	baseFailRate, hasBaseFail := baselineFailureRate(baselineRuns, failedRunIDs, parent.PayloadJSON)

	activeDefectRate, activeDossierCount := escapedDefectRate(currentRuns, defectiveDossiers)
	baseDefectRate, baseDossierCount := escapedDefectRate(baselineRuns, defectiveDossiers)

	var reasons []string
	if hasBaseFail && activeFailRate > mult*baseFailRate {
		reasons = append(reasons, fmt.Sprintf("first_pass_failure=%.3f>%.1fx*%.3f", activeFailRate, mult, baseFailRate))
	}
	if activeDossierCount > 0 && baseDossierCount > 0 && activeDefectRate > mult*baseDefectRate {
		reasons = append(reasons, fmt.Sprintf("escaped_defect=%.3f>%.1fx*%.3f", activeDefectRate, mult, baseDefectRate))
	}
	if len(reasons) == 0 {
		return nil, nil
	}

	versions, err := tx.GenomeVersions(ctx, domain.TrackRouterState)
	if err != nil {
		return nil, fmt.Errorf("list router_state versions: %w", err)
	}
	layer := domain.LayerRouting
	reasonSummary := strings.Join(reasons, "; ")
	diffJSON, err := marshalJSON(map[string]any{
		"from_ver":    active.Version,
		"rollback_to": parent.Version,
		"auto":        true,
		"reason":      reasonSummary,
	})
	if err != nil {
		return nil, fmt.Errorf("encode auto-rollback diff: %w", err)
	}
	restored, err := m.appendVersion(ctx, tx, versions, domain.GenomeVersion{
		Track:          domain.TrackRouterState,
		ParentVer:      &active.Version,
		CreatedBy:      kernelPrincipal,
		Layer:          &layer,
		Active:         true,
		RolledBackFrom: &active.Version,
		DiffJSON:       diffJSON,
		PayloadJSON:    parent.PayloadJSON,
		CreatedAt:      at,
	}, domain.AuditRow{Kind: domain.EventRouterRolledBack, Detail: domain.EventDetail{ReasonCode: "router_regression_auto_rollback"}})
	if err != nil {
		return nil, err
	}

	if err := m.openRollbackAlert(ctx, tx, active, restored, currentRuns, dossierByID, reasonSummary, at); err != nil {
		return nil, err
	}
	return &restored, nil
}

func (m *manager) openRollbackAlert(
	ctx context.Context,
	tx store.Tx,
	active, restored domain.GenomeVersion,
	currentRuns []domain.Run,
	dossierByID map[domain.ID]domain.Dossier,
	reason string,
	at time.Time,
) error {
	rootKey := "router_rollback:" + active.Label
	open := domain.AlertOpen
	alerts, err := tx.Alerts(ctx, &open)
	if err != nil {
		return fmt.Errorf("list open alerts: %w", err)
	}
	for _, a := range alerts {
		if a.Kind == domain.AlertFailover && a.RootCauseKey == rootKey {
			return nil
		}
	}

	var affectedIDs []domain.ID
	var owners []domain.ID
	for _, r := range currentRuns {
		if r.DossierID == nil {
			continue
		}
		if d, ok := dossierByID[*r.DossierID]; ok {
			affectedIDs = append(affectedIDs, d.ID)
			if d.Owner != "" {
				owners = append(owners, d.Owner)
			}
		}
	}
	orderedDossiers := domain.OrderedIDs(affectedIDs)
	orderedOwners := domain.OrderedIDs(owners)
	addressee := domain.ID("team")
	if len(orderedOwners) > 0 {
		addressee = orderedOwners[0]
	}

	alert := domain.Alert{
		ID:           m.ids.NewID(),
		Kind:         domain.AlertFailover,
		RootCauseKey: rootKey,
		Addressee:    addressee,
		Tier:         domain.InboxP1,
		Message:      fmt.Sprintf("router_state auto-rolled back from %s to %s (%s)", active.Label, restored.Label, reason),
		DossierIDs:   orderedDossiers,
		State:        domain.AlertOpen,
		OpenedAt:     at,
	}
	var firstDossier *domain.ID
	if len(orderedDossiers) > 0 {
		id := orderedDossiers[0]
		firstDossier = &id
	}
	ev := domain.AuditRow{
		EventID:    m.ids.NewID(),
		Kind:       domain.EventAlertOpened,
		EntityKind: domain.EntityAlert,
		EntityID:   alert.ID,
		DossierID:  firstDossier,
		Actor:      kernelPrincipal,
		At:         at,
		Detail: domain.EventDetail{
			RelatedIDs: slices.Clone(orderedDossiers),
			ReasonCode: rootKey,
		},
	}
	return tx.InsertAlert(ctx, alert, ev)
}

// armKey identifies one routing arm by (runtime, model, effort, bucket) (SPEC §4.3, evaluation
// requirement 3): bucket is carried by the caller's map, not this key, since every arm indexed
// together already shares one bucket.
type armKey struct {
	runtime string
	model   string
	effort  string
}

func indexBucketArms(arms []domain.RouterArmState, bucket string) (map[armKey]domain.RouterArmState, int, bool) {
	byKey := make(map[armKey]domain.RouterArmState)
	totalRuns := 0
	hasWeights := false
	for _, a := range arms {
		if a.Bucket != bucket {
			continue
		}
		byKey[armKey{a.Runtime, a.Model, a.Effort}] = a
		totalRuns += a.Runs
		if a.Weight > 0 {
			hasWeights = true
		}
	}
	return byKey, totalRuns, hasWeights
}

// ContextBucket exposes the routing bucket key for one dossier/role context so other packages
// (the scorecard, SPEC evaluation requirement 3) can group measurements the same way routing
// does, without duplicating this derivation.
func ContextBucket(d domain.Dossier, role domain.RunRole) string {
	return contextBucket(d, role)
}

func contextBucket(d domain.Dossier, role domain.RunRole) string {
	tier := "-"
	if d.ComplexityTier != nil && strings.TrimSpace(string(*d.ComplexityTier)) != "" {
		tier = strings.TrimSpace(string(*d.ComplexityTier))
	}
	task := strings.ToLower(strings.TrimSpace(d.TaskType))
	if task == "" {
		task = "-"
	}
	tags := normalizeTags(d.Tags)
	tagPart := "-"
	if len(tags) > 0 {
		tagPart = strings.Join(tags, ",")
	}
	return fmt.Sprintf("tier=%s|task=%s|tags=%s|role=%s", tier, task, tagPart, role)
}

func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		norm := strings.ToLower(strings.TrimSpace(t))
		if norm != "" {
			out = append(out, norm)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func newDeterministicRNG(runID domain.ID) *rand.Rand {
	sum := sha256.Sum256([]byte(runID))
	s1 := binary.BigEndian.Uint64(sum[0:8])
	s2 := binary.BigEndian.Uint64(sum[8:16])
	return rand.New(rand.NewPCG(s1, s2))
}

func halfLifeDuration(days float64) time.Duration {
	return time.Duration(days * float64(24*time.Hour))
}

func decayedBeta(arm domain.RouterArmState, now time.Time, halfLife time.Duration) (float64, float64) {
	if arm.Runs == 0 && arm.Alpha == 0 && arm.Beta == 0 {
		return 1.0, 1.0
	}
	decay := 1.0
	if !now.IsZero() && !arm.LastUpdatedAt.IsZero() && halfLife > 0 {
		if age := now.Sub(arm.LastUpdatedAt); age > 0 {
			decay = math.Pow(0.5, float64(age)/float64(halfLife))
		}
	}
	alphaEff := 1.0 + max(0.0, arm.Alpha-1.0)*decay
	betaEff := 1.0 + max(0.0, arm.Beta-1.0)*decay
	return alphaEff, betaEff
}

// sampleBeta draws from Beta(alpha, beta) using Marsaglia-Tsang Gamma draws (SPEC §4.3, K2).
func sampleBeta(rng *rand.Rand, alpha, beta float64) float64 {
	x := sampleGamma(rng, alpha)
	y := sampleGamma(rng, beta)
	if x+y == 0 {
		return 0.5
	}
	return x / (x + y)
}

// sampleGamma draws from Gamma(shape, 1) using the Marsaglia-Tsang method.
func sampleGamma(rng *rand.Rand, shape float64) float64 {
	if shape <= 0 {
		return 0
	}
	if shape < 1 {
		u := positiveFloat64(rng)
		return sampleGamma(rng, shape+1) * math.Pow(u, 1.0/shape)
	}
	d := shape - 1.0/3.0
	c := 1.0 / math.Sqrt(9.0*d)
	for {
		x := rng.NormFloat64()
		v := 1.0 + c*x
		if v <= 0 {
			continue
		}
		v = v * v * v
		u := positiveFloat64(rng)
		x2 := x * x
		if u < 1.0-0.0331*x2*x2 {
			return d * v
		}
		if math.Log(u) < 0.5*x2+d*(1.0-v+math.Log(v)) {
			return d * v
		}
	}
}

func positiveFloat64(rng *rand.Rand) float64 {
	for {
		if u := rng.Float64(); u > 0 {
			return u
		}
	}
}

// RequestedTier returns the static tier before eligibility and budget adjustments.
// Deterministic verifier and merge roles do not request a model tier.
// For a worker, flags[0] is rebase; for a reviewer, flags[0] is true when ledger facts
// outside the item row raise the review to high.
func RequestedTier(d domain.Dossier, role domain.RunRole, flags ...bool) domain.ModelTier {
	flag := len(flags) > 0 && flags[0]
	var base domain.ModelTier
	if role == domain.RunReviewer {
		base = domain.BaseTier(&d, role, false, flag)
	} else {
		base = domain.BaseTier(&d, role, flag)
	}
	if base == "" {
		return ""
	}
	return staticTiers[min(modelTierRank(base)+CapabilityFailuresOnIntent(d, role), len(staticTiers)-1)]
}

var staticTiers = [...]domain.ModelTier{domain.TierLow, domain.TierMid, domain.TierHigh, domain.TierStrong}

// CapabilityFailuresOnIntent counts attempts that can escalate a worker.
func CapabilityFailuresOnIntent(dossier domain.Dossier, role domain.RunRole) int {
	if role != domain.RunWorker {
		return 0
	}
	count := 0
	for _, a := range dossier.Attempts {
		if a.IntentRev != 0 && dossier.Intent.Rev != 0 && a.IntentRev != dossier.Intent.Rev {
			continue
		}
		if a.FailureClass != nil && *a.FailureClass == domain.FailureCapability {
			count++
		}
	}
	return count
}

func modelTierRank(t domain.ModelTier) int {
	if rank := slices.Index(staticTiers[:], t); rank >= 0 {
		return rank
	}
	return 1
}

// crossVendorMultiplier is the learned weight of a reviewer runtime for one worker runtime.
// Dispatch ranks another vendor first, so this only orders arms of equal standing.
func crossVendorMultiplier(weights []domain.ReviewerWeight, role domain.RunRole, workerRuntime, candRuntime string) float64 {
	if (role != domain.RunReviewer && role != domain.RunAuditor) || workerRuntime == "" {
		return 1.0
	}
	for _, rw := range weights {
		if rw.WorkerRuntime == workerRuntime && rw.ReviewerRuntime == candRuntime && rw.Weight > 0 {
			return rw.Weight
		}
	}
	return 1.0
}

// AuthorPool returns the pool of the delivery's author, or for an auditor of
// an item without a delivery, the latest eligible worker run (SPEC §4.3).
// The author of a delivery is the worker that wrote the commit, identified by
// the earliest artifact link with the delivery hash whose worker run ended
// (ties by link ID; a later run that links, repeats, or delivers the same
// commit does not become the author). It reads the pool by ID from the ledger
// (retired or not) and falls back to the run's runtime name only on
// store.ErrNotFound.
func AuthorPool(ctx context.Context, r store.Reader, d domain.Dossier, role domain.RunRole) (domain.PoolSnapshot, error) {
	if d.ID == "" {
		return domain.PoolSnapshot{}, nil
	}
	var author domain.Run
	var found bool
	if d.Delivery != nil && d.Delivery.ArtifactSHA256 != "" {
		links, err := r.ArtifactLinks(ctx, d.ID)
		if err != nil {
			return domain.PoolSnapshot{}, err
		}
		var bestLink domain.ArtifactLink
		for _, link := range links {
			if link.ArtifactSHA256 != d.Delivery.ArtifactSHA256 || link.RunID == nil {
				continue
			}
			run, err := r.Run(ctx, *link.RunID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return domain.PoolSnapshot{}, err
			}
			// A worker that stopped after its commit reports it with a failed run (SPEC §4.5), and a
			// reviewer links the commit of its own repair (SPEC §4.4).
			if run.Role != domain.RunWorker && run.Role != domain.RunReviewer || run.ShadowProposalID != nil || run.Runtime == "" ||
				run.Outcome == nil || *run.Outcome != domain.RunSucceeded && *run.Outcome != domain.RunFailed {
				continue
			}
			if !found || link.LinkedAt.Before(bestLink.LinkedAt) ||
				(link.LinkedAt.Equal(bestLink.LinkedAt) && link.ID < bestLink.ID) {
				author, bestLink, found = run, link, true
			}
		}
	} else if role == domain.RunAuditor {
		runs, err := r.Runs(ctx, &d.ID)
		if err != nil {
			return domain.PoolSnapshot{}, err
		}
		author, found = latestWorkerRun(runs, &d.Intent.Rev)
		if !found {
			author, found = latestWorkerRun(runs, nil)
		}
	}
	if !found {
		return domain.PoolSnapshot{}, nil
	}
	return resolvePool(ctx, r, author.PoolID, author.Runtime)
}

func latestWorkerRun(runs []domain.Run, intentRev *domain.Revision) (domain.Run, bool) {
	var best *domain.Run
	for i := range runs {
		r := &runs[i]
		if r.Role != domain.RunWorker || r.ShadowProposalID != nil || r.Runtime == "" ||
			(intentRev != nil && r.IntentRev != *intentRev) {
			continue
		}
		if r.Outcome != nil && *r.Outcome == domain.RunLeaseLost {
			continue
		}
		if best == nil || r.QueuedAt.After(best.QueuedAt) ||
			(r.QueuedAt.Equal(best.QueuedAt) && r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return domain.Run{}, false
	}
	return *best, true
}

func resolvePool(ctx context.Context, r store.Reader, poolID domain.ID, runtime string) (domain.PoolSnapshot, error) {
	if poolID != "" {
		pool, err := r.Pool(ctx, poolID)
		if err == nil {
			return pool, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return domain.PoolSnapshot{}, err
		}
	}
	return domain.PoolSnapshot{ID: poolID, Runtime: runtime}, nil
}

func pickExploreIndex(rng *rand.Rand, ordered []ArmCandidate, role domain.RunRole, workerPool domain.PoolSnapshot) int {
	if (role == domain.RunReviewer || role == domain.RunAuditor) && domain.PoolVendor(workerPool) != "" {
		var cross []int
		for i, c := range ordered {
			if !domain.SamePoolVendor(workerPool, domain.PoolSnapshot{Runtime: c.Runtime, Vendor: c.Vendor}) {
				cross = append(cross, i)
			}
		}
		if len(cross) > 0 {
			return cross[rng.IntN(len(cross))]
		}
	}
	return rng.IntN(len(ordered))
}

func compareCandidates(a, b ArmCandidate) int {
	if c := strings.Compare(a.Runtime, b.Runtime); c != 0 {
		return c
	}
	if c := strings.Compare(a.Model, b.Model); c != 0 {
		return c
	}
	if c := strings.Compare(string(a.Tier), string(b.Tier)); c != 0 {
		return c
	}
	if c := strings.Compare(string(a.PoolID), string(b.PoolID)); c != 0 {
		return c
	}
	return strings.Compare(string(a.NodeID), string(b.NodeID))
}

func selectRouterUpdateBase(active domain.GenomeVersion, versions []domain.GenomeVersion) domain.GenomeVersion {
	latest := active
	for _, v := range versions {
		if v.Version > latest.Version {
			latest = v
		}
	}
	if latest.Version > active.Version && !latest.Active && latest.RolledBackFrom == nil {
		return latest
	}
	return active
}

func decodeRouterPayload(v domain.GenomeVersion) (domain.RouterStatePayload, error) {
	var p domain.RouterStatePayload
	if err := json.Unmarshal([]byte(v.PayloadJSON), &p); err != nil {
		return domain.RouterStatePayload{}, fmt.Errorf("decode router_state %q: %w", v.Label, err)
	}
	p.ExplorationShare = clampFloat(p.ExplorationShare, MinExplorationShare, MaxExplorationShare)
	if p.HalfLifeDays <= 0 {
		p.HalfLifeDays = capabilityHalfLifeDays
	}
	if p.MinRunsForAutoRouting <= 0 {
		p.MinRunsForAutoRouting = MinRunsForAutoRouting
	}
	if p.StepCapPerHour <= 0 || p.StepCapPerHour > RouterStepCapPerHour {
		p.StepCapPerHour = RouterStepCapPerHour
	}
	return p, nil
}

// stepCapWeight clamps target to the step cap's per-hour bound, then to the absolute
// floor/ceiling. It also returns the pre-clamp target so the caller can detect and
// surface step-cap overflow without weakening the cap itself (SPEC §6.7).
func stepCapWeight(oldWeight, target, stepCap, hours, minW, maxW float64) (weight, requested float64) {
	if hours <= 0 {
		w := clampFloat(oldWeight, minW, maxW)
		return w, w
	}
	hi := oldWeight * math.Pow(1.0+stepCap, hours)
	lo := oldWeight * math.Pow(1.0-stepCap, hours)
	stepped := clampFloat(target, lo, hi)
	return clampFloat(stepped, minW, maxW), target
}

func updateReviewerWeight(p *domain.RouterStatePayload, workerRuntime, reviewerRuntime string, sameVendor bool, reward, stepCap, hours float64) []RouterOverflowEvidence {
	baseTarget := defaultCrossVendorWeight + 0.5*(reward-0.5)
	if sameVendor {
		baseTarget = defaultSameVendorWeight + 0.5*reward
	}
	pairKey := fmt.Sprintf("reviewer:%s|%s", workerRuntime, reviewerRuntime)
	for i := range p.ReviewerWeights {
		rw := &p.ReviewerWeights[i]
		if rw.WorkerRuntime == workerRuntime && rw.ReviewerRuntime == reviewerRuntime {
			weight, requested := stepCapWeight(rw.Weight, baseTarget, stepCap, hours, minReviewerWeight, maxReviewerWeight)
			rw.Weight = weight
			rw.Runs++
			return appendOverflow(nil, pairKey, requested, weight)
		}
	}
	initWeight := defaultCrossVendorWeight
	if sameVendor {
		initWeight = defaultSameVendorWeight
	}
	weight, requested := stepCapWeight(initWeight, baseTarget, stepCap, 1.0, minReviewerWeight, maxReviewerWeight)
	p.ReviewerWeights = append(p.ReviewerWeights, domain.ReviewerWeight{
		WorkerRuntime:   workerRuntime,
		ReviewerRuntime: reviewerRuntime,
		Weight:          weight,
		Runs:            1,
	})
	return appendOverflow(nil, pairKey, requested, weight)
}

func sortRouterPayload(p *domain.RouterStatePayload) {
	if p.Arms == nil {
		p.Arms = []domain.RouterArmState{}
	}
	if p.ReviewerWeights == nil {
		p.ReviewerWeights = []domain.ReviewerWeight{}
	}
	slices.SortFunc(p.Arms, func(a, b domain.RouterArmState) int {
		if c := cmp.Compare(a.Bucket, b.Bucket); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Runtime, b.Runtime); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Model, b.Model); c != 0 {
			return c
		}
		return cmp.Compare(a.Effort, b.Effort)
	})
	slices.SortFunc(p.ReviewerWeights, func(a, b domain.ReviewerWeight) int {
		if c := cmp.Compare(a.WorkerRuntime, b.WorkerRuntime); c != 0 {
			return c
		}
		return cmp.Compare(a.ReviewerRuntime, b.ReviewerRuntime)
	})
}

func isCompletedLiveRun(r domain.Run) bool {
	if r.ShadowProposalID != nil || r.EndedAt == nil || r.Outcome == nil {
		return false
	}
	return *r.Outcome == domain.RunSucceeded || *r.Outcome == domain.RunFailed
}

func runFailureRate(runs []domain.Run, failedRunIDs map[domain.ID]bool) float64 {
	if len(runs) == 0 {
		return 0
	}
	failed := 0
	for _, r := range runs {
		if (r.Outcome != nil && *r.Outcome == domain.RunFailed) || failedRunIDs[r.ID] {
			failed++
		}
	}
	return float64(failed) / float64(len(runs))
}

func baselineFailureRate(baselineRuns []domain.Run, failedRunIDs map[domain.ID]bool, parentPayloadJSON string) (float64, bool) {
	if len(baselineRuns) > 0 {
		return runFailureRate(baselineRuns, failedRunIDs), true
	}
	var parentPayload domain.RouterStatePayload
	if err := json.Unmarshal([]byte(parentPayloadJSON), &parentPayload); err != nil {
		return 0, false
	}
	var totalWeight, weightedSuccess float64
	for _, a := range parentPayload.Arms {
		if a.Runs <= 0 || a.Alpha+a.Beta <= 0 {
			continue
		}
		w := float64(a.Runs)
		totalWeight += w
		weightedSuccess += w * (a.Alpha / (a.Alpha + a.Beta))
	}
	if totalWeight == 0 {
		return 0, false
	}
	return clampFloat(1.0-(weightedSuccess/totalWeight), 0.0, 1.0), true
}

func escapedDefectRate(runs []domain.Run, defective map[domain.ID]bool) (float64, int) {
	seen := make(map[domain.ID]bool)
	defects := 0
	for _, r := range runs {
		if r.DossierID == nil || seen[*r.DossierID] {
			continue
		}
		seen[*r.DossierID] = true
		if defective[*r.DossierID] {
			defects++
		}
	}
	if len(seen) == 0 {
		return 0, 0
	}
	return float64(defects) / float64(len(seen)), len(seen)
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func nonEmptyIDs(ids ...domain.ID) []domain.ID {
	out := make([]domain.ID, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// RouterReadiness summarizes how many active routing buckets have reached their sample gate.
func RouterReadiness(active domain.GenomeVersion) (ready, minimum int, err error) {
	payload, err := decodeRouterPayload(active)
	if err != nil {
		return 0, 0, err
	}
	buckets := make(map[string]int)
	for _, arm := range payload.Arms {
		buckets[arm.Bucket] += arm.Runs
	}
	for _, n := range buckets {
		if n >= payload.MinRunsForAutoRouting {
			ready++
		}
	}
	return ready, payload.MinRunsForAutoRouting, nil
}
