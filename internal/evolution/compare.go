package evolution

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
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

	return evaluateComparisons(ctx, r, changes, asOf, time.Time{}, nil)
}

// EvaluateOpenComparisons uses a committed audit position and time to decide which
// open comparisons need another look. A zero time requests the initial look.
func EvaluateOpenComparisons(ctx context.Context, r store.Reader, asOf, since time.Time, position int64) ([]domain.RuleComparison, error) {
	_, pack, err := genome.ReadPolicyPack(ctx, r, "")
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	changes := comparingFromPayload(pack)
	if len(changes) == 0 {
		return nil, nil
	}
	nameConcurrent(changes)
	var rows []domain.AuditRow
	if !since.IsZero() && !asOf.Before(since) {
		rows, err = r.Audit(ctx, store.AuditFilter{AfterPosition: position, Kinds: []domain.EventKind{
			domain.EventPolicyPromoted, domain.EventPolicyRolledBack, domain.EventOKRPruned,
			domain.EventDossierCreated, domain.EventDossierTransferred, domain.EventDossierStateChanged,
			domain.EventIntentRevised, domain.EventDossierReopened, domain.EventDefectReported,
			domain.EventRunQueued, domain.EventRunCompleted, domain.EventProbeRecorded,
			domain.EventVerdictRecorded, domain.EventVerdictDenied, domain.EventRuleRepeated, domain.EventRuleApplied,
			domain.EventAskOpened, domain.EventAskRoutedToOwner, domain.EventAlertOpened,
			domain.EventAlertResolved, domain.EventNodeRegistered, domain.EventNodeDeclarationChanged,
		}})
		if err != nil {
			return nil, err
		}
	}
	return evaluateComparisons(ctx, r, changes, asOf, since, rows)
}

func evaluateComparisons(ctx context.Context, r store.Reader, changes []comparingChange, asOf, since time.Time, rows []domain.AuditRow) ([]domain.RuleComparison, error) {
	dossiers, err := r.Dossiers(ctx)
	if err != nil {
		return nil, err
	}
	dossiers = slices.Clone(dossiers)
	slices.SortFunc(dossiers, func(a, b domain.Dossier) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	roles := []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunCoordinator, domain.RunAuditor}
	gm := genome.New(nil)
	type briefKey struct {
		version string
		role    domain.RunRole
		tags    string
	}
	briefs := map[briefKey]genome.BriefContext{}
	results := map[domain.ID]itemResult{}
	var out []domain.RuleComparison
	for _, ch := range changes {
		end := ch.readAt(asOf)
		var enrolled []domain.Dossier
		for _, d := range dossiers {
			if d.PolicyPackVer == "" || d.CreatedAt.Before(ch.addedAt) || d.CreatedAt.After(end) {
				continue
			}
			tags := slices.Clone(d.Tags)
			slices.Sort(tags)
			for _, role := range roles {
				key := briefKey{d.PolicyPackVer, role, strings.Join(tags, ",")}
				bc, ok := briefs[key]
				if !ok {
					bc, _ = gm.BriefContext(ctx, r, d.PolicyPackVer, role, tags)
					briefs[key] = bc
				}
				if enrolledIn(bc, ch.id) {
					enrolled = append(enrolled, d)
					break
				}
			}
		}
		if !comparisonChanged(ch, enrolled, asOf, since, rows) {
			continue
		}
		with, without := &halfStats{}, &halfStats{}
		for _, d := range enrolled {
			half := without
			if genome.ChangeApplies(domain.RuleComparing, ch.id, d.ID) {
				half = with
			}
			half.items++
			if ch.older == nil && itemCutoff(d).After(end) {
				continue
			}
			result, seen := results[d.ID]
			if ch.older != nil || !seen {
				result, err = readItemResult(ctx, r, ch, d, end)
				if err != nil {
					return nil, err
				}
				if ch.older == nil {
					results[d.ID] = result
				}
			}
			half.results = append(half.results, result)
		}
		out = append(out, evaluateChange(ch, with, without, asOf))
	}
	return out, nil
}

func enrolledIn(bc genome.BriefContext, id domain.ID) bool {
	return slices.ContainsFunc(bc.GlobalRules, func(r domain.GlobalRule) bool { return r.ID == id && r.State == domain.RuleComparing }) ||
		slices.ContainsFunc(bc.AntiPatterns, func(r domain.AntiPattern) bool { return r.ID == id && r.State == domain.RuleComparing }) ||
		slices.ContainsFunc(bc.Lenses, func(r domain.Lens) bool { return r.ID == id && r.State == domain.RuleComparing })
}

func comparisonChanged(ch comparingChange, enrolled []domain.Dossier, at, since time.Time, rows []domain.AuditRow) bool {
	crossed := func(t time.Time) bool { return !t.IsZero() && t.After(since) && !t.After(at) }
	if since.IsZero() || at.Before(since) || crossed(ch.addedAt.Add(genome.RuleCompareWindow)) {
		return true
	}
	byID := make(map[domain.ID]time.Time, len(enrolled))
	for _, d := range enrolled {
		cutoff := itemCutoff(d)
		if crossed(d.CreatedAt) || ch.older == nil && crossed(cutoff) {
			return true
		}
		if ch.older != nil {
			cutoff = ch.readAt(at)
		}
		byID[d.ID] = cutoff
	}
	for _, row := range rows {
		switch row.Kind {
		case domain.EventPolicyPromoted, domain.EventPolicyRolledBack, domain.EventOKRPruned:
			return true
		case domain.EventDossierCreated, domain.EventDossierTransferred, domain.EventAlertOpened,
			domain.EventAlertResolved, domain.EventNodeRegistered, domain.EventNodeDeclarationChanged,
			domain.EventAskOpened, domain.EventAskRoutedToOwner:
			if ch.older == nil { // recipients of verdicts about shared changes
				return true
			}
		}
		if row.DossierID == nil {
			continue
		}
		cutoff, ok := byID[*row.DossierID]
		if !ok || row.At.After(cutoff) {
			continue
		}
		if ch.older == nil && !cutoff.After(at) ||
			ch.older != nil && (row.Kind == domain.EventDossierCreated || row.Kind == domain.EventRuleRepeated && row.EntityID == ch.older.ID) {
			return true
		}
	}
	return false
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

// readItemResult uses only the evidence observable by the item's cutoff.
func readItemResult(ctx context.Context, r store.Reader, ch comparingChange, d domain.Dossier, end time.Time) (itemResult, error) {
	if ch.older != nil {
		repeats, err := r.Audit(ctx, store.AuditFilter{DossierID: &d.ID, EntityID: &ch.older.ID,
			Kinds:  []domain.EventKind{domain.EventRuleRepeated},
			Window: domain.TimeRange{From: d.CreatedAt, To: end.Add(time.Microsecond)}})
		return itemResult{ignored: slices.ContainsFunc(repeats, func(ev domain.AuditRow) bool {
			return ev.Detail.ReasonCode == domain.RuleNotFollowed && !ev.At.After(end)
		})}, err
	}

	cutoff := itemCutoff(d)
	runs, err := r.Runs(ctx, &d.ID)
	if err != nil {
		return itemResult{}, err
	}
	passes, err := metrics.WorkerFirstPassFor(ctx, r, runs, d, cutoff)
	if err != nil {
		return itemResult{}, err
	}
	problem, err := postMergeProblem(ctx, r, d, cutoff)
	if err != nil {
		return itemResult{}, err
	}
	var first domain.Run
	var tokens *int64
	for _, run := range runs {
		if run.Kind.In(domain.KindShadow, domain.KindSample) {
			continue
		}
		if _, ok := passes[run.ID]; ok && (first.ID == "" || run.IntentRev < first.IntentRev) {
			first = run
		}
		if run.Tokens != nil && *run.Tokens >= 0 && run.EndedAt != nil && !run.EndedAt.After(cutoff) {
			if tokens == nil {
				tokens = new(int64)
			}
			*tokens += *run.Tokens
		}
	}
	res := itemResult{problem: problem}
	if first.ID != "" {
		res.firstPass, res.tokens = passes[first.ID], tokens
	}
	return res, nil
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
	nameConcurrent(changes)
	seen := make(map[domain.ID]bool, len(changes))
	for _, ch := range changes {
		seen[ch.id] = true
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

func nameConcurrent(changes []comparingChange) {
	for i := range changes {
		for _, other := range changes {
			if other.id != changes[i].id {
				changes[i].concurrent = append(changes[i].concurrent, other.id)
			}
		}
		slices.Sort(changes[i].concurrent)
	}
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

// postMergeProblem includes manual defects, reopens, and repeated post-merge check failures.
func postMergeProblem(ctx context.Context, r store.Reader, d domain.Dossier, cutoff time.Time) (bool, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{
		DossierID: &d.ID, Window: domain.TimeRange{From: d.CreatedAt, To: cutoff.Add(time.Microsecond)},
		Kinds: []domain.EventKind{domain.EventDefectReported, domain.EventDossierReopened, domain.EventRuleApplied},
	})
	if err != nil {
		return false, err
	}
	wakePrefix := string(domain.WakePostMergeFailure) + ":"
	for _, row := range rows {
		if !row.At.After(cutoff) && (row.Kind != domain.EventRuleApplied || strings.HasPrefix(row.Detail.ReasonCode, wakePrefix)) {
			return true, nil
		}
	}
	asks, err := r.Asks(ctx, &d.ID)
	return slices.ContainsFunc(asks, func(a domain.Ask) bool {
		return a.Is(domain.AboutRegression) && !a.OpenedAt.After(cutoff)
	}), err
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
