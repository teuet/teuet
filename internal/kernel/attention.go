package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/dispatch"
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
		w, err := s.readLiveWork(ctx, r, at, nil)
		if err != nil {
			return domain.AttentionView{}, err
		}
		pools, err := r.Pools(ctx, nil)
		if err != nil {
			return domain.AttentionView{}, err
		}
		member := cmp.Or(owner, actor.ID)
		view := buildAttentionView(w, member)
		if view.Idle != nil {
			d, err := r.LastConfirmed(ctx, at.Add(-landedWindow), at)
			if err != nil {
				return view, err
			}
			view.Idle.LastLanded = lastLanded(append(w.dossiers, d), at)
		}
		view.Reminders = modelCostReminders(pools, at)
		stuck, err := s.stuckRuntimeReminders(ctx, r, w, pools, member)
		if err != nil {
			return domain.AttentionView{}, err
		}
		view.Reminders = append(view.Reminders, stuck...)
		items, err := r.ProfileDossiers(ctx)
		if err != nil {
			return view, err
		}
		runs, delivered, err := s.runHistory.read(ctx, r)
		if err != nil {
			return domain.AttentionView{}, err
		}
		if reminder := cheaperProfileReminder(items, runs, delivered, metrics.ModelPrices(pools)); reminder != "" {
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
		if line.Group == domain.StatusNeedsYou {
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

// krLandedLines gives one line to each open, unpaused Key Result of member with confirmed items and
// none left to do (SPEC §2.6): it is to be closed or gets more work, or has none until its due date.
// A KR without confirmed items shows only the wait for a future date, and the line
// disappears on its own once the KR is closed or paused, or a new item starts.
func krLandedLines(facts workFacts, member domain.ID) []*domain.StatusLine {
	landed := maps.Clone(facts.landed)
	if landed == nil {
		landed = map[domain.ID]time.Time{}
	}
	open := map[domain.ID]bool{}
	for _, d := range facts.dossiers {
		if isRemainingDossier(d) {
			open[d.KRID] = true
		} else if d.FoldedInto == nil && d.State == domain.DossierConfirmed && d.LastEventAt.After(landed[d.KRID]) {
			landed[d.KRID] = d.LastEventAt
		}
	}
	var out []*domain.StatusLine
	for _, kr := range facts.krs {
		since, ok := landed[kr.ID]
		idle := kr.Deadline != nil && !kr.Deadline.Overdue
		if kr.ID == domain.UnfiledKR || kr.Closed || kr.Paused || open[kr.ID] || !ok && !idle {
			continue
		}
		line := &domain.StatusLine{Group: domain.StatusNeedsYou, Ref: kr.ID, Handle: kr.Handle.Handle, Title: kr.Title,
			Member: goalPerson(kr, facts.members), Why: "kr_landed", Next: "close", Since: cmp.Or(since, kr.CreatedAt)}
		if line.Member != "" {
			line.Group = domain.StatusSupervisor
			if line.Member != member {
				continue
			}
		}
		if idle {
			line.Group, line.Member, line.Why, line.Next, line.Deadline = domain.StatusWaiting, "", "kr_idle", "", kr.Deadline
		}
		out = append(out, line)
	}
	return out
}

// goalPerson is the person a Key Result without work belongs to: its owner, else the member who
// created it, else nobody. Only their supervisor may close it (SPEC §2.6.1).
func goalPerson(kr domain.KeyResult, members []domain.TeamMember) domain.ID {
	if kr.Owner == "" && slices.ContainsFunc(members, func(m domain.TeamMember) bool { return m.ID == kr.CreatedBy.ID }) {
		return kr.CreatedBy.ID
	}
	return kr.Owner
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

// stuckRuntimeReminders gives one line to each runtime without quota that the supervisor of member
// restricted unfinished items to while another runtime could take them (SPEC §4.3).
func (s *service) stuckRuntimeReminders(ctx context.Context, r store.Reader, w workFacts, pools []domain.PoolSnapshot, member domain.ID) ([]string, error) {
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	retired, err := retiredNodes(ctx, r)
	if err != nil {
		return nil, err
	}
	pools = s.cfg.Broker.Snapshot(activeNodePools(pools, retired), w.asOf)
	probes, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventPoolProbeRecorded, domain.EventPoolCircuitClosed}})
	if err != nil {
		return nil, err
	}
	quotaFailures := map[domain.ID]bool{}
	for _, row := range probes {
		// Bookkeeping and probes with no new diagnosis leave the circuit's cause in place.
		if row.Kind == domain.EventPoolCircuitClosed {
			delete(quotaFailures, row.EntityID)
		} else if row.Detail.ReasonCode != "" {
			quotaFailures[row.EntityID] = broker.IsQuotaClass(row.Detail.ReasonCode)
		}
	}
	working := map[domain.ID]bool{}
	for _, run := range w.runs {
		if run.DossierID != nil && run.Role == domain.RunWorker && run.EndedAt == nil && run.LeaseEpoch > 0 {
			working[*run.DossierID] = true
		}
	}
	commands := map[string][]string{}
	for _, d := range w.dossiers {
		if d.Owner != member || d.FoldedInto != nil || working[d.ID] || !dispatch.WorkerStateReady(d) {
			continue
		}
		runtime, rest := dispatch.StuckRuntime(d, nodes, pools, w.runs, quotaFailures, w.asOf)
		if runtime == "" {
			continue
		}
		if ours, err := routedBySupervisor(ctx, r, w.rows, d); err != nil {
			return nil, err
		} else if !ours {
			continue
		}
		commands[runtime] = append(commands[runtime], fmt.Sprintf("teuet route %s %s",
			cmp.Or(d.Handle.Handle, string(d.ID)), cmp.Or(strings.Join(rest, " "), "none")))
	}
	var out []string
	for _, runtime := range slices.Sorted(maps.Keys(commands)) {
		out = append(out, fmt.Sprintf("%s has no quota and another runtime could take the items restricted to it (%d): %s",
			runtime, len(commands[runtime]), strings.Join(commands[runtime], "; ")))
	}
	return out, nil
}

// routedBySupervisor reports whether the events of d show that its supervisor wrote every present
// routing entry except preferences, and no person wrote or repeated one, even through a relay.
func routedBySupervisor(ctx context.Context, r store.Reader, rows []domain.AuditRow, d domain.Dossier) (bool, error) {
	steers, err := r.Steers(ctx, d.ID)
	if err != nil {
		return false, err
	}
	supervisor := func(row domain.AuditRow) bool {
		return row.Detail.BySupervisor || row.Actor.Kind == domain.PrincipalL3 && !slices.ContainsFunc(steers, func(st domain.Steer) bool {
			return st.OnBehalfOf != nil && slices.Contains(row.Detail.RelatedIDs, st.ID)
		})
	}
	ours := make(map[string]bool)
	for _, row := range rows {
		if row.DossierID == nil || *row.DossierID != d.ID {
			continue
		}
		if row.Kind == domain.EventDossierCreated {
			for _, entry := range d.RequiredCapabilities {
				ours[entry] = supervisor(row)
			}
		}
		for _, change := range row.Detail.Changes {
			if change.Field != "required_capabilities" {
				continue
			}
			var before, after []string
			if json.Unmarshal(change.Before, &before) != nil || json.Unmarshal(change.After, &after) != nil {
				return false, nil
			}
			for _, entry := range after {
				ours[entry] = supervisor(row) && (ours[entry] || !slices.Contains(before, entry))
			}
		}
	}
	return !slices.ContainsFunc(d.RequiredCapabilities, func(entry string) bool {
		return !strings.HasPrefix(entry, "prefer:") && !ours[entry]
	}), nil
}

// itemCost is what the worker and reviewer runs of one item cost under one policy version.
type itemCost struct {
	policy    string
	usd       float64
	estimated bool
	note      string
	unusable  bool
}

func itemCosts(runs []domain.Run, prices metrics.Prices) map[domain.ID]itemCost {
	costs := make(map[domain.ID]itemCost)
	for _, run := range runs {
		if run.Kind != domain.KindItem || run.Role != domain.RunWorker && run.Role != domain.RunReviewer ||
			run.LeasedAt == nil && run.Tokens == nil && run.TokenParts == (domain.TokenParts{}) && run.Cost == nil { // never started
			continue
		}
		c, seen := costs[*run.DossierID]
		if !seen {
			c.policy = run.PolicyPackVer
		}
		amount := prices.RunAmount(run)
		if amount.Value == nil || run.PolicyPackVer != c.policy {
			c.unusable = true
		} else {
			c.usd += *amount.Value
			c.estimated = c.estimated || *amount.Basis == domain.BasisEstimated
			c.note = cmp.Or(c.note, amount.Note)
		}
		costs[*run.DossierID] = c
	}
	return costs
}

// cheaperProfileReminder names the pair of worker profiles with the largest difference between their
// median costs of a confirmed item (SPEC §4.3). delivered lists the runs that made a delivery, oldest first.
func cheaperProfileReminder(dossiers map[domain.ID]domain.Dossier, runs []domain.Run, delivered []domain.ID, prices metrics.Prices) string {
	const minItems = 20
	type profile struct {
		key  ScorecardKey
		size domain.ComplexityTier
	}
	workers := make(map[domain.ID]*domain.Run)
	for i := range runs {
		run := &runs[i]
		if run.Role == domain.RunWorker && run.Kind == domain.KindItem {
			workers[run.ID] = run
		}
	}
	costs := itemCosts(runs, prices)
	type sample struct {
		amounts   []float64
		estimated bool
		note      string
	}
	samples := make(map[profile]map[string]sample) // by policy version
	newest := make(map[string]time.Time)           // an item pins the version in force when it is created
	counted := make(map[domain.ID]bool)
	for _, id := range delivered {
		run, ok := workers[id]
		if !ok || counted[*run.DossierID] {
			continue
		}
		counted[*run.DossierID] = true
		d := dossiers[*run.DossierID]
		cost, ok := costs[*run.DossierID]
		if d.State != domain.DossierConfirmed || d.ComplexityTier == nil || !ok || cost.unusable {
			continue
		}
		p := profile{profileKey(*run), *d.ComplexityTier}
		if samples[p] == nil {
			samples[p] = make(map[string]sample)
		}
		s := samples[p][cost.policy]
		s.amounts = append(s.amounts, cost.usd)
		s.estimated = s.estimated || cost.estimated
		s.note = cmp.Or(s.note, cost.note)
		samples[p][cost.policy] = s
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
				return len(samples[cheap][v].amounts) >= minItems && len(samples[dear][v].amounts) >= minItems
			})
			if i < 0 {
				continue
			}
			a, b := samples[cheap][versions[i]], samples[dear][versions[i]]
			if low, high := median(a.amounts), median(b.amounts); high-low > saving {
				saving = high - low
				basis := "measured"
				if a.estimated || b.estimated {
					basis = "estimated"
				}
				if cmp.Or(a.note, b.note) == domain.NoteCacheWritesAsInput {
					basis += " with cache writes priced as input"
				}
				reminder = fmt.Sprintf("Consider %s for complexity %s (median cost $%.4g, %d items) over %s (median cost $%.4g, %d items). Costs are %s and include rework and review under %s.",
					name(cheap.key), cheap.size, low, len(a.amounts), name(dear.key), high, len(b.amounts), basis, versions[i])
			}
		}
	}
	return reminder
}
