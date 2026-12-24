package evolution

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/genome"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

const (
	ComparisonVerdictProposeKeep   = "propose_keep"
	ComparisonVerdictStopWorse     = "stop_worse"
	ComparisonVerdictProposeRemove = "propose_remove"
	ComparisonVerdictTooFewItems   = "too_few_items"
	ComparisonVerdictComparing     = "comparing"
	ComparisonVerdictKeepOlder     = "keep_older"

	// ComparisonStoppedPrefix starts PolicyDiff.Reason when L0 ends a comparison.
	ComparisonStoppedPrefix = "comparison_stopped"

	comparisonThreshold  = 2 / 0.05 // two-sided alpha=0.05 per metric
	comparisonMinPerHalf = 5
	comparisonPower      = 0.8
	comparisonReadAfter  = 24 * time.Hour // every item is read as of this age
)

type comparingChange struct {
	id         domain.ID
	kind       string
	text       string
	addedAt    time.Time
	stoppedAt  *time.Time
	concurrent []domain.ID
	older      *domain.GlobalRule // the person's rule this is a second wording of
}

// itemResult is what one item gives to a comparison, read once at comparisonReadAfter.
type itemResult struct {
	firstPass, problem bool
	ignored            bool   // a person said the compared rule again although the brief carried it
	tokens             *int64 // nil unless accepted with reported usage
}

type halfStats struct {
	items   int
	results []itemResult // in creation order
}

// EvaluateComparisons computes L0 sequential comparisons for every currently comparing change
// in the active policy_pack and any change stopped for worse outcomes within the last 7 days
// (SPEC §6.5, K2, K4). Every enrolled item is read as of 24 hours after its creation, whatever
// its state, so a result never changes; a stopped change is read as of its stop.
func EvaluateComparisons(ctx context.Context, r store.Reader, asOf time.Time) ([]domain.RuleComparison, error) {
	changes, err := collectComparedChanges(ctx, r, asOf)
	if err != nil || len(changes) == 0 {
		return nil, err
	}

	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return nil, err
	}
	dossiers = slices.Clone(dossiers)
	slices.SortFunc(dossiers, func(a, b domain.Dossier) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	results, err := itemResults(ctx, r, dossiers)
	if err != nil {
		return nil, err
	}

	repeats, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventRuleRepeated}})
	if err != nil {
		return nil, err
	}

	compared := make(map[domain.ID]*comparingChange, len(changes))
	withStats := make(map[domain.ID]*halfStats, len(changes))
	withoutStats := make(map[domain.ID]*halfStats, len(changes))
	for i, ch := range changes {
		compared[ch.id] = &changes[i]
		withStats[ch.id], withoutStats[ch.id] = &halfStats{}, &halfStats{}
	}

	roles := []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor}
	gm := genome.New(nil)
	cache := map[string]genome.BriefContext{}
	brief := func(ver string, role domain.RunRole, tags []string) genome.BriefContext {
		sortedTags := slices.Clone(tags)
		slices.Sort(sortedTags)
		key := ver + "|" + string(role) + "|" + strings.Join(sortedTags, ",")
		if bc, ok := cache[key]; ok {
			return bc
		}
		bc, _ := gm.BriefContext(ctx, r, ver, role, sortedTags)
		cache[key] = bc
		return bc
	}

	for _, d := range dossiers {
		if d.PolicyPackVer == "" {
			continue
		}
		seen := map[domain.ID]bool{}
		record := func(id domain.ID, state domain.RuleState) {
			ch := compared[id]
			if state != domain.RuleComparing || ch == nil || seen[id] || d.CreatedAt.After(ch.readAt(asOf)) {
				return
			}
			seen[id] = true
			hs := withoutStats[id]
			if genome.ChangeApplies(domain.RuleComparing, id, d.ID) {
				hs = withStats[id]
			}
			hs.items++
			if ch.older != nil {
				hs.results = append(hs.results, itemResult{ignored: slices.ContainsFunc(repeats, func(ev domain.AuditRow) bool {
					return ev.EntityID == ch.older.ID && ev.DossierID != nil && *ev.DossierID == d.ID &&
						ev.Detail.ReasonCode == domain.RuleNotFollowed && !ev.At.After(ch.readAt(asOf))
				})})
				return
			}
			if !itemCutoff(d).After(ch.readAt(asOf)) {
				hs.results = append(hs.results, results[d.ID])
			}
		}
		for _, role := range roles {
			base := brief(d.PolicyPackVer, role, d.Tags)
			for _, rule := range base.GlobalRules {
				record(rule.ID, rule.State)
			}
			for _, ap := range base.AntiPatterns {
				record(ap.ID, ap.State)
			}
			for _, l := range base.Lenses {
				record(l.ID, l.State)
			}
		}
	}

	out := make([]domain.RuleComparison, 0, len(changes))
	for _, ch := range changes {
		out = append(out, evaluateChange(ch, withStats[ch.id], withoutStats[ch.id], asOf))
	}
	return out, nil
}

// readAt is the moment a change is read as of. Two wordings are judged once, at the end of the
// window, because a person may say a rule again at any time.
func (ch comparingChange) readAt(asOf time.Time) time.Time {
	if ch.stoppedAt != nil {
		asOf = *ch.stoppedAt
	}
	if end := ch.addedAt.Add(genome.RuleCompareWindow); ch.older != nil && asOf.After(end) {
		return end
	}
	return asOf
}

func itemCutoff(d domain.Dossier) time.Time { return d.CreatedAt.Add(comparisonReadAfter) }

// itemResults reads every item from events up to its cutoff. The first acceptance counts, so a
// changed goal is judged by the revision that was accepted and a reopening leaves it as it was.
func itemResults(ctx context.Context, r store.Reader, dossiers []domain.Dossier) (map[domain.ID]itemResult, error) {
	runs, err := r.Runs(ctx, nil)
	if err != nil {
		return nil, err
	}
	cutoffs := make(map[domain.ID]time.Time, len(dossiers))
	for _, d := range dossiers {
		cutoffs[d.ID] = itemCutoff(d)
	}
	passes, err := metrics.WorkerFirstPassBy(ctx, r, runs, func(id domain.ID) time.Time { return cutoffs[id] })
	if err != nil {
		return nil, err
	}
	problemAt, err := postMergeProblems(ctx, r)
	if err != nil {
		return nil, err
	}
	firstAccepted := make(map[domain.ID]domain.Run) // the run behind the first acceptance
	tokens := make(map[domain.ID]*int64)
	for _, run := range runs {
		if run.DossierID == nil || run.ShadowProposalID != nil || run.ShadowOfRunID != nil || run.SampleReview() {
			continue
		}
		id := *run.DossierID
		if _, ok := passes[run.ID]; ok {
			if prev, seen := firstAccepted[id]; !seen || run.IntentRev < prev.IntentRev {
				firstAccepted[id] = run
			}
		}
		if run.Tokens != nil && *run.Tokens >= 0 && run.EndedAt != nil && !run.EndedAt.After(cutoffs[id]) {
			sum := *run.Tokens
			if prev := tokens[id]; prev != nil {
				sum += *prev
			}
			tokens[id] = &sum
		}
	}
	out := make(map[domain.ID]itemResult, len(dossiers))
	for _, d := range dossiers {
		at, problem := problemAt[d.ID]
		res := itemResult{problem: problem && !at.After(cutoffs[d.ID])}
		if run, ok := firstAccepted[d.ID]; ok {
			res.firstPass, res.tokens = passes[run.ID], tokens[d.ID]
		}
		out[d.ID] = res
	}
	return out, nil
}

func collectComparedChanges(ctx context.Context, r store.Reader, asOf time.Time) ([]comparingChange, error) {
	versions, err := r.GenomeVersions(ctx, domain.TrackPolicyPack)
	if err != nil || len(versions) == 0 {
		return nil, err
	}
	byVer := make(map[int64]domain.GenomeVersion, len(versions))
	var activeVer *domain.GenomeVersion
	for i := range versions {
		byVer[versions[i].Version] = versions[i]
		if versions[i].Active {
			activeVer = &versions[i]
		}
	}
	if activeVer == nil {
		return nil, nil
	}
	active, err := decodePolicy(*activeVer)
	if err != nil {
		return nil, err
	}
	changes := comparingFromPayload(active)
	seen := make(map[domain.ID]bool, len(changes))
	for i := range changes {
		seen[changes[i].id] = true
		for _, other := range changes {
			if other.id != changes[i].id {
				changes[i].concurrent = append(changes[i].concurrent, other.id)
			}
		}
		slices.Sort(changes[i].concurrent)
	}

	// Preserve recently stopped worse comparisons so teuet rules, the daily digest,
	// and the Evolution view keep showing the stop verdict and its numbers.
	slices.SortFunc(versions, func(a, b domain.GenomeVersion) int { return cmp.Compare(b.Version, a.Version) })
	for _, v := range versions {
		if v.DiffJSON == "" || asOf.Before(v.CreatedAt) || asOf.Sub(v.CreatedAt) >= genome.RuleCompareWindow {
			continue
		}
		var diff domain.PolicyDiff
		if err := json.Unmarshal([]byte(v.DiffJSON), &diff); err != nil || !strings.HasPrefix(diff.Reason, ComparisonStoppedPrefix) {
			continue
		}
		if v.ParentVer == nil {
			continue
		}
		parent, ok := byVer[*v.ParentVer]
		if !ok {
			continue
		}
		parentPayload, err := decodePolicy(parent)
		if err != nil {
			continue
		}
		parentComparing := comparingFromPayload(parentPayload)
		parentByID := make(map[domain.ID]comparingChange, len(parentComparing))
		for _, pc := range parentComparing {
			parentByID[pc.id] = pc
		}
		removed := slices.Concat(diff.RemoveGlobalRuleIDs, diff.RemoveAntiPatternIDs, diff.RemoveLensIDs)
		stoppedAt := v.CreatedAt
		for _, id := range removed {
			if seen[id] {
				continue
			}
			ch, ok := parentByID[id]
			if !ok {
				continue
			}
			seen[id] = true
			ch.stoppedAt = &stoppedAt
			for _, other := range parentComparing {
				if other.id != id {
					ch.concurrent = append(ch.concurrent, other.id)
				}
			}
			slices.Sort(ch.concurrent)
			changes = append(changes, ch)
		}
	}
	return changes, nil
}

func comparingFromPayload(p domain.PolicyPackPayload) []comparingChange {
	var changes []comparingChange
	for _, g := range p.GlobalRules {
		if g.State == domain.RuleComparing {
			change := comparingChange{id: g.ID, kind: "rule", text: g.Text, addedAt: g.AddedAt}
			if older, ok := genome.Wording(p.GlobalRules, g); ok {
				change.kind, change.older = domain.ComparisonWording, &older
			}
			changes = append(changes, change)
		}
	}
	for _, ap := range p.AntiPatterns {
		if ap.State == domain.RuleComparing {
			changes = append(changes, comparingChange{id: ap.ID, kind: "anti_pattern", text: ap.Text, addedAt: ap.AddedAt})
		}
	}
	for _, l := range slices.Concat(p.ReviewLenses, p.AuditLenses) {
		if l.State != domain.RuleComparing {
			continue
		}
		kind, text := "review_lens", l.Prompt
		if l.Kind == "audit" {
			kind = "audit_lens"
		}
		if l.Name != "" {
			text = l.Name + ": " + l.Prompt
		}
		changes = append(changes, comparingChange{id: l.ID, kind: kind, text: text, addedAt: l.AddedAt})
	}
	return changes
}

// postMergeProblems returns when each dossier had its first post-merge problem:
// manual defects, reopens, and repeated post-merge required-check failures routed through
// wakeForRegressions or notePostMergeRegressions.
func postMergeProblems(ctx context.Context, r store.Reader) (map[domain.ID]time.Time, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{
		Kinds: []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened, domain.EventRuleApplied},
	})
	if err != nil {
		return nil, err
	}
	out := make(map[domain.ID]time.Time)
	record := func(id domain.ID, at time.Time) {
		if prev, ok := out[id]; !ok || at.Before(prev) {
			out[id] = at
		}
	}
	wakePrefix := string(domain.WakePostMergeFailure) + ":"
	for _, row := range rows {
		if row.DossierID == nil {
			continue
		}
		if row.Kind == domain.EventRuleApplied && !strings.HasPrefix(row.Detail.ReasonCode, wakePrefix) {
			continue
		}
		record(*row.DossierID, row.At)
	}
	asks, err := r.Asks(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, ask := range asks {
		if !strings.HasPrefix(ask.RootCauseKey, domain.PostMergeRegressionAskPrefix) {
			continue
		}
		for _, id := range ask.DossierIDs {
			record(id, ask.OpenedAt)
		}
	}
	return out, nil
}

// share returns the part of the compared items for which yes holds.
func (s *halfStats) share(yes func(itemResult) bool, asOf time.Time) domain.Reading[float64] {
	if len(s.results) == 0 {
		return domain.Unavailable[float64]("no item is 24 hours old", asOf)
	}
	n := 0
	for _, res := range s.results {
		if yes(res) {
			n++
		}
	}
	return domain.Measured(float64(n)/float64(len(s.results)), asOf)
}

func (s *halfStats) toHalf(asOf time.Time) domain.ComparisonHalf {
	h := domain.ComparisonHalf{
		Items:             s.items,
		ComparedItems:     len(s.results),
		FirstPassRate:     s.share(accepted, asOf),
		TokensPerClosed:   domain.Unavailable[float64]("no closed items with token usage", asOf),
		PostMergeProblems: s.share(troubled, asOf),
	}
	var sum int64
	closed := 0
	for _, res := range s.results {
		if res.tokens != nil {
			sum += *res.tokens
			closed++
		}
	}
	if closed > 0 {
		h.TokensPerClosed = domain.Measured(float64(sum)/float64(closed), asOf)
	}
	return h
}

func accepted(r itemResult) bool { return r.firstPass }
func troubled(r itemResult) bool { return r.problem }

// evaluateWording judges two wordings of a person's rule by how often each was not followed. The
// older one stays unless the newer one is clearly better, and then the person decides.
func evaluateWording(ch comparingChange, newer, older *halfStats, asOf time.Time) domain.RuleComparison {
	const reason = "a rule of a person is measured by its repetitions"
	half := func(s *halfStats) domain.ComparisonHalf {
		na := domain.Unavailable[float64](reason, asOf)
		h := domain.ComparisonHalf{Items: s.items, ComparedItems: len(s.results), FirstPassRate: na, TokensPerClosed: na, PostMergeProblems: na}
		for _, res := range s.results {
			if res.ignored {
				h.NotFollowed++
			}
		}
		return h
	}
	comp := domain.RuleComparison{
		ChangeID: ch.id, Person: ch.older.Person(), Kind: ch.kind, Text: ch.text, With: half(newer), Without: half(older),
		Verdict: ComparisonVerdictComparing, DetectableDiff: domain.Unavailable[float64](reason, asOf),
		Concurrent: ch.concurrent, WindowEndsAt: ch.addedAt.Add(genome.RuleCompareWindow), StoppedAt: ch.stoppedAt,
	}
	pairs := min(len(newer.results), len(older.results))
	gap := 0
	for i := range pairs {
		if older.results[i].ignored {
			gap++
		}
		if newer.results[i].ignored {
			gap--
		}
	}
	comp.Summary = fmt.Sprintf("not followed in %d of %d items with the new words and in %d of %d with the older words of rule %s",
		comp.With.NotFollowed, comp.With.Items, comp.Without.NotFollowed, comp.Without.Items, ch.older.ID)
	switch {
	case asOf.Before(comp.WindowEndsAt):
	case crosses(gap, pairs):
		comp.Verdict = ComparisonVerdictProposeKeep
		comp.Summary += fmt.Sprintf(": clearly better — %s decides whether the new words stay", comp.Person)
	case crosses(-gap, pairs):
		comp.Verdict = ComparisonVerdictKeepOlder
		comp.Summary += ": worse, the older words stay"
	default:
		comp.Verdict = ComparisonVerdictKeepOlder
		comp.Summary += ": too few cases to tell them apart, the older words stay"
	}
	return comp
}

func evaluateChange(ch comparingChange, wStats, woStats *halfStats, asOf time.Time) domain.RuleComparison {
	if ch.older != nil {
		return evaluateWording(ch, wStats, woStats, asOf)
	}
	var windowEnds time.Time
	if !ch.addedAt.IsZero() {
		windowEnds = ch.addedAt.Add(genome.RuleCompareWindow)
	}
	w, wo := wStats.toHalf(asOf), woStats.toHalf(asOf)
	pairs := min(len(wStats.results), len(woStats.results))
	comp := domain.RuleComparison{
		ChangeID:       ch.id,
		Kind:           ch.kind,
		Text:           ch.text,
		With:           w,
		Without:        wo,
		DetectableDiff: detectableDifference(pairs, asOf),
		Concurrent:     ch.concurrent,
		WindowEndsAt:   windowEnds,
		StoppedAt:      ch.stoppedAt,
	}
	// Pairs follow the order of creation. Results do not change, so earlier pairs do not either.
	gap := func(yes func(itemResult) bool) int {
		n := 0
		for i := range pairs {
			if yes(wStats.results[i]) {
				n++
			}
			if yes(woStats.results[i]) {
				n--
			}
		}
		return n
	}
	passGap, problemGap := gap(accepted), gap(troubled)
	fpWorse, probWorse := crosses(-passGap, pairs), crosses(problemGap, pairs)
	detText := "too few items to detect a difference"
	if comp.DetectableDiff.Value != nil {
		detText = fmt.Sprintf("could detect >= %.0f pp at 80%% power", *comp.DetectableDiff.Value*100)
	}
	switch {
	case fpWorse && probWorse:
		comp.Verdict, comp.Summary = ComparisonVerdictStopWorse, "stopped: worse first-delivery acceptance and more post-merge problems"
	case fpWorse:
		comp.Verdict, comp.Summary = ComparisonVerdictStopWorse, "stopped: worse first-delivery acceptance"
	case probWorse:
		comp.Verdict, comp.Summary = ComparisonVerdictStopWorse, "stopped: more post-merge problems"
	case crosses(passGap, pairs) && *w.PostMergeProblems.Value <= *wo.PostMergeProblems.Value,
		crosses(-problemGap, pairs) && *w.FirstPassRate.Value >= *wo.FirstPassRate.Value:
		comp.Verdict, comp.Summary = ComparisonVerdictProposeKeep, "clearly better — propose to keep"
	case !windowEnds.IsZero() && !asOf.Before(windowEnds):
		comp.Verdict = ComparisonVerdictProposeRemove
		comp.Summary = fmt.Sprintf("no difference shown after 7 days (%s) — propose to remove", detText)
	case pairs < comparisonMinPerHalf:
		comp.Verdict = ComparisonVerdictTooFewItems
		comp.Summary = fmt.Sprintf("too few items after 24 hours (%d with, %d without; need %d per half)", w.ComparedItems, wo.ComparedItems, comparisonMinPerHalf)
	default:
		comp.Verdict = ComparisonVerdictComparing
		comp.Summary = fmt.Sprintf("no difference shown yet (%s)", detText)
	}
	return comp
}

// crosses reports whether a summed difference over that many pairs of yes/no results is enough
// evidence: a Hoeffding mixture e-value, valid at every look because pairs never change.
func crosses(sum, pairs int) bool {
	if pairs < comparisonMinPerHalf {
		return false
	}
	var evidence float64
	for _, effect := range []float64{0.05, 0.1, 0.25, 0.5, 0.9} {
		evidence += math.Exp(min(700, 2*effect*float64(sum)-effect*effect*float64(pairs))) / 5
	}
	return evidence >= comparisonThreshold
}

// detectableDifference returns the smallest difference, in whole percentage points rounded up,
// that crosses the threshold with 80% probability at this one look, for rates evenly around 1/2.
func detectableDifference(pairs int, asOf time.Time) domain.Reading[float64] {
	need := sort.Search(pairs+1, func(sum int) bool { return crosses(sum, pairs) })
	if need > pairs {
		return domain.Unavailable[float64]("too few items", asOf)
	}
	points := 1 + sort.Search(99, func(i int) bool {
		return detectionPower(pairs, need, float64(i+1)/100) >= comparisonPower
	})
	return domain.Measured(float64(points)/100, asOf)
}

// detectionPower is the exact probability that the halves differ by at least need. The better
// half's successes and the other half's failures both have rate (1+diff)/2, so the two binomial
// sums are one over 2*pairs trials.
func detectionPower(pairs, need int, diff float64) float64 {
	n, rate := float64(2*pairs), (1+diff)/2
	all, _ := math.Lgamma(n + 1)
	var power float64
	for k := float64(pairs + need); k <= n; k++ {
		yes, _ := math.Lgamma(k + 1)
		no, _ := math.Lgamma(n - k + 1)
		power += math.Exp(all - yes - no + k*math.Log(rate) + (n-k)*math.Log(1-rate))
	}
	return power
}

// FormatComparison formats one RuleComparison as a single plain-language line for CLI, digest, and alerts.
func FormatComparison(c domain.RuleComparison) string {
	fmtPct := func(r domain.Reading[float64]) string {
		if r.Value == nil {
			return "n/a"
		}
		return fmt.Sprintf("%.0f%%", *r.Value*100)
	}
	fmtTok := func(r domain.Reading[float64]) string {
		if r.Value == nil {
			return "n/a"
		}
		return fmt.Sprintf("%.0f", *r.Value)
	}
	out := c.Summary
	if c.Kind != domain.ComparisonWording {
		out += fmt.Sprintf(" | with (n=%d, %d compared): first-pass %s, tokens/closed %s, post-merge %s | without (n=%d, %d compared): first-pass %s, tokens/closed %s, post-merge %s",
			c.With.Items, c.With.ComparedItems, fmtPct(c.With.FirstPassRate), fmtTok(c.With.TokensPerClosed), fmtPct(c.With.PostMergeProblems),
			c.Without.Items, c.Without.ComparedItems, fmtPct(c.Without.FirstPassRate), fmtTok(c.Without.TokensPerClosed), fmtPct(c.Without.PostMergeProblems),
		)
	}
	if len(c.Concurrent) > 0 {
		others := make([]string, len(c.Concurrent))
		for i, id := range c.Concurrent {
			others[i] = string(id)
		}
		out += " | alongside " + strings.Join(others, ", ")
	}
	return out
}
