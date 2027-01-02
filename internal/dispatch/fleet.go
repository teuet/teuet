package dispatch

import (
	"context"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// The terminal event is the durable retirement record. Node rows and their
// heartbeat, run, and pool history retain their original identities.
func RetiredNodes(ctx context.Context, r store.Reader) (map[domain.ID]*time.Time, error) {
	rows, err := r.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}})
	if err != nil {
		return nil, err
	}
	retired := make(map[domain.ID]*time.Time, len(rows))
	for _, row := range rows {
		retired[row.EntityID] = &row.At
	}
	return retired, nil
}

// RegisteredNodes excludes retired registrations, including those still finishing a lease.
// A caller that already read retirements in this transaction can pass them here.
func RegisteredNodes(ctx context.Context, r store.Reader, retired map[domain.ID]*time.Time) ([]domain.Node, error) {
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	if retired == nil {
		retired, err = RetiredNodes(ctx, r)
		if err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(slices.Clone(nodes), func(n domain.Node) bool { return retired[n.ID] != nil }), nil
}

const PoolRetired = "pool_retired"

// ActivePools excludes withdrawn pools and pools of retired nodes.
func ActivePools(pools []domain.PoolSnapshot, retired map[domain.ID]*time.Time) []domain.PoolSnapshot {
	return slices.DeleteFunc(slices.Clone(pools), func(pool domain.PoolSnapshot) bool {
		return pool.Unavailable == PoolRetired || retired[pool.NodeID] != nil
	})
}

// RegisteredFleet includes offline machines for structural routing and queue checks.
func RegisteredFleet(ctx context.Context, r store.Reader, pools []domain.PoolSnapshot) ([]domain.Node, []domain.PoolSnapshot, error) {
	retired, err := RetiredNodes(ctx, r)
	if err != nil {
		return nil, nil, err
	}
	nodes, err := RegisteredNodes(ctx, r, retired)
	if err != nil {
		return nil, nil, err
	}
	if pools == nil {
		pools, err = r.Pools(ctx, nil)
		if err != nil {
			return nil, nil, err
		}
	}
	return nodes, ActivePools(pools, retired), nil
}

// WorkerOnline reports whether the worker heartbeat offers new work.
func WorkerOnline(hb domain.NodeHeartbeat, at time.Time) bool {
	return !hb.Draining && !hb.LastSeenAt.IsZero() && at.Sub(hb.LastSeenAt) < LeaseTTL
}

func workerReports(nodes []domain.Node, beats []domain.NodeHeartbeat, now time.Time) (map[domain.ID]bool, map[domain.ID]domain.NodeCapacity) {
	registered := make(map[domain.ID]bool, len(nodes))
	for _, n := range nodes {
		registered[n.ID] = n.LostAt == nil
	}
	online := make(map[domain.ID]bool, len(beats))
	room := map[domain.ID]domain.NodeCapacity{}
	for _, hb := range beats {
		online[hb.NodeID] = registered[hb.NodeID] && WorkerOnline(hb, now)
		if online[hb.NodeID] && hb.Capacity != nil {
			room[hb.NodeID] = *hb.Capacity
		}
	}
	return online, room
}

// AvailableWorkers applies the same heartbeat and capacity rules as a lease pull.
func AvailableWorkers(nodes []domain.Node, beats []domain.NodeHeartbeat, now time.Time) []domain.Node {
	online, room := workerReports(nodes, beats, now)
	return availableWorkers(slices.Clone(nodes), online, room)
}

func availableWorkers(nodes []domain.Node, online map[domain.ID]bool, room map[domain.ID]domain.NodeCapacity) []domain.Node {
	return slices.DeleteFunc(nodes, func(n domain.Node) bool {
		// Registration alone must not divert work from a reporting machine.
		_, reported := room[n.ID]
		live, known := online[n.ID]
		return known && !live || len(room) != 0 && !reported
	})
}
