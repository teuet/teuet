package kernel

import (
	"cmp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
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

// ScorecardEntry is one (runtime, model, effort, bucket) profile's measured history, broken
// down by work type (SPEC §4.3, evaluation requirement 3), plus the live evidence for any
// pending declaration-change proposal naming the same model (evaluation requirement 5): the
// Evolution/Insights and Fleet views show that evidence beside the proposal it would decide.
type ScorecardEntry struct {
	Key              ScorecardKey          `json:"key"`
	ByWorkType       []ScorecardByWorkType `json:"by_work_type"`
	PendingProposals []domain.ID           `json:"pending_proposals,omitempty"`
}

func scorecardTerminal(state domain.ProposalState) bool {
	switch state {
	case domain.ProposalPromoted, domain.ProposalRejected, domain.ProposalExpired, domain.ProposalRolledBack:
		return true
	default:
		return false
	}
}

type scorecardSample struct {
	success     bool
	rework      bool
	hasDispatch bool
	dispatchSec float64
	hasCost     bool
	cost        float64
}

// BuildScorecard computes per-profile headline numbers from completed runs, grouped by work
// type, and attaches any pending declaration-change proposal naming the same model (SPEC §4.3,
// evaluation requirements 3 and 5). It is pure and deterministic (K2): the caller supplies every
// run and dossier already read.
func BuildScorecard(runs []domain.Run, dossiers map[domain.ID]domain.Dossier, proposals []domain.Proposal, asOf time.Time) []ScorecardEntry {
	byKey := scorecardSamples(runs, dossiers, true)
	order := make([]ScorecardKey, 0, len(byKey))
	for key := range byKey {
		order = append(order, key)
	}
	slices.SortFunc(order, compareScorecardKeys)

	entries := make([]ScorecardEntry, 0, len(order))
	for _, key := range order {
		entries = append(entries, ScorecardEntry{
			Key: key, ByWorkType: scorecardRows(byKey[key], asOf),
			PendingProposals: pendingDeclarationProposals(key.Model, proposals),
		})
	}
	return entries
}

func scorecardSamples(runs []domain.Run, dossiers map[domain.ID]domain.Dossier, splitBuckets bool) map[ScorecardKey]map[string][]scorecardSample {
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
		if splitBuckets {
			key.Bucket = genome.ContextBucket(d, r.Role)
		}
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

func modelProfiles(samples map[ScorecardKey]map[string][]scorecardSample, proposals []domain.Proposal, asOf time.Time) ([]domain.ModelProfile, domain.ListCount) {
	type rankedProfile struct {
		key  ScorecardKey
		runs int
	}
	ranked := make([]rankedProfile, 0, len(samples))
	for key, byWorkType := range samples {
		runs := 0
		for _, work := range byWorkType {
			runs += len(work)
		}
		ranked = append(ranked, rankedProfile{key, runs})
	}
	slices.SortFunc(ranked, func(a, b rankedProfile) int {
		if n := cmp.Compare(b.runs, a.runs); n != 0 {
			return n
		}
		return compareScorecardKeys(a.key, b.key)
	})
	const limit = 20
	count := domain.ListCount{Total: len(ranked), HasMore: len(ranked) > limit}
	citations := make(map[domain.ID]domain.ProfileProposal)
	for _, p := range proposals {
		citations[p.ID] = domain.ProfileProposal{ID: p.ID, SourceCitation: p.SourceCitation, SourceDate: p.SourceDate}
	}
	shown := min(len(ranked), limit)
	profiles := make([]domain.ModelProfile, 0, shown)
	for _, rank := range ranked[:shown] {
		key := rank.key
		profile := domain.ModelProfile{
			Runtime: key.Runtime, Model: key.Model, Effort: key.Effort, Runs: rank.runs,
			ByWorkType: scorecardRows(samples[key], asOf),
		}
		for _, id := range pendingDeclarationProposals(key.Model, proposals) {
			profile.PendingProposals = append(profile.PendingProposals, citations[id])
		}
		profiles = append(profiles, profile)
	}
	return profiles, count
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
	history := scorecardSamples(runs, dossiers, false)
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
	successes, reworks := 0, 0
	var dispatchSecs, costs []float64
	for _, s := range samples {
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
	row.SuccessRate = domain.Measured(float64(successes)/n, asOf)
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

// pendingDeclarationProposals names every non-terminal proposal that would change this model's
// declared tier/cost/tags (SPEC §4.3, evaluation requirement 5): the live evidence this
// scorecard entry carries sits beside those same proposals in the Evolution/Insights and Fleet
// views.
func pendingDeclarationProposals(model string, proposals []domain.Proposal) []domain.ID {
	var out []domain.ID
	for _, p := range proposals {
		if scorecardTerminal(p.State) {
			continue
		}
		for _, change := range p.Diff.DeclarationChanges {
			if change.Model == model {
				out = append(out, p.ID)
				break
			}
		}
	}
	return out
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
