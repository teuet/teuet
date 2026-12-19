package kernel

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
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
	return read(ctx, s.viewDB(), func(r store.Reader) (domain.AttentionView, error) {
		dossiers, err := r.Dossiers(ctx)
		if err != nil {
			return domain.AttentionView{}, err
		}
		asks, err := r.Asks(ctx, nil)
		if err != nil {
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
		view.Reminders = modelCostReminders(pools)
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
		kind := domain.AttentionConfirm
		if d.State != domain.DossierDelivered {
			kind = domain.AttentionConflict
		}
		item(d, kind)
	}
	var fleet []*domain.AttentionItem
	for _, a := range asks {
		if a.Addressee != owner || a.State != domain.AskOpen {
			continue
		}
		var it *domain.AttentionItem
		if len(a.DossierIDs) == 0 {
			it = &domain.AttentionItem{Kind: domain.AttentionAsk, Title: a.Question, Summary: a.Question, Options: []string{}}
			fleet = append(fleet, it)
		} else if d, ok := firstLive(byID, a.DossierIDs); ok {
			it = item(d, domain.AttentionAsk)
		} else {
			continue
		}
		if it.AskID != "" && it.AskID < a.ID { // several asks on one item: the earliest id speaks
			continue
		}
		deadline := a.Deadline
		it.AskID, it.Question, it.Options, it.Since = a.ID, a.Question, slices.Clone(a.Options), a.OpenedAt
		it.AskKind, it.UniquelyHuman = a.Kind, a.UniquelyHuman
		it.Summary = a.Question
		if !deadline.IsZero() {
			it.Deadline = &deadline
		}
	}
	slices.SortFunc(findings, func(a, b domain.AuditFinding) int { return cmp.Compare(a.ID, b.ID) })
	for _, f := range findings {
		d, ok := byID[f.DossierID]
		if f.Addressee != owner || f.State != domain.FindingOpen || !ok || terminal(d.State) {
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
		if landed := recentlyDelivered(dossiers, at); len(landed) > 0 {
			view.Idle.LastLanded = &landed[0]
		}
	}
	return view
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
		if kr.Closed || kr.Paused || w == nil || w.landed == 0 || w.openOrRun > 0 {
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

// modelCostReminders lists, in pool-ID order, one reminder per pool whose owner declared a cost
// (SPEC §4.3) for some but not all of its models: half a declaration, which selectModels can't
// use for a cost comparison and L0 never fetches a price to complete on the owner's behalf.
func modelCostReminders(pools []domain.PoolSnapshot) []string {
	var out []string
	for _, p := range pools {
		if p.ModelCostsIncomplete() {
			out = append(out, fmt.Sprintf("model costs incomplete on %s", p.ID))
		}
	}
	slices.Sort(out)
	return out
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
		return string(vs[len(vs)-1].Decision)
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
