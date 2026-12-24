package kernel

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

// AttentionView lists everything waiting on the human in one stable order (K4): deadline first, then oldest.
func (s *service) AttentionView(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.AttentionView, error) {
	if !authenticated(actor) {
		return domain.AttentionView{}, ErrForbidden
	}
	if owner == "" {
		owner = actor.ID
	}
	at := utc(s.clock.Now())
	return read(ctx, s.db, func(r store.Reader) (domain.AttentionView, error) {
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return domain.AttentionView{}, err
		}
		asks, err := r.Asks(ctx, nil)
		if err != nil {
			return domain.AttentionView{}, err
		}
		if err := routeAsks(ctx, r, asks, at); err != nil {
			return domain.AttentionView{}, err
		}
		findings, err := r.AuditFindings(ctx, nil)
		if err != nil {
			return domain.AttentionView{}, err
		}
		krs, err := r.KeyResults(ctx)
		if err != nil {
			return domain.AttentionView{}, err
		}
		pools, err := r.Pools(ctx, nil)
		if err != nil {
			return domain.AttentionView{}, err
		}
		view := buildAttentionView(dossiers, krs, asks, findings, owner, at)
		view.Reminders = modelCostReminders(pools, at)
		costs := profileDeclaredCosts(pools)
		priced := 0
		for _, cost := range costs {
			if cost != nil {
				priced++
			}
		}
		if priced >= 2 {
			runs, err := r.Runs(ctx, nil)
			if err != nil {
				return domain.AttentionView{}, err
			}
			passes, err := metrics.WorkerFirstPass(ctx, r, runs, at)
			if err != nil {
				return domain.AttentionView{}, err
			}
			if reminder := cheaperProfileReminder(runs, indexDossiers(dossiers), passes, costs, at); reminder != "" {
				view.Reminders = append(view.Reminders, reminder)
			}
		}
		for i := range view.Items {
			it := &view.Items[i]
			if it.DossierID == "" {
				continue
			}
			f := &dossierFacts{}
			if f.probes, err = r.ProbeResults(ctx, it.DossierID); err != nil {
				return domain.AttentionView{}, err
			}
			if f.verdicts, err = r.Verdicts(ctx, it.DossierID); err != nil {
				return domain.AttentionView{}, err
			}
			it.Probes, it.Review = latestProbeRound(f.probes), latestReview(f)
			if it.Kind != domain.AttentionFinding && it.AskID == "" {
				it.Summary = confirmSummary(*it)
			}
		}
		return view, nil
	})
}

func buildAttentionView(dossiers []domain.Dossier, krs []domain.KeyResult, asks []domain.Ask, findings []domain.AuditFinding, owner domain.ID, at time.Time) domain.AttentionView {
	view := domain.AttentionView{ContractVersion: domain.ReadContractVersion, AsOf: at, Items: []domain.AttentionItem{},
		Owner: []domain.AttentionItem{}, L3: []domain.AttentionItem{}}
	byID := make(map[domain.ID]domain.Dossier, len(dossiers))
	items := map[domain.ID]*domain.AttentionItem{}
	item := func(d domain.Dossier, kind domain.AttentionKind) *domain.AttentionItem {
		if it := items[d.ID]; it != nil {
			return it
		}
		it := &domain.AttentionItem{Kind: kind, DossierID: d.ID, Handle: d.Handle.Handle, Title: d.DisplayTitle(), Options: []string{}, Since: d.LastEventAt}
		items[d.ID] = it
		return it
	}
	for _, d := range dossiers {
		byID[d.ID] = d
		if d.WaitingOn != domain.WaitHuman || d.State == domain.DossierCancelled || d.State == domain.DossierConfirmed {
			continue
		}
		if a := blockingAsk(asks, d.ID); a != nil && (a.SupervisorSince != nil || a.Addressee != owner) {
			continue
		}
		kind := domain.AttentionConfirm
		if d.State != domain.DossierDelivered {
			kind = domain.AttentionConflict
		}
		item(d, kind)
	}
	var fleet []*domain.AttentionItem
	for _, a := range asks {
		if a.Addressee != owner || a.State != domain.AskOpen || a.SupervisorSince != nil {
			continue
		}
		var it *domain.AttentionItem
		if len(a.DossierIDs) == 0 {
			it = &domain.AttentionItem{Kind: domain.AttentionAsk, Title: a.Question, Summary: a.Question, Options: []string{}}
			fleet = append(fleet, it)
		} else if d, ok := firstLive(byID, a.DossierIDs); ok {
			it = item(d, domain.AttentionAsk)
		} else if strings.HasPrefix(a.RootCauseKey, domain.WorkRequestBackAskPrefix) {
			it = &domain.AttentionItem{Kind: domain.AttentionAsk, Title: a.Question, Summary: a.Question, Options: []string{}}
			fleet = append(fleet, it)
		} else {
			continue
		}
		if it.AskID != "" && it.AskID < a.ID { // several asks on one item: the earliest id speaks
			continue
		}
		deadline := a.Deadline
		it.AskID, it.Question, it.Options, it.Since = a.ID, a.Question, slices.Clone(a.Options), a.OpenedAt
		it.AskKind, it.UniquelyHuman, it.OwnerReason = a.Kind, a.UniquelyHuman, a.OwnerReason
		if a.OwnerReason != "" {
			it.Kind = domain.AttentionAsk
		}
		it.Summary = a.Question
		if !deadline.IsZero() {
			it.Deadline = &deadline
		}
	}
	slices.SortFunc(findings, func(a, b domain.AuditFinding) int { return cmp.Compare(a.ID, b.ID) })
	for _, f := range findings {
		d, ok := byID[f.DossierID]
		if f.Addressee != owner || !f.ForSupervisor() || !ok || terminal(d.State) {
			continue
		}
		it := item(d, domain.AttentionFinding)
		if it.FindingID == "" {
			it.FindingID = f.ID
			if it.AskID == "" && it.Kind == domain.AttentionFinding {
				it.Summary = string(f.Severity) + " · " + firstSentence(f.RecommendedAction, summaryMax)
			}
			if it.Kind == domain.AttentionFinding {
				it.Since = f.CreatedAt
			}
		}
		it.OpenFindings++
	}
	for _, it := range items {
		view.Items = append(view.Items, *it)
	}
	for _, it := range fleet {
		view.Items = append(view.Items, *it)
	}
	for _, it := range krLandedItems(krs, dossiers) {
		view.Items = append(view.Items, it)
	}
	slices.SortFunc(view.Items, func(a, b domain.AttentionItem) int {
		return cmp.Or(deadlineCompare(a.Deadline, b.Deadline), a.Since.Compare(b.Since), naturalCompare(a.Handle, b.Handle),
			cmp.Compare(a.DossierID, b.DossierID), cmp.Compare(a.AskID, b.AskID))
	})
	for _, it := range view.Items {
		if it.NeedsOwner() {
			view.Owner = append(view.Owner, it)
		} else {
			view.L3 = append(view.L3, it)
		}
	}
	if len(view.Items) == 0 {
		view.Idle = &domain.AttentionIdle{}
		for _, d := range dossiers {
			if d.State == domain.DossierRunning {
				view.Idle.Running++
			}
		}
		view.Idle.LastLanded = lastLanded(dossiers, at)
	}
	return view
}

const landedWindow = 72 * time.Hour

// lastLanded is the dossier delivered or confirmed last in the whole space, or nil when none was within the window.
func lastLanded(dossiers []domain.Dossier, at time.Time) *domain.LandedRow {
	var last *domain.LandedRow
	for _, d := range dossiers {
		var when time.Time
		switch {
		case d.State == domain.DossierConfirmed && d.ConfirmedAt != nil:
			when = *d.ConfirmedAt
		case d.State == domain.DossierDelivered && d.Delivery != nil:
			when = d.Delivery.DeliveredAt
		default:
			continue
		}
		if when.Before(at.Add(-landedWindow)) || when.After(at) ||
			last != nil && cmp.Or(last.Since.Compare(when), cmp.Compare(d.ID, last.DossierID)) >= 0 {
			continue
		}
		last = &domain.LandedRow{DossierID: d.ID, Handle: d.Handle.Handle, Alias: d.Alias, Goal: d.Intent.Goal, Title: d.DisplayTitle(), State: d.State, WaitingOn: d.WaitingOn, Since: when, Owner: d.Owner}
	}
	return last
}

func terminal(s domain.DossierState) bool {
	return s == domain.DossierConfirmed || s == domain.DossierCancelled
}

// krWork tallies one Key Result's non-cancelled, non-folded items for krLandedItems.
type krWork struct {
	landed    int
	openOrRun int
	since     time.Time
}

// krLandedItems surfaces one entry per open, unpaused Key Result whose landed items (confirmed
// dossiers) cover it with nothing open, running, or delivered left (SPEC §2.6): work landed but
// nobody is asked to close the KR or add more, so it would otherwise look finished forever. A KR
// with no items at all does not qualify (it shows as no_work on the Board instead), and the entry
// disappears on its own once the KR is closed or paused, or a new item starts.
func krLandedItems(krs []domain.KeyResult, dossiers []domain.Dossier) []domain.AttentionItem {
	work := map[domain.ID]*krWork{}
	for _, d := range dossiers {
		if d.FoldedInto != nil || d.State == domain.DossierCancelled {
			continue
		}
		w := work[d.KRID]
		if w == nil {
			w = &krWork{}
			work[d.KRID] = w
		}
		switch d.State {
		case domain.DossierConfirmed:
			w.landed++
			if d.LastEventAt.After(w.since) {
				w.since = d.LastEventAt
			}
		case domain.DossierOpen, domain.DossierRunning, domain.DossierDelivered:
			w.openOrRun++
		}
	}
	var out []domain.AttentionItem
	for _, kr := range krs {
		w := work[kr.ID]
		if kr.ID == domain.UnfiledKR || kr.Closed || kr.Paused || w == nil || w.landed == 0 || w.openOrRun > 0 {
			continue
		}
		out = append(out, domain.AttentionItem{
			Kind:    domain.AttentionKRLanded,
			Handle:  kr.Handle.Handle,
			Title:   kr.Title,
			Summary: "KR has no remaining work: close it or add work",
			Options: []string{},
			Since:   w.since,
		})
	}
	return out
}

func modelCostReminders(pools []domain.PoolSnapshot, at time.Time) []string {
	var out []string
	for _, p := range pools {
		if p.Unavailable == poolRetired {
			continue
		}
		switch {
		case p.ModelCostsIncomplete():
			out = append(out, fmt.Sprintf("model costs incomplete on %s", p.ID))
		case p.DeclarationsAt != nil && at.Sub(*p.DeclarationsAt) > 30*24*time.Hour:
			out = append(out, fmt.Sprintf("model declarations are stale on %s", p.ID))
		}
	}
	slices.Sort(out)
	return out
}

func cheaperProfileReminder(runs []domain.Run, dossiers map[domain.ID]domain.Dossier, passes map[domain.ID]bool, costs map[ScorecardKey]*float64, at time.Time) string {
	type profile struct {
		key  ScorecardKey
		size domain.ComplexityTier
	}
	counts := make(map[profile]domain.MetricRatio)
	overall := make(map[ScorecardKey]domain.MetricRatio)
	runtimeTokens := make(map[string]int64)
	workerTokens := make(map[ScorecardKey]int64)
	since := at.Add(-7 * 24 * time.Hour)
	for _, run := range runs {
		if run.Role != domain.RunVerifier && run.Role != domain.RunMerge &&
			run.ShadowOfRunID == nil && run.ShadowProposalID == nil &&
			run.Tokens != nil && *run.Tokens >= 0 {
			when := run.QueuedAt
			if run.EndedAt != nil {
				when = *run.EndedAt
			}
			if !when.Before(since) && !when.After(at) {
				runtimeTokens[run.Runtime] += *run.Tokens
				if run.Role == domain.RunWorker && modelNameOf(run.Model) != "" {
					workerTokens[profileKey(run)] += *run.Tokens
				}
			}
		}
		passed, counted := passes[run.ID]
		if !counted {
			continue
		}
		key := profileKey(run)
		if costs[key] == nil {
			continue
		}
		all := overall[key]
		all.Denominator++
		if passed {
			all.Numerator++
		}
		overall[key] = all
		size := dossiers[*run.DossierID].ComplexityTier
		if size == nil {
			continue
		}
		p := profile{key, *size}
		count := counts[p]
		count.Denominator++
		if passed {
			count.Numerator++
		}
		counts[p] = count
	}
	var eligible []profile
	for p, count := range counts {
		if count.Denominator >= 20 {
			eligible = append(eligible, p)
		}
	}
	slices.SortFunc(eligible, func(a, b profile) int {
		return cmp.Or(cmp.Compare(a.size, b.size), cmp.Compare(*costs[a.key], *costs[b.key]), compareScorecardKeys(a.key, b.key))
	})
	name := func(k ScorecardKey) string {
		if k.Effort == "" {
			return k.Runtime + "/" + k.Model
		}
		return k.Runtime + "/" + k.Model + "@" + k.Effort
	}
	for i, cheap := range eligible {
		a := counts[cheap]
		for _, expensive := range eligible[i+1:] {
			if expensive.size != cheap.size {
				break
			}
			b := counts[expensive]
			c, e := *costs[cheap.key], *costs[expensive.key]
			if c < e && a.Numerator*b.Denominator >= b.Numerator*a.Denominator {
				return fmt.Sprintf("Consider %s for complexity %s (%.1f%% first pass, declared cost %g) over %s (%.1f%% first pass, declared cost %g)",
					name(cheap.key), cheap.size, 100*float64(a.Numerator)/float64(a.Denominator),
					c, name(expensive.key), 100*float64(b.Numerator)/float64(b.Denominator), e)
			}
		}
	}

	var byRuntime []ScorecardKey
	for key, count := range overall {
		if count.Denominator >= 20 {
			byRuntime = append(byRuntime, key)
		}
	}
	slices.SortFunc(byRuntime, func(a, b ScorecardKey) int {
		return cmp.Or(cmp.Compare(a.Runtime, b.Runtime), cmp.Compare(*costs[a], *costs[b]), compareScorecardKeys(a, b))
	})
	for i, cheap := range byRuntime {
		a := overall[cheap]
		for _, expensive := range byRuntime[i+1:] {
			if expensive.Runtime != cheap.Runtime {
				break
			}
			rtTotal := runtimeTokens[expensive.Runtime]
			used := workerTokens[expensive]
			if rtTotal <= 0 || used*2 <= rtTotal {
				continue
			}
			b := overall[expensive]
			c, e := *costs[cheap], *costs[expensive]
			if c < e && a.Numerator*b.Denominator >= b.Numerator*a.Denominator {
				return fmt.Sprintf("Consider %s (%.1f%% first pass, declared cost %g) over %s (%.1f%% of %s tokens in 7d, %.1f%% first pass, declared cost %g)",
					name(cheap), 100*float64(a.Numerator)/float64(a.Denominator), c,
					name(expensive), 100*float64(used)/float64(rtTotal), expensive.Runtime,
					100*float64(b.Numerator)/float64(b.Denominator), e)
			}
		}
	}
	return ""
}

func firstLive(byID map[domain.ID]domain.Dossier, ids []domain.ID) (domain.Dossier, bool) {
	for _, id := range ids {
		if d, ok := byID[id]; ok && !terminal(d.State) {
			return d, true
		}
	}
	return domain.Dossier{}, false
}

// deadlineCompare sorts earlier deadlines first and items without one last.
func deadlineCompare(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return a.Compare(*b)
}

// latestProbeRound counts passed probes among the results of the most recently recorded verifier run.
func latestProbeRound(probes []domain.ProbeResult) domain.MetricRatio {
	var ratio domain.MetricRatio
	if len(probes) == 0 {
		return ratio
	}
	latest := slices.MaxFunc(probes, func(a, b domain.ProbeResult) int {
		return cmp.Or(a.RecordedAt.Compare(b.RecordedAt), cmp.Compare(a.ID, b.ID))
	})
	for _, p := range probes {
		if p.RunID == latest.RunID {
			ratio.Denominator++
			if p.Result == domain.VerificationPass {
				ratio.Numerator++
			}
		}
	}
	return ratio
}

func latestReview(f *dossierFacts) string {
	if vs := verdictsBy(f, false); len(vs) > 0 {
		if last := vs[len(vs)-1]; last.Repair == nil {
			return string(last.Decision)
		}
		return "repaired by the reviewer"
	}
	return ""
}

const summaryMax = 160

// firstSentence is the text up to its first sentence end, clipped to n runes.
func firstSentence(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	for i, r := range text {
		if (r == '.' || r == '!' || r == '?') && (i+1 == len(text) || text[i+1] == ' ') {
			text = text[:i+1]
			break
		}
	}
	return domain.Clip(text, n)
}

func confirmSummary(it domain.AttentionItem) string {
	probes, review := "probes —", it.Review
	if it.Probes.Denominator > 0 {
		probes = fmt.Sprintf("probes %d/%d", it.Probes.Numerator, it.Probes.Denominator)
	}
	if review == "" {
		review = "none"
	}
	return fmt.Sprintf("%s · review %s · audit %d open", probes, review, it.OpenFindings)
}
