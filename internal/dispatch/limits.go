package dispatch

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// A pass charges live leases and earlier choices against the same limits.
type usage struct {
	limits  map[domain.ID]domain.RunLimit
	busy    map[domain.ID]int
	reached map[domain.ID]domain.RunLimit
}

func (u usage) charge(scope domain.ID) {
	u.busy[scope]++
	if l, ok := u.limits[scope]; ok && u.busy[scope] >= l.Max {
		u.reached[scope] = l
	}
}

func (u usage) start(run domain.Run, node, kr, pool domain.ID, runtime string) {
	if run.Role == domain.RunVerifier {
		u.charge("verify/" + node)
		return
	}
	if run.Role == domain.RunMerge {
		return
	}
	u.charge("node/" + node)
	u.charge("pool/" + pool)
	if run.Role == domain.RunWorker {
		u.charge(kr)
		u.charge(domain.ID(runtime))
	}
}

func runUsage(ctx context.Context, r store.Reader, runs []domain.Run, items map[domain.ID]domain.Dossier) (usage, error) {
	limits, err := r.RunLimits(ctx)
	u := usage{map[domain.ID]domain.RunLimit{}, map[domain.ID]int{}, map[domain.ID]domain.RunLimit{}}
	if err != nil {
		return u, err
	}
	for _, l := range limits {
		u.limits[l.Scope] = l
		if l.Max == 0 {
			u.reached[l.Scope] = l
		}
	}
	for _, run := range runs {
		if run.LeaseEpoch == 0 || run.EndedAt != nil {
			continue
		}
		var d domain.Dossier
		if run.Role == domain.RunWorker && run.DossierID != nil && len(limits) > 0 {
			var ok bool
			if d, ok = items[*run.DossierID]; !ok {
				d, err = r.Dossier(ctx, *run.DossierID)
				if err != nil {
					return u, err
				}
			}
		}
		u.start(run, run.NodeID, d.KRID, run.PoolID, run.Runtime)
	}
	return u, nil
}

func ReachedLimits(ctx context.Context, r store.Reader, runs []domain.Run) (map[domain.ID]domain.RunLimit, error) {
	u, err := runUsage(ctx, r, runs, nil)
	return u.reached, err
}

// limitArms keeps the arms of a worker run that no reached limit closes, and names one that does.
func limitArms(reached map[domain.ID]domain.RunLimit, kr domain.ID, arms []armCandidate) (open []armCandidate, hold *domain.RunLimit) {
	if limit, ok := reached[kr]; ok {
		return nil, &limit
	}
	for _, arm := range arms {
		if limit, ok := reached[domain.ID(arm.pool.Runtime)]; ok {
			hold = &limit
		} else {
			open = append(open, arm)
		}
	}
	return open, hold
}

// LimitHold returns the reached limit that alone keeps a queued worker run of d waiting, or nil.
// The wait views and the stall detector read it, so they name what Pull applies.
func LimitHold(ctx context.Context, r store.Reader, reached map[domain.ID]domain.RunLimit, d domain.Dossier, run domain.Run, nodes []domain.Node, pools []domain.PoolSnapshot, now time.Time) (*domain.RunLimit, error) {
	if len(reached) == 0 || run.Role != domain.RunWorker || !isQueued(run) {
		return nil, nil
	}
	tiers, err := readTierFacts(ctx, r, &d, run, nil)
	if err != nil {
		return nil, err
	}
	exclude, err := runExclusions(ctx, r, run, pools)
	if err != nil {
		return nil, err
	}
	open, hold := limitArms(reached, d.KRID, filterArms(nodes, pools, &d, run.Role, tiers, "", nil, now, exclude, nil).survivors)
	if len(open) > 0 {
		return nil, nil
	}
	return hold, nil
}

// WorkerPinWarning names a live alternative when changing the pin to a preference
// would let another runtime take the next worker.
func WorkerPinWarning(ctx context.Context, r store.Reader, d domain.Dossier, nodes []domain.Node, pools []domain.PoolSnapshot, now time.Time) (string, error) {
	pin, rest := workerPin(d, nodes, pools)
	if pin.Runtime == "" {
		return "", nil
	}
	beats, err := r.NodeHeartbeats(ctx)
	if err != nil {
		return "", err
	}
	room := map[domain.ID]domain.NodeCapacity{}
	offline := map[domain.ID]bool{}
	for _, hb := range beats {
		offline[hb.NodeID] = hb.Draining || now.Sub(hb.LastSeenAt) >= LeaseTTL
		if hb.Capacity != nil {
			room[hb.NodeID] = *hb.Capacity
		}
	}
	nodes = slices.DeleteFunc(slices.Clone(nodes), func(n domain.Node) bool {
		_, reported := room[n.ID]
		return offline[n.ID] || len(room) != 0 && !reported
	})
	runs, err := r.ActiveRuns(ctx)
	if err != nil {
		return "", err
	}
	used, err := runUsage(ctx, r, runs, nil)
	if err != nil {
		return "", err
	}
	run := domain.Run{DossierID: &d.ID, Role: domain.RunWorker}
	exclude, err := runExclusions(ctx, r, run, pools)
	if err != nil {
		return "", err
	}
	inFlight := countInFlight(runs)
	choose := func() armCandidate {
		arms := filterArms(nodes, pools, &d, run.Role, tierFacts{}, "", inFlight, now, exclude, nil).survivors
		arms, _ = limitArms(used.reached, d.KRID, arms)
		selected, _ := used.choose(run, arms, room, nil, d.SingleRepo(), nil)
		return selected
	}
	if choose().node.ID != "" {
		return "", nil
	}
	pin.Prefer = true
	d.RequiredCapabilities = append(rest, pin.String())
	if alt := choose().pool.Runtime; alt != "" && alt != pin.Runtime {
		return fmt.Sprintf("%s cannot take this item now. %s can. Use %s if another runtime may take it.", pin.Runtime, alt, pin), nil
	}
	return "", nil
}

// RolesWithRoom asks the admission rules about one extra run with no item
// restrictions. It requires a live capacity reading and does not reserve room.
func RolesWithRoom(ctx context.Context, r store.Reader, pools []domain.PoolSnapshot, retired map[domain.ID]*time.Time, at time.Time) ([]domain.RunRole, error) {
	beats, err := r.NodeHeartbeats(ctx)
	if err != nil {
		return nil, err
	}
	room := map[domain.ID]domain.NodeCapacity{}
	for _, hb := range beats {
		if hb.Capacity != nil && !hb.Draining && at.Sub(hb.LastSeenAt) < LeaseTTL && retired[hb.NodeID] == nil {
			room[hb.NodeID] = *hb.Capacity
		}
	}
	roles := []domain.RunRole{}
	if len(room) == 0 {
		return roles, nil
	}
	nodes, err := r.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	nodes = slices.DeleteFunc(nodes, func(n domain.Node) bool { _, ok := room[n.ID]; return !ok })
	runs, err := r.ActiveRuns(ctx)
	if err != nil {
		return nil, err
	}
	used, err := runUsage(ctx, r, runs, nil)
	if err != nil {
		return nil, err
	}
	inFlight := countInFlight(runs)
	for _, role := range []domain.RunRole{domain.RunWorker, domain.RunReviewer, domain.RunVerifier} {
		arms := filterArms(nodes, pools, nil, role, tierFacts{}, "", inFlight, at, nil, nil).survivors
		if role == domain.RunWorker {
			arms, _ = limitArms(used.reached, "", arms)
		}
		if selected, _ := used.choose(domain.Run{Role: role}, arms, room, nil, "", nil); selected.node.ID != "" {
			roles = append(roles, role)
		}
	}
	return roles, nil
}
