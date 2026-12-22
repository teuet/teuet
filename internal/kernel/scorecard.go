package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ScorecardKey identifies one routing profile the scorecard reports on, the same key shape the
// router's own arms use (SPEC §4.3, evaluation requirement 3): runtime, model, effort, and
// context bucket.
type ScorecardKey struct {
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
	Effort  string `json:"effort,omitempty"`
	Bucket  string `json:"bucket"`
}

// ScorecardByWorkType reports one profile's headline numbers for one work type (SPEC §4.3,
// evaluation requirement 3). Each reading is unavailable with a reason when the sample can't
// support it (K7) rather than a misleading zero.
type ScorecardByWorkType = domain.ProfileWorkType

type profileWork struct {
	worker     bool
	complexity domain.ComplexityTier
}

type scorecardSample struct {
	profileWork
	counted     bool
	firstPass   bool
	success     bool
	rework      bool
	hasDispatch bool
	dispatchSec float64
	hasCost     bool
	cost        float64
}

func scorecardSamples(runs []domain.Run, dossiers map[domain.ID]domain.Dossier, firstPass map[domain.ID]bool) map[ScorecardKey]map[string][]scorecardSample {
	byKey := make(map[ScorecardKey]map[string][]scorecardSample)
	for _, r := range runs {
		if r.EndedAt == nil || r.Outcome == nil || r.DossierID == nil {
			continue
		}
		d, ok := dossiers[*r.DossierID]
		if !ok {
			continue
		}
		key := profileKey(r)
		workType := strings.ToLower(strings.TrimSpace(d.TaskType))
		if workType == "" {
			workType = otherWorkType
		}
		byWorkType := byKey[key]
		if byWorkType == nil {
			byWorkType = make(map[string][]scorecardSample)
			byKey[key] = byWorkType
		}

		s := scorecardSample{success: *r.Outcome == domain.RunSucceeded}
		if firstPass != nil && r.Role == domain.RunWorker {
			s.worker = true
			if d.ComplexityTier != nil {
				s.complexity = *d.ComplexityTier
			}
			s.firstPass, s.counted = firstPass[r.ID]
		}
		s.rework = r.Provenance != nil && *r.Provenance == domain.RunFromRework
		if d.ConfirmedAt != nil && d.ConfirmedAt.After(r.StartedAt) {
			s.hasDispatch, s.dispatchSec = true, d.ConfirmedAt.Sub(r.StartedAt).Seconds()
		}
		if r.Cost != nil && r.CostBasis != nil && *r.CostBasis == domain.BasisMeasured {
			s.hasCost, s.cost = true, *r.Cost
		}
		byWorkType[workType] = append(byWorkType[workType], s)
	}
	return byKey
}

func profileKey(r domain.Run) ScorecardKey {
	return ScorecardKey{Runtime: r.Runtime, Model: modelNameOf(r.Model), Effort: r.Effort}
}

// allWorkType labels the all-task-types summary row scorecardRows prepends once a profile's
// samples span more than one task_type (SPEC §4.3): a reader comparing one profile's task types
// still gets the profile's own overall numbers, without the UI having to recompute them from the
// per-type rows (K4 — computed once here, in L0).
const allWorkType = "all"

// otherWorkType groups every dossier with no declared task_type (SPEC §4.3): grouping is by
// task_type alone, never a routing context tag such as a language, so this is the one sentinel a
// reader sees instead of a dossier's own field value, and scorecardRows always lists it last,
// after every named task_type, rather than wherever it happens to sort alphabetically.
const otherWorkType = "other"

func scorecardRows(byWorkType map[string][]scorecardSample, asOf time.Time) []ScorecardByWorkType {
	workTypes := make([]string, 0, len(byWorkType))
	hasOther := false
	for wt := range byWorkType {
		if wt == otherWorkType {
			hasOther = true
			continue
		}
		workTypes = append(workTypes, wt)
	}
	sort.Strings(workTypes)
	if hasOther {
		workTypes = append(workTypes, otherWorkType)
	}
	rows := make([]ScorecardByWorkType, 0, len(workTypes)+1)
	if len(workTypes) > 1 {
		var all []scorecardSample
		for _, wt := range workTypes {
			all = append(all, byWorkType[wt]...)
		}
		rows = append(rows, buildScorecardRow(allWorkType, all, asOf))
	}
	for _, wt := range workTypes {
		rows = append(rows, buildScorecardRow(wt, byWorkType[wt], asOf))
	}
	return rows
}

// workerFirstPass returns one result per confirmed revision, keyed by the first
// worker run that actually delivered it. Audit order distinguishes replacement
// deliveries even when they carry the same artifact or share a clock tick.
func workerFirstPass(ctx context.Context, r store.Reader, runs []domain.Run, through time.Time) (map[domain.ID]bool, error) {
	type revision struct {
		dossier domain.ID
		intent  domain.Revision
	}
	type delivery struct {
		revision revision
		run      domain.ID
		hash     domain.Hash
	}
	type result struct {
		delivery
		confirmed time.Time
		passed    bool
	}
	workers := make(map[domain.ID]domain.Run)
	reworks := make(map[revision]time.Time)
	for _, run := range runs {
		if run.Role != domain.RunWorker || run.DossierID == nil || run.ShadowOfRunID != nil || run.ShadowProposalID != nil {
			continue
		}
		if run.Provenance != nil && *run.Provenance == domain.RunFromRework {
			key := revision{*run.DossierID, run.IntentRev}
			if at := reworks[key]; at.IsZero() || run.StartedAt.Before(at) {
				reworks[key] = run.StartedAt
			}
		}
		if run.EndedAt != nil && run.Outcome != nil && *run.Outcome == domain.RunSucceeded {
			workers[run.ID] = run
		}
	}
	passes := make(map[domain.ID]bool)
	if len(workers) == 0 {
		return passes, nil
	}
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventDossierStateChanged, domain.EventIntentRevised}})
	if err != nil {
		return nil, err
	}
	first := make(map[revision]delivery)
	active := make(map[domain.ID]delivery)
	failed := make(map[revision]bool)
	results := make(map[revision]result)
	for _, row := range rows {
		if row.DossierID == nil || (!through.IsZero() && row.At.After(through)) {
			continue
		}
		id := *row.DossierID
		if row.Kind == domain.EventIntentRevised {
			delete(active, id)
			continue
		}
		switch row.Detail.ReasonCode {
		case "run_receipt", "observed_commit":
			for _, change := range row.Detail.Changes {
				if change.Field != "delivery" {
					continue
				}
				var recorded domain.Delivery
				if err := json.Unmarshal(change.After, &recorded); err != nil {
					return nil, err
				}
				key := revision{id, recorded.IntentRev}
				d := delivery{revision: key, hash: recorded.ArtifactSHA256}
				if row.Detail.ReasonCode == "run_receipt" && len(row.Detail.RelatedIDs) > 0 {
					run, ok := workers[row.Detail.RelatedIDs[0]]
					if ok && *run.DossierID == id && run.IntentRev == recorded.IntentRev {
						d.run = run.ID
						if first[key].run == "" {
							first[key] = d
						}
					}
				}
				active[id] = d
				break
			}
		case "acceptance_failed":
			if d, ok := active[id]; ok {
				failed[d.revision] = true
			}
		case "acceptance_satisfied":
			d, ok := active[id]
			if !ok || first[d.revision].run == "" || !slices.Contains(row.Detail.ArtifactHashes, d.hash) {
				continue
			}
			key := d.revision
			rework := reworks[key]
			results[key] = result{first[key], row.At, first[key] == d &&
				(rework.IsZero() || rework.After(row.At))}
		}
	}
	if len(results) == 0 {
		return passes, nil
	}
	verdicts, err := r.AllVerdicts(ctx)
	if err != nil {
		return nil, err
	}
	probes, err := r.AllProbeResults(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range verdicts {
		key := revision{v.DossierID, v.IntentRev}
		if res, ok := results[key]; ok && v.Decision == domain.DecisionReject && v.DeniedAt == nil &&
			res.hash == v.ArtifactSHA256 && !v.CreatedAt.After(res.confirmed) {
			failed[key] = true
		}
	}
	for _, p := range probes {
		key := revision{p.DossierID, p.IntentRev}
		if res, ok := results[key]; ok && p.Result == domain.VerificationFail &&
			res.hash == p.DeliverySHA256 && !p.RecordedAt.After(res.confirmed) {
			failed[key] = true
		}
	}
	for key, res := range results {
		passes[res.run] = res.passed && !failed[key]
	}
	return passes, nil
}

func modelProfiles(samples map[ScorecardKey]map[string][]scorecardSample, costs map[ScorecardKey]*float64, asOf time.Time) ([]domain.ModelProfile, domain.ListCount) {
	type rankedProfile struct {
		key  ScorecardKey
		runs int
	}
	ranked := make([]rankedProfile, 0, len(samples))
	weights := make(map[ScorecardKey]float64)
	for key, byWorkType := range samples {
		runs := 0
		for _, work := range byWorkType {
			runs += len(work)
		}
		ranked = append(ranked, rankedProfile{key, runs})
		if cost := costs[key]; cost != nil {
			weights[key] = float64(runs) * *cost
		}
	}
	slices.SortFunc(ranked, func(a, b rankedProfile) int {
		if n := cmp.Compare(b.runs, a.runs); n != 0 {
			return n
		}
		return compareScorecardKeys(a.key, b.key)
	})
	var totalWeight float64
	for _, rank := range ranked {
		totalWeight += weights[rank.key]
	}
	const limit = 20
	count := domain.ListCount{Total: len(ranked), HasMore: len(ranked) > limit}
	shown := min(len(ranked), limit)
	profiles := make([]domain.ModelProfile, 0, shown)
	for _, rank := range ranked[:shown] {
		key := rank.key
		profile := domain.ModelProfile{
			Runtime: key.Runtime, Model: key.Model, Effort: key.Effort, Runs: rank.runs,
			ByWorkType: efficiencyProfileRows(samples[key], asOf),
		}
		switch cost, declared := costs[key]; {
		case !declared:
			profile.DeclaredCostShare = domain.Unavailable[float64]("no declared cost", asOf)
		case cost == nil:
			profile.DeclaredCostShare = domain.Unavailable[float64]("conflicting declared costs", asOf)
		case totalWeight <= 0 || math.IsInf(totalWeight, 0):
			profile.DeclaredCostShare = domain.Unavailable[float64]("no positive finite declared cost total", asOf)
		default:
			profile.DeclaredCostShare = domain.Measured(weights[key]/totalWeight, asOf)
		}
		profiles = append(profiles, profile)
	}
	return profiles, count
}

func efficiencyProfileRows(byWorkType map[string][]scorecardSample, at time.Time) []ScorecardByWorkType {
	groups := make(map[profileWork]map[string][]scorecardSample)
	for workType, samples := range byWorkType {
		for _, s := range samples {
			if groups[s.profileWork] == nil {
				groups[s.profileWork] = make(map[string][]scorecardSample)
			}
			groups[s.profileWork][workType] = append(groups[s.profileWork][workType], s)
		}
	}
	var rows []ScorecardByWorkType
	for _, group := range []profileWork{{}, {worker: true}, {true, domain.ComplexityS}, {true, domain.ComplexityM}, {true, domain.ComplexityL}} {
		for _, row := range scorecardRows(groups[group], at) {
			row.Worker, row.Complexity = group.worker, group.complexity
			rows = append(rows, row)
		}
	}
	return rows
}

// A profile has one comparable price only when its current declarations agree.
func profileDeclaredCosts(pools []domain.PoolSnapshot) map[ScorecardKey]*float64 {
	costs := make(map[ScorecardKey]*float64)
	for _, pool := range pools {
		if pool.Unavailable == poolRetired {
			continue
		}
		for _, model := range pool.ModelCapabilities {
			efforts := model.Efforts
			if len(efforts) == 0 {
				efforts = []domain.EffortProfile{{}}
			}
			for _, effort := range efforts {
				key := ScorecardKey{Runtime: pool.Runtime, Model: model.Name, Effort: effort.Name}
				_, cost := model.EffortTierCost(effort)
				if cost == nil || *cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0) {
					continue
				}
				if prior, ok := costs[key]; ok && (prior == nil || *prior != *cost) {
					cost = nil
				}
				costs[key] = cost
			}
		}
	}
	return costs
}

// Pool headlines identify the latest route on each visible pool and summarize the
// history of that runtime, model and effort across work types.
func poolProfileHeadlines(pools []domain.PoolSnapshot, runs []domain.Run, dossiers map[domain.ID]domain.Dossier, asOf time.Time) map[domain.ID]domain.PoolProfileHeadline {
	runtimes := make(map[domain.ID]string, len(pools))
	for _, pool := range pools {
		runtimes[pool.ID] = pool.Runtime
	}
	latest := make(map[domain.ID]domain.Run)
	for _, run := range runs {
		if runtime, ok := runtimes[run.PoolID]; !ok || run.Runtime != runtime || run.NodeID == "" || modelNameOf(run.Model) == "" {
			continue
		}
		prior := latest[run.PoolID]
		if prior.ID == "" || run.StartedAt.After(prior.StartedAt) || (run.StartedAt.Equal(prior.StartedAt) && run.ID > prior.ID) {
			latest[run.PoolID] = run
		}
	}
	if len(latest) == 0 {
		return nil
	}
	history := scorecardSamples(runs, dossiers, nil)
	headlines := make(map[domain.ID]domain.PoolProfileHeadline)
	byProfile := make(map[ScorecardKey]domain.PoolProfileHeadline)
	for id, run := range latest {
		key := profileKey(run)
		if len(history[key]) == 0 {
			continue
		}
		headline, ok := byProfile[key]
		if !ok {
			var samples []scorecardSample
			for _, work := range history[key] {
				samples = append(samples, work...)
			}
			row := buildScorecardRow("", samples, asOf)
			headline = domain.PoolProfileHeadline{
				Model: key.Model, Effort: key.Effort, SuccessRate: row.SuccessRate,
				MedianDispatchToConfirmed: row.MedianDispatchToConfirmed,
			}
			byProfile[key] = headline
		}
		headlines[id] = headline
	}
	return headlines
}

func buildScorecardRow(workType string, samples []scorecardSample, asOf time.Time) ScorecardByWorkType {
	row := ScorecardByWorkType{WorkType: workType, Runs: len(samples)}
	if len(samples) == 0 {
		row.SuccessRate = domain.Unavailable[float64]("no completed runs", asOf)
		row.ReworkRate = domain.Unavailable[float64]("no completed runs", asOf)
		row.MedianDispatchToConfirmed = domain.Unavailable[float64]("no completed runs", asOf)
		row.Cost = domain.Unavailable[float64]("no completed runs", asOf)
		return row
	}
	successes, reworks, counted, passed := 0, 0, 0, 0
	var dispatchSecs, costs []float64
	for _, s := range samples {
		if s.counted {
			counted++
			if s.firstPass {
				passed++
			}
		}
		if s.success {
			successes++
		}
		if s.rework {
			reworks++
		}
		if s.hasDispatch {
			dispatchSecs = append(dispatchSecs, s.dispatchSec)
		}
		if s.hasCost {
			costs = append(costs, s.cost)
		}
	}
	n := float64(len(samples))
	switch {
	case !samples[0].worker:
		row.SuccessRate = domain.Measured(float64(successes)/n, asOf)
	case counted == 0:
		row.SuccessRate = domain.Unavailable[float64]("no confirmed worker deliveries", asOf)
	default:
		row.SuccessRate = domain.Measured(float64(passed)/float64(counted), asOf)
	}
	row.ReworkRate = domain.Measured(float64(reworks)/n, asOf)
	if len(dispatchSecs) > 0 {
		row.MedianDispatchToConfirmed = domain.Measured(median(dispatchSecs), asOf)
	} else {
		row.MedianDispatchToConfirmed = domain.Unavailable[float64]("no_confirmed_in_sample", asOf)
	}
	if len(costs) > 0 {
		row.Cost = domain.Measured(median(costs), asOf)
	} else {
		row.Cost = domain.Unavailable[float64]("no_cost_in_sample", asOf)
	}
	return row
}

func median(vs []float64) float64 {
	sorted := append([]float64(nil), vs...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func compareScorecardKeys(a, b ScorecardKey) int {
	return cmp.Or(cmp.Compare(a.Runtime, b.Runtime), cmp.Compare(a.Model, b.Model),
		cmp.Compare(a.Effort, b.Effort), cmp.Compare(a.Bucket, b.Bucket))
}

func modelNameOf(m *string) string {
	if m == nil {
		return ""
	}
	return *m
}
