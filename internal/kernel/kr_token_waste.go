package kernel

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/audit"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/metrics"
	"github.com/teuet/teuet/internal/store"
)

const (
	krWasteRoot     = metrics.TokenWasteKRRoot
	krWasteWindow   = 7 * 24 * time.Hour
	krWasteMultiple = 3
)

var numberPrefix = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?`)

func goalNumber(value string) float64 {
	n, err := strconv.ParseFloat(numberPrefix.FindString(strings.TrimSpace(value)), 64)
	if err != nil {
		return math.NaN()
	}
	return n
}

func krValueStatus(kr domain.KeyResult, reported, cutoff time.Time) string {
	switch {
	case kr.TargetValue == "" && kr.CurrentValue == "":
		return ""
	case kr.TargetValue == "" || kr.CurrentValue == "":
		return "missing"
	case math.IsNaN(goalNumber(kr.TargetValue)) || math.IsNaN(goalNumber(kr.CurrentValue)):
		return "non-numeric"
	case reported.IsZero():
		return "undated"
	case reported.Before(cutoff):
		return "stale"
	default:
		return ""
	}
}

func krValueEvents(ctx context.Context, r store.Reader, ids []domain.ID) ([]domain.AuditRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return r.Audit(ctx, store.AuditFilter{EntityIDs: ids, Kinds: []domain.EventKind{
		domain.EventOKREntered, domain.EventOKREdited,
	}})
}

type krImprovement struct {
	at       time.Time
	distance float64
}

type krProgressHistory struct {
	current, target string
	reported        time.Time
	steps           []krImprovement
	misses          int
}

func (h *krProgressHistory) report(row domain.AuditRow) {
	target, targetEdited := changeString(row, "target_value")
	current, reported := changeString(row, "current_value")
	if !targetEdited && !reported {
		return
	}
	if reported {
		h.current, h.reported = current, row.At
	}
	targetChanged := targetEdited && goalNumber(target) != goalNumber(h.target)
	if targetEdited {
		h.target = target
	}
	if targetChanged {
		h.steps, h.misses = nil, 0
	}
	distance := math.Abs(goalNumber(h.current) - goalNumber(h.target))
	if math.IsNaN(distance) || math.IsInf(distance, 0) {
		return
	}
	if len(h.steps) == 0 || distance < h.steps[len(h.steps)-1].distance {
		h.steps = append(h.steps, krImprovement{row.At, distance})
		h.misses = 0
	} else if reported {
		h.misses++
	}
}

type krSpend struct {
	at     time.Time
	tokens int64
}

// krSpending assigns recorded usage to the item's key result at the time of the charge.
// A move neither brings prior spending along nor erases it from the old key result.
func (c command) krSpending(dossiers []domain.Dossier, from time.Time) (map[domain.ID][]krSpend, error) {
	runs, err := c.tx.TokenWasteRuns(c.ctx, from, c.at, c.at)
	if err != nil {
		return nil, err
	}
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{
		Kinds:  []domain.EventKind{domain.EventDossierMoved, domain.EventHostedTokenUsage},
		Window: domain.TimeRange{From: from, To: c.at.Add(time.Microsecond)},
	})
	if err != nil {
		return nil, err
	}
	current := map[domain.ID]domain.ID{}
	for _, d := range dossiers {
		current[d.ID] = d.KRID
	}
	moves := map[domain.ID][]domain.AuditRow{}
	for _, row := range rows {
		if row.Kind == domain.EventDossierMoved && len(row.Detail.RelatedIDs) == 2 {
			moves[row.EntityID] = append(moves[row.EntityID], row)
		}
	}
	spending := map[domain.ID][]krSpend{}
	add := func(item domain.ID, at time.Time, tokens int64) {
		kr := current[item]
		for _, move := range moves[item] {
			if move.At.After(at) {
				kr = move.Detail.RelatedIDs[0]
				break
			}
			kr = move.Detail.RelatedIDs[1]
		}
		if kr != "" && tokens > 0 {
			spending[kr] = append(spending[kr], krSpend{at, tokens})
		}
	}
	for _, r := range runs {
		if r.DossierID != nil && r.LeasedAt != nil && r.EndedAt != nil && r.Tokens != nil && !r.Kind.In(domain.KindShadow, domain.KindSample) {
			add(*r.DossierID, *r.EndedAt, *r.Tokens)
		}
	}
	for _, row := range rows {
		if up := row.Detail.TokenIncrease; row.Kind == domain.EventHostedTokenUsage && up != nil && up.Tokens != nil {
			add(up.Item, row.At, *up.Tokens)
		}
	}
	for _, charges := range spending {
		slices.SortFunc(charges, func(a, b krSpend) int { return a.at.Compare(b.at) })
		for i := 1; i < len(charges); i++ {
			charges[i].tokens += charges[i-1].tokens
		}
	}
	return spending, nil
}

func tokensThrough(charges []krSpend, at time.Time) int64 {
	i := sort.Search(len(charges), func(i int) bool { return charges[i].at.After(at) })
	if i == 0 {
		return 0
	}
	return charges[i-1].tokens
}

func krStepPrice(steps []krImprovement, charges []krSpend, cutoff time.Time) float64 {
	var prices []float64
	for i := 1; i < len(steps); i++ {
		before, after := steps[i-1], steps[i]
		if after.at.Before(cutoff) {
			continue
		}
		if tokens := tokensThrough(charges, after.at) - tokensThrough(charges, before.at); tokens > 0 {
			prices = append(prices, float64(tokens)/(before.distance-after.distance))
		}
	}
	if len(prices) < audit.TokenWasteMinSample {
		return 0
	}
	slices.Sort(prices)
	return prices[(len(prices)-1)/2]/2 + prices[len(prices)/2]/2
}

func krWasteOwner(kr domain.KeyResult, items []domain.Dossier) domain.ID {
	if kr.Owner != "" {
		return kr.Owner
	}
	i := slices.IndexFunc(items, func(d domain.Dossier) bool { return d.Owner != "" })
	if i < 0 {
		return ""
	}
	fallback := items[i].Owner
	if slices.ContainsFunc(items, func(d domain.Dossier) bool { return d.Owner == kr.CreatedBy.ID }) {
		fallback = kr.CreatedBy.ID
	}
	return krOwner(fallback, items)
}

func (c command) krWasteAlerts(open []domain.Alert) ([]domain.Alert, error) {
	krs, err := c.tx.KeyResults(c.ctx)
	if err != nil {
		return nil, err
	}
	krs = slices.DeleteFunc(krs, func(kr domain.KeyResult) bool {
		return kr.Closed || kr.TargetValue == "" || kr.CurrentValue == "" ||
			math.IsNaN(goalNumber(kr.TargetValue)) || math.IsNaN(goalNumber(kr.CurrentValue))
	})
	var ids []domain.ID
	for _, kr := range krs {
		ids = append(ids, kr.ID)
	}
	rows, err := krValueEvents(c.ctx, c.tx, ids)
	if err != nil {
		return nil, err
	}
	histories := map[domain.ID]*krProgressHistory{}
	for _, row := range rows {
		if row.EntityKind == domain.EntityKeyResult && !row.At.After(c.at) {
			if histories[row.EntityID] == nil {
				histories[row.EntityID] = &krProgressHistory{}
			}
			histories[row.EntityID].report(row)
		}
	}
	cutoff, from := c.at.Add(-krWasteWindow), c.at
	krs = slices.DeleteFunc(krs, func(kr domain.KeyResult) bool {
		h := histories[kr.ID]
		if h == nil || h.current != kr.CurrentValue || h.target != kr.TargetValue ||
			h.reported.Before(cutoff) || h.misses < 2 || len(h.steps) <= audit.TokenWasteMinSample {
			return true
		}
		i := sort.Search(len(h.steps), func(i int) bool { return !h.steps[i].at.Before(cutoff) })
		h.steps = h.steps[max(0, i-1):]
		if h.steps[0].at.Before(from) {
			from = h.steps[0].at
		}
		return false
	})
	if len(krs) == 0 {
		return nil, nil
	}
	dossiers, err := c.tx.Dossiers(c.ctx)
	if err != nil {
		return nil, err
	}
	spending, err := c.krSpending(dossiers, from)
	if err != nil {
		return nil, err
	}
	latest, err := c.tx.LatestAlertsByRoot(c.ctx, krWasteRoot)
	if err != nil {
		return nil, err
	}
	byRoot := map[string]domain.Alert{}
	for _, a := range slices.Concat(latest, open) {
		byRoot[a.RootCauseKey] = a
	}
	items := map[domain.ID][]domain.Dossier{}
	for _, d := range dossiers {
		items[d.KRID] = append(items[d.KRID], d)
	}
	remaining := remainingByKR(dossiers)
	var desired []domain.Alert
	for _, kr := range krs {
		h, charges := histories[kr.ID], spending[kr.ID]
		since := h.steps[len(h.steps)-1].at
		start := tokensThrough(charges, since)
		spent, price := tokensThrough(charges, c.at)-start, krStepPrice(h.steps, charges, cutoff)
		if price == 0 || float64(spent) <= krWasteMultiple*price {
			continue
		}
		root := krWasteRoot + string(kr.ID)
		current := byRoot[root]
		owner := cmp.Or(krWasteOwner(kr, remaining[kr.ID]), krWasteOwner(kr, items[kr.ID]))
		if owner == "" {
			continue
		}
		if current.ID != "" && !since.After(current.OpenedAt) {
			if current.State == domain.AlertOpen {
				current.Addressee = owner
				desired = append(desired, current)
				continue
			}
			atQuestion := tokensThrough(charges, current.OpenedAt) - start
			if spent-atQuestion < atQuestion {
				continue
			}
		} else if current.State == domain.AlertOpen {
			if err := audit.ResolveAlert(c.ctx, c.tx, c.s.ids, l0, current, c.at, "progress"); err != nil {
				return nil, err
			}
		}
		var itemIDs []domain.ID
		for _, d := range items[kr.ID] {
			itemIDs = append(itemIDs, d.ID)
		}
		desired = append(desired, domain.Alert{Kind: domain.AlertTokenWaste, RootCauseKey: root,
			Addressee: owner, Tier: domain.InboxP1, DossierIDs: itemIDs,
			Message: fmt.Sprintf("%s current value %q, target %q. No progress since %s. Spent %d tokens. The usual price is %.4g tokens per unit gained. Is the spend still justified?",
				cmp.Or(kr.Handle.Handle, string(kr.ID)), kr.CurrentValue, kr.TargetValue, since.Format(time.RFC3339), spent, price)})
	}
	return desired, nil
}
