package dispatch

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/broker"
	"github.com/teuet/teuet/internal/domain"
)

// startedWorker is shared by the queue and capacity accounting. A lease on a
// different intent revision still means the item has already had a worker.
func startedWorker(run domain.Run, history []domain.Run) bool {
	return slices.ContainsFunc(history, func(prev domain.Run) bool {
		if prev.ID == run.ID || prev.Role != domain.RunWorker || prev.Kind == domain.KindShadow || prev.LeaseEpoch == 0 {
			return false
		}
		return run.LeasedAt == nil ||
			prev.EndedAt != nil && !prev.EndedAt.After(*run.LeasedAt) ||
			prev.LeasedAt != nil && prev.LeasedAt.Before(*run.LeasedAt)
	})
}

func itemWorker(run domain.Run) bool {
	return run.Role == domain.RunWorker && run.DossierID != nil && run.Kind != domain.KindShadow
}

type workerLimit struct {
	scope domain.ID
	max   int
}

// workerLimits describes the same bounds used for ordinary admission. A KR
// limit applies to its items only, so it does not reserve space for the pool.
func (u usage) workerLimits(arm armCandidate, room map[domain.ID]domain.NodeCapacity, now time.Time) [3]workerLimit {
	p := arm.pool
	poolMax := 0
	if p.Circuit == domain.CircuitOpen {
		poolMax = broker.RecoveryCapacity(p, now)
	} else if units := remainingUnits(p, 0); units != nil {
		poolMax = *units
	}
	nodeScope := "node/" + arm.node.ID
	nodeMax := u.limits[nodeScope].Max
	if capacity, known := room[arm.node.ID]; known {
		nodeMax = capacity.Active + capacity.More
		if limit, ok := u.limits[nodeScope]; ok {
			nodeMax = min(nodeMax, limit.Max)
		}
	}
	return [3]workerLimit{
		{"pool/" + p.ID, poolMax},
		{domain.ID(p.Runtime), u.limits[domain.ID(p.Runtime)].Max},
		{nodeScope, nodeMax},
	}
}

func (u usage) reservesWorker(arm armCandidate, room map[domain.ID]domain.NodeCapacity, first map[domain.ID]int, now time.Time) bool {
	for _, limit := range u.workerLimits(arm, room, now) {
		if limit.max > 1 && first[limit.scope] >= limit.max-1 {
			return true
		}
	}
	return false
}

// neededByContinued reports that waiting continued workers, counted by scope, can use the pool
// of arm or need every free place of a limit it shares with other pools.
func (u usage) neededByContinued(arm armCandidate, room map[domain.ID]domain.NodeCapacity, continued map[domain.ID]int, now time.Time) bool {
	if continued["pool/"+arm.pool.ID] > 0 {
		return true
	}
	for _, limit := range u.workerLimits(arm, room, now) {
		if waiting := continued[limit.scope]; limit.max > 0 && waiting > 0 && u.busy[limit.scope]+waiting >= limit.max {
			return true
		}
	}
	return false
}

const workerCapacityWaitPrefix = "waiting for worker capacity held by "

func WorkerCapacityHold(detail *domain.WaitDetail) bool {
	return detail != nil && strings.HasPrefix(detail.Token, workerCapacityWaitPrefix)
}

// workerCapacityWait names live leases on saturated scopes of otherwise fitting arms.
func (u usage) workerCapacityWait(arms []armCandidate, room map[domain.ID]domain.NodeCapacity, holders []domain.Run, firstRuns map[domain.ID]bool, now time.Time) string {
	scopes := map[domain.ID]bool{}
	for _, arm := range arms {
		if slices.Contains(room[arm.node.ID].Checking, arm.pool.Runtime) {
			continue
		}
		for _, limit := range u.workerLimits(arm, room, now) {
			if limit.max > 0 && u.busy[limit.scope] >= limit.max {
				scopes[limit.scope] = true
			}
		}
	}
	var names []string
	for _, run := range holders {
		if run.Role == domain.RunMerge || run.Role == domain.RunVerifier ||
			!scopes["node/"+run.NodeID] && !scopes["pool/"+run.PoolID] &&
				!(run.Role == domain.RunWorker && scopes[domain.ID(run.Runtime)]) {
			continue
		}
		round := string(run.Role)
		if itemWorker(run) {
			round = "continued round"
			if firstRuns[run.ID] {
				round = "first round"
			}
		}
		name := string(run.ID)
		if run.DossierID != nil {
			name = fmt.Sprintf("item %s, run %s", *run.DossierID, run.ID)
		}
		since := "lease start unavailable"
		if run.LeasedAt != nil {
			since = "since " + run.LeasedAt.UTC().Format(time.RFC3339)
		}
		names = append(names, fmt.Sprintf("%s (%s %s)", name, round, since))
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	return workerCapacityWaitPrefix + strings.Join(names, "; ")
}

// previewWorkers finds continuations whose eligible pools get preference
// without reordering the rest of the queue.
func previewWorkers(queued []domain.Run, keys map[domain.ID]queueKey) []domain.Run {
	if !slices.ContainsFunc(queued, func(run domain.Run) bool {
		return itemWorker(run) && keys[run.ID].rank == 2 && keys[run.ID].firstBy == 2
	}) {
		return nil
	}
	var preview []domain.Run
	for _, run := range queued {
		if itemWorker(run) && keys[run.ID].rank == 0 {
			preview = append(preview, run)
		}
	}
	return preview
}
