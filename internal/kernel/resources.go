package kernel

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func (c command) observeRunWaits() error {
	runs, err := c.tx.ActiveRuns(c.ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(runs, func(r domain.Run) bool { return r.LeaseEpoch == 0 }) {
		return nil
	}
	retired, err := c.retiredNodes()
	if err != nil {
		return err
	}
	pools, err := c.currentPools()
	if err != nil {
		return err
	}
	waits, err := c.s.cfg.Dispatch.Waits(c.ctx, c.tx, dispatch.PullRequest{Now: c.at, Retired: retired, Pools: pools})
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.LeaseEpoch != 0 {
			continue
		}
		wait := waits[run.ID]
		cause := cmp.Or(wait.LeaseCause, wait.ResourceCause(), domain.WaitUnobserved)
		if run.Resources != nil && run.Resources.Cause == cause || run.Resources == nil && cause == domain.WaitUnobserved {
			continue
		}
		ev := c.event(domain.EventRunWaitObserved, domain.EntityRun, run.ID, run.DossierID)
		ev.Detail.ReasonCode = cause
		run.ObserveWait(cause, c.at, &ev.Detail)
		if err := c.tx.UpdateRun(c.ctx, 0, run, ev); err != nil {
			return err
		}
	}
	return nil
}

// Before queueing, quota and pool holds already live on the item. Carry the
// recorded interval over to the run when that hold clears.
func (c command) recordWaitBeforeQueue(d domain.Dossier, run *domain.Run) error {
	if run == nil || d.WaitingOn != domain.WaitQuota && d.WaitingOn != domain.WaitNode {
		return nil
	}
	row, err := c.lastRecordedWait(d.ID)
	if err != nil || row == nil {
		return err
	}
	wait := domain.DossierWait{WaitingOn: d.WaitingOn, Detail: domain.ReasonDetail(row.Detail.ReasonCode)}
	cause := wait.ResourceCause()
	if cause == "" || !c.at.After(row.At) {
		return nil
	}
	ev := c.event(domain.EventRunWaitObserved, domain.EntityRun, run.ID, run.DossierID)
	run.Resources = &domain.RunResources{}
	run.Resources.AddWait(cause, row.At, c.at, &ev.Detail)
	return c.tx.UpdateRun(c.ctx, 0, *run, ev)
}

func (c command) lastRecordedWait(id domain.ID) (*domain.AuditRow, error) {
	rows, err := c.tx.Audit(c.ctx, store.AuditFilter{DossierID: &id, Kinds: []domain.EventKind{domain.EventDossierWaitingChanged}})
	if err != nil {
		return nil, err
	}
	for _, row := range slices.Backward(rows) {
		if domain.WaitRecorded(row) {
			return &row, nil
		}
	}
	return nil, nil
}

func reportedRuns(runs []domain.Run) []domain.Run {
	out := make([]domain.Run, len(runs))
	for i, run := range runs {
		if run.EndedAt != nil {
			run.Resources = run.ReportResources()
		}
		out[i] = run
	}
	return out
}

func (s *service) resourceShortages(ctx context.Context, r store.Reader, w workFacts) (*domain.CapacityShortages, error) {
	longest := map[string]domain.ResourceShortage{}
	for _, wait := range w.waits {
		cause := wait.ResourceCause()
		if cause == "" || w.byID[wait.DossierID].State == domain.DossierParked {
			continue
		}
		since := wait.Since
		entry := longest[cause]
		entry.Cause = cause
		entry.Items++
		who := cmp.Or(domain.ID(w.byID[wait.DossierID].Handle.Handle), wait.DossierID)
		if entry.Longest == "" || since.Before(entry.Since) || since.Equal(entry.Since) && who < entry.Longest {
			entry.Longest, entry.Since = who, since
		}
		longest[cause] = entry
	}
	if len(longest) == 0 {
		return nil, nil
	}
	out := &domain.CapacityShortages{Fits: []domain.RunRole{}}
	for _, cause := range []string{domain.WaitMemory, domain.WaitPressure, domain.WaitLimit, domain.WaitCheckPlace, domain.WaitPool, domain.WaitPoolQuota} {
		if e, ok := longest[cause]; ok {
			out.Waiting = append(out.Waiting, e)
			delete(longest, cause)
		}
	}
	for _, cause := range slices.Sorted(maps.Keys(longest)) {
		out.Waiting = append(out.Waiting, longest[cause])
	}

	retired, err := dispatch.RetiredNodes(ctx, r)
	if err != nil {
		return nil, err
	}
	pools, err := s.poolReadings(ctx, r, w.asOf)
	if err != nil {
		return nil, err
	}
	out.Fits, err = dispatch.RolesWithRoom(ctx, r, pools, retired, w.asOf)
	return out, err
}

// A live heartbeat describes places on one node. Only current runs on that
// node are named; an item view keeps the resources its runs use or wait for.
func namedResourceStatuses(ctx context.Context, r store.Reader, at time.Time, runs []domain.Run, itemOnly bool) (map[domain.ID]map[string]domain.NamedResourceStatus, error) {
	beats, err := r.NodeHeartbeats(ctx)
	if err != nil {
		return nil, err
	}
	active := make(map[domain.ID]domain.ID, len(runs))
	for _, run := range runs {
		if run.LeaseExpiresAt == nil || at.Before(*run.LeaseExpiresAt) {
			active[run.ID] = run.NodeID
		}
	}
	var retired map[domain.ID]*time.Time
	var out map[domain.ID]map[string]domain.NamedResourceStatus
	for _, beat := range beats {
		if beat.Capacity == nil || len(beat.Capacity.NamedResources) == 0 || at.Sub(beat.LastSeenAt) >= dispatch.LeaseTTL {
			continue
		}
		if retired == nil {
			retired, err = dispatch.RetiredNodes(ctx, r)
			if err != nil {
				return nil, err
			}
		}
		if retired[beat.NodeID] != nil {
			continue
		}
		for name, status := range beat.Capacity.NamedResources {
			if !domain.ValidResourceName(name) || status.Total < 1 || status.Held < 0 {
				continue
			}
			status.Waiting = slices.DeleteFunc(slices.Clone(status.Waiting), func(id domain.ID) bool { return active[id] != beat.NodeID })
			status.Holders = maps.Clone(status.Holders)
			maps.DeleteFunc(status.Holders, func(id domain.ID, count int) bool { return active[id] != beat.NodeID || count < 1 })
			if itemOnly && len(status.Waiting) == 0 && len(status.Holders) == 0 {
				continue
			}
			if out == nil {
				out = make(map[domain.ID]map[string]domain.NamedResourceStatus)
			}
			if out[beat.NodeID] == nil {
				out[beat.NodeID] = make(map[string]domain.NamedResourceStatus)
			}
			out[beat.NodeID][name] = status
		}
	}
	return out, nil
}

const poolLookback = 3 * time.Hour

const quotaReadingField = "quota_reading"

type poolQuotaReading struct {
	Value  float64 `json:"value"`
	Unit   string  `json:"unit"`
	Window string  `json:"window,omitempty"`
	Family string  `json:"family,omitempty"`
	Reset  int64   `json:"reset"`
}

func quotaReading(p domain.PoolSnapshot) (poolQuotaReading, bool) {
	q := poolQuotaReading{Window: p.Window, Family: p.QuotaFamily}
	if p.ResetsAt != nil {
		q.Reset = p.ResetsAt.UnixMicro()
	}
	switch {
	case p.ActualRemainingPercent != nil && !p.RemainingFraction.Stale:
		q.Value, q.Unit = *p.ActualRemainingPercent/100, "fraction"
	case p.RemainingFraction.Value != nil && !p.RemainingFraction.Stale && p.RemainingFraction.Basis != nil && *p.RemainingFraction.Basis == domain.BasisMeasured:
		q.Value, q.Unit = *p.RemainingFraction.Value, "fraction"
	case p.RemainingUnits.Value != nil && !p.RemainingUnits.Stale && p.RemainingUnits.Basis != nil && *p.RemainingUnits.Basis == domain.BasisMeasured:
		q.Value, q.Unit = float64(*p.RemainingUnits.Value), "units"
	default:
		return q, false
	}
	return q, q.Value >= 0 && !math.IsInf(q.Value, 0)
}

func quotaRunwayLines(ctx context.Context, r store.Reader, pools []domain.PoolSnapshot, runs []domain.Run, now time.Time) ([]domain.StatusLine, error) {
	if len(pools) == 0 {
		return nil, nil
	}
	history, err := r.Audit(ctx, store.AuditFilter{
		Window: domain.TimeRange{From: now.Add(-poolLookback)},
		Kinds:  []domain.EventKind{domain.EventPoolProbeRecorded},
	})
	if err != nil {
		return nil, err
	}
	byPool := map[domain.ID][]domain.AuditRow{}
	for _, probe := range history {
		byPool[probe.EntityID] = append(byPool[probe.EntityID], probe)
	}
	runByPool := map[domain.ID][]domain.Run{}
	for _, run := range runs {
		if run.PoolID != "" && run.LeasedAt != nil && (run.EndedAt == nil || run.EndedAt.After(now.Add(-poolLookback))) {
			runByPool[run.PoolID] = append(runByPool[run.PoolID], run)
		}
	}
	out := make(map[domain.ID]domain.PoolRunway, len(pools))
	for _, pool := range pools {
		row := domain.PoolRunway{ResetsAt: pool.ResetsAt}
		for _, run := range runByPool[pool.ID] {
			if run.Role == domain.RunWorker && run.EndedAt == nil && (run.LeaseExpiresAt == nil || now.Before(*run.LeaseExpiresAt)) {
				row.Running++
			}
		}
		row.Writers = estimatePoolRunway(pool, byPool[pool.ID], runByPool[pool.ID], now)
		out[pool.ID] = row
	}
	lines := quotaLines(pools)
	for i := range lines {
		lines[i].PoolRunway = new(out[lines[i].Ref])
	}
	return lines, nil
}

func estimatePoolRunway(pool domain.PoolSnapshot, probes []domain.AuditRow, runs []domain.Run, now time.Time) domain.Reading[int] {
	current, ok := quotaReading(pool)
	if !ok || pool.LastProbeAt == nil {
		return domain.Unavailable[int]("measured quota remainder unavailable", now)
	}
	if pool.ResetsAt == nil || !pool.ResetsAt.After(now) {
		return domain.Unavailable[int]("next quota reset unavailable", now)
	}
	if current.Value == 0 {
		return domain.Measured(0, now)
	}
	// Use the longest comparable span ending at the current reading, stopping
	// at a reset, refill or missing observation.
	start, previous := *pool.LastProbeAt, current
	for _, ev := range slices.Backward(probes) {
		if !ev.At.Before(start) {
			continue
		}
		var q poolQuotaReading
		for _, change := range ev.Detail.Changes {
			if change.Field == quotaReadingField {
				_ = json.Unmarshal(change.After, &q)
			}
		}
		if q.Reset != current.Reset || q.Unit != current.Unit || q.Window != current.Window || q.Family != current.Family || q.Value < previous.Value {
			break
		}
		start, previous = ev.At, q
	}
	// Runs of every role draw on the pool. Share the use among them by run time.
	var writerHours, runHours float64
	for _, run := range runs {
		until := *pool.LastProbeAt
		if run.EndedAt != nil && run.EndedAt.Before(until) {
			until = *run.EndedAt
		}
		from := *run.LeasedAt
		if start.After(from) {
			from = start
		}
		if !until.After(from) {
			continue
		}
		hours := until.Sub(from).Hours()
		runHours += hours
		if run.Role == domain.RunWorker {
			writerHours += hours
		}
	}
	used := previous.Value - current.Value
	if used <= 0 || writerHours <= 0 {
		return domain.Unavailable[int]("recent quota use per writer unavailable", now)
	}
	writers := current.Value * runHours / (used * pool.ResetsAt.Sub(now).Hours())
	result := domain.Measured(int(min(writers, float64(math.MaxInt32))), now)
	result.Basis = new(domain.BasisEstimated)
	return result
}

// nodeMemory reads each cohort once per heartbeat, independent of the waiting queue.
func nodeMemory(ctx context.Context, r store.Reader, node domain.Node) (map[domain.ID]map[domain.RunRole]uint64, error) {
	repos := append([]domain.ID{""}, node.Repos...)
	if slices.Contains(node.Repos, "*") {
		all, err := r.Repositories(ctx)
		if err != nil {
			return nil, err
		}
		repos = repos[:1]
		for _, repo := range all {
			repos = append(repos, repo.ID)
		}
	}
	result := make(map[domain.ID]map[domain.RunRole]uint64)
	for _, repo := range repos {
		for _, role := range domain.MemoryRoles() {
			peaks, err := r.MemoryPeaks(ctx, node.ID, repo, role)
			if err != nil {
				return nil, err
			}
			if len(peaks) > 0 {
				slices.Sort(peaks)
				if result[repo] == nil {
					result[repo] = make(map[domain.RunRole]uint64)
				}
				result[repo][role] = peaks[(len(peaks)-1)*3/4]
			}
		}
	}
	return result, nil
}
