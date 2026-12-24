package kernel

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

// AttentionView splits what waits for a member between the person and their supervisor (SPEC §7.4).
func (s *service) AttentionView(ctx context.Context, actor domain.Principal, owner domain.ID) (domain.AttentionView, error) {
	if !authenticated(actor) {
		return domain.AttentionView{}, ErrForbidden
	}
	at := utc(s.clock.Now())
	view, err := read(ctx, s.cfg.ReadDB, func(r store.Reader) (domain.AttentionView, error) {
		w, err := s.readWork(ctx, r, at)
		if err != nil {
			return domain.AttentionView{}, err
		}
		pools, err := r.Pools(ctx, nil)
		if err != nil {
			return domain.AttentionView{}, err
		}
		view := buildAttentionView(w, cmp.Or(owner, actor.ID))
		view.Reminders = modelCostReminders(pools, at)
		costs := profileDeclaredCosts(pools)
		priced := 0
		for _, cost := range costs {
			if cost != nil {
				priced++
			}
		}
		if priced >= 2 {
			passes, err := metrics.WorkerFirstPass(ctx, r, w.runs, at)
			if err != nil {
				return domain.AttentionView{}, err
			}
			if reminder := cheaperProfileReminder(w.runs, w.byID, passes, costs, at); reminder != "" {
				view.Reminders = append(view.Reminders, reminder)
			}
		}
		return view, nil
	})
	s.explain(ctx, view.Owner)
	s.explain(ctx, view.L3)
	return view, err
}

func buildAttentionView(w workFacts, member domain.ID) domain.AttentionView {
	view := domain.AttentionView{ContractVersion: domain.ReadContractVersion, AsOf: w.asOf,
		Owner: []domain.StatusLine{}, L3: []domain.StatusLine{}}
	for _, line := range waitsForMember(statusLines(w, member), member) {
		if line.Ask == nil && line.OwnerReason != "" || line.Ask != nil && line.Ask.NeedsPerson() {
			view.Owner = append(view.Owner, line)
		} else {
			view.L3 = append(view.L3, line)
		}
	}
	if len(view.Owner)+len(view.L3) == 0 {
		view.Idle = &domain.AttentionIdle{LastLanded: lastLanded(w.dossiers, w.asOf)}
		for _, d := range w.dossiers {
			if d.State == domain.DossierRunning {
				view.Idle.Running++
			}
		}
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
		last = &domain.LandedRow{DossierID: d.ID, Handle: d.Handle.Handle, Goal: d.Intent.Goal, Title: d.DisplayTitle(), State: d.State, WaitingOn: d.WaitingOn, Since: when, Owner: d.Owner}
	}
	return last
}

func terminal(s domain.DossierState) bool {
	return s == domain.DossierConfirmed || s == domain.DossierCancelled
}

// krWork tallies one Key Result's non-cancelled, non-folded items for krLandedLines.
type krWork struct {
	landed    int
	openOrRun int
	since     time.Time
}

// krLandedLines gives one line to each open, unpaused Key Result whose landed items (confirmed
// dossiers) cover it with nothing open, running, or delivered left (SPEC §2.6): work landed but
// nobody is asked to close the KR or add more, so it would otherwise look finished forever. A KR
// with no items at all does not qualify (it shows as no_work on the Board instead), and the line
// disappears on its own once the KR is closed or paused, or a new item starts.
func krLandedLines(krs []domain.KeyResult, dossiers []domain.Dossier) []*domain.StatusLine {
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
	var out []*domain.StatusLine
	for _, kr := range krs {
		w := work[kr.ID]
		if kr.ID == domain.UnfiledKR || kr.Closed || kr.Paused || w == nil || w.landed == 0 || w.openOrRun > 0 {
			continue
		}
		out = append(out, &domain.StatusLine{Group: domain.StatusNeedsYou, Ref: kr.ID, Handle: kr.Handle.Handle, Title: kr.Title,
			Member: kr.Owner, Why: "kr_landed", Next: "close", Since: w.since})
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
			run.Kind != domain.KindShadow &&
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
