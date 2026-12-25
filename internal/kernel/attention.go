package kernel

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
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
		if reminder := cheaperProfileReminder(w, profileDeclaredCosts(pools)); reminder != "" {
			view.Reminders = append(view.Reminders, reminder)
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

// itemCost is what the worker and reviewer runs of one item cost under one policy version.
type itemCost struct {
	policy   string
	millions float64 // tokens in millions times the declared cost of each run's profile
	unusable bool    // a run without tokens or declared cost, or under another policy version
}

func itemCosts(runs []domain.Run, declared map[ScorecardKey]*float64) map[domain.ID]itemCost {
	costs := make(map[domain.ID]itemCost)
	for _, run := range runs {
		if run.Kind != domain.KindItem || run.Role != domain.RunWorker && run.Role != domain.RunReviewer ||
			run.LeasedAt == nil && run.Tokens == nil { // never started
			continue
		}
		c, seen := costs[*run.DossierID]
		if !seen {
			c.policy = run.PolicyPackVer
		}
		price := declared[profileKey(run)]
		if price == nil || run.Tokens == nil || *run.Tokens < 0 || run.PolicyPackVer != c.policy {
			c.unusable = true
		} else {
			c.millions += float64(*run.Tokens) / 1e6 * *price
		}
		costs[*run.DossierID] = c
	}
	return costs
}

// cheaperProfileReminder names the pair of worker profiles with the largest difference between their
// median costs of a confirmed item (SPEC §4.3).
func cheaperProfileReminder(w workFacts, declared map[ScorecardKey]*float64) string {
	const minItems = 20
	type profile struct {
		key  ScorecardKey
		size domain.ComplexityTier
	}
	workers := make(map[domain.ID]domain.Run)
	for _, run := range w.runs {
		if run.Role == domain.RunWorker && run.Kind == domain.KindItem {
			workers[run.ID] = run
		}
	}
	costs := itemCosts(w.runs, declared)
	samples := make(map[profile]map[string][]float64) // by policy version
	newest := make(map[string]time.Time)              // an item pins the version in force when it is created
	counted := make(map[domain.ID]bool)
	for _, row := range w.rows {
		if row.Detail.ReasonCode != "run_receipt" || len(row.Detail.RelatedIDs) == 0 {
			continue
		}
		run, ok := workers[row.Detail.RelatedIDs[0]]
		if !ok || counted[*run.DossierID] {
			continue
		}
		counted[*run.DossierID] = true
		d, cost := w.byID[*run.DossierID], costs[*run.DossierID]
		if d.State != domain.DossierConfirmed || d.ComplexityTier == nil || cost.unusable {
			continue
		}
		p := profile{profileKey(run), *d.ComplexityTier}
		if samples[p] == nil {
			samples[p] = make(map[string][]float64)
		}
		samples[p][cost.policy] = append(samples[p][cost.policy], cost.millions)
		if at, ok := newest[cost.policy]; !ok || d.CreatedAt.After(at) {
			newest[cost.policy] = d.CreatedAt
		}
	}
	profiles := slices.SortedFunc(maps.Keys(samples), func(a, b profile) int {
		return cmp.Or(cmp.Compare(a.size, b.size), compareScorecardKeys(a.key, b.key))
	})
	versions := slices.SortedFunc(maps.Keys(newest), func(a, b string) int {
		return cmp.Or(newest[b].Compare(newest[a]), cmp.Compare(b, a))
	})
	name := func(k ScorecardKey) string {
		if k.Effort == "" {
			return k.Runtime + "/" + k.Model
		}
		return k.Runtime + "/" + k.Model + "@" + k.Effort
	}
	reminder, saving := "", 0.0
	for _, cheap := range profiles {
		for _, dear := range profiles {
			if cheap.size != dear.size || cheap.key == dear.key {
				continue
			}
			i := slices.IndexFunc(versions, func(v string) bool {
				return len(samples[cheap][v]) >= minItems && len(samples[dear][v]) >= minItems
			})
			if i < 0 {
				continue
			}
			a, b := samples[cheap][versions[i]], samples[dear][versions[i]]
			if low, high := median(a), median(b); high-low > saving {
				saving = high - low
				reminder = fmt.Sprintf("Consider %s for complexity %s (median cost %.4g, %d items) over %s (median cost %.4g, %d items); cost is million tokens times declared cost, rework and review included, under %s",
					name(cheap.key), cheap.size, low, len(a), name(dear.key), high, len(b), versions[i])
			}
		}
	}
	return reminder
}
