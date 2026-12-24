package kernel

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func declarePools(t *testing.T, ff *fleetFixture, declaration string) {
	t.Helper()
	req := HeartbeatRequest{NodeID: ff.node.ID, Runtimes: []string{"fake"}}
	check(t, json.Unmarshal([]byte(declaration), &req))
	unwrap(ff.svc.Heartbeat(t.Context(), ff.nodeAct, req))(t)
}

func failingPool(t *testing.T, ff *fleetFixture) {
	t.Helper()
	ctx := t.Context()
	declarePools(t, ff, `{"pool_ids":["pool-a"]}`)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		NodeID: ff.node.ID, PoolID: "pool-a", Runtime: "fake", ErrorClass: "auth",
	}))(t)
	unwrap(write(ctx, ff.svc.(*service), l0, func(c command) (domain.Alert, error) {
		id := domain.ID("pool-a")
		tier, key, msg := poolAlertSpec(domain.AlertFailover, id)
		return c.upsertOperationalAlert(domain.AlertFailover, key, owner.ID, tier, msg, nil, &id)
	}))(t)
}

func TestUndeclaredPoolRetiresAndResolvesAlerts(t *testing.T) {
	ff := newFleetFixture(t)
	failingPool(t, ff)
	ctx := t.Context()
	declarePools(t, ff, `{"pool_ids":["pool-b"]}`)
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		NodeID: ff.node.ID, PoolID: "pool-b", Runtime: "fake", OK: true,
	}))(t)
	declarePools(t, ff, `{"pool_ids":["pool-b"]}`)
	view := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	equal(t, "active pool count", len(*view.Pools.Value), 1)
	equal(t, "active pool", (*view.Pools.Value)[0].ID, domain.ID("pool-b"))
	history := unwrap(ff.svc.NowAll(ctx, owner.ID))(t)
	i := slices.IndexFunc(*history.Pools.Value, func(p domain.PoolSnapshot) bool { return p.ID == "pool-a" })
	if i < 0 {
		t.Fatal("retired pool missing from history")
	}
	equal(t, "retired pool reason", (*history.Pools.Value)[i].Unavailable, "pool_retired")
	events := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAlertResolved}}))(t)
	equal(t, "resolved alerts", len(events), 2)
	for _, event := range events {
		equal(t, "resolution reason", event.Detail.ReasonCode, "pool_retired")
	}
}

func probePool(t *testing.T, ff *fleetFixture, model string) {
	t.Helper()
	ff.probeModels(domain.ModelCapability{Name: model, Tier: domain.TierStrong})
}

func onlyPool(t *testing.T, ff *fleetFixture) domain.PoolSnapshot {
	t.Helper()
	pools := unwrap(ff.db.tx.Pools(t.Context(), &ff.node.ID))(t)
	equal(t, "pool count", len(pools), 1)
	return pools[0]
}

// routedModel pulls for new work and returns the leased model, or "" when nothing was routed.
func routedModel(t *testing.T, ff *fleetFixture) string {
	t.Helper()
	check(t, ff.svc.Sweep(t.Context()))
	res := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	if !res.Leased {
		return ""
	}
	return *res.Run.Model
}

func TestReturningPoolWaitsForProbe(t *testing.T) {
	ff := newRoutingFixture(t)
	declarePools(t, ff, `{"pool_ids":["pool-a"]}`)
	probePool(t, ff, "old-model")
	declarePools(t, ff, `{"pool_ids":[]}`)
	unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.draft()))(t)
	for range 3 {
		ff.clock.at = ff.clock.at.Add(30 * time.Second)
		declarePools(t, ff, `{"pool_ids":["pool-a"]}`)
		equal(t, "reason", onlyPool(t, ff).Unavailable, domain.PoolUnavailableAwaitingProbe)
		equal(t, "routed before probe", routedModel(t, ff), "")
	}
	probePool(t, ff, "new-model")
	equal(t, "reason after probe", onlyPool(t, ff).Unavailable, "")
	equal(t, "routed model", routedModel(t, ff), "new-model")
	events := unwrap(ff.svc.Audit(t.Context(), store.AuditFilter{Kinds: []domain.EventKind{domain.EventPoolAvailable}}))(t)
	equal(t, "available events", len(events), 1)
}

func TestProbeBeforeReturnIsKept(t *testing.T) {
	ff := newRoutingFixture(t)
	declarePools(t, ff, `{"pool_ids":["pool-a"]}`)
	probePool(t, ff, "old-model")
	declarePools(t, ff, `{"pool_ids":[]}`)
	unwrap(ff.svc.CreateDossier(t.Context(), owner, ff.draft()))(t)
	ff.clock.at = ff.clock.at.Add(time.Minute)
	probePool(t, ff, "new-model")
	declarePools(t, ff, `{"pool_ids":[]}`)
	equal(t, "undeclared reason", onlyPool(t, ff).Unavailable, "pool_retired")
	equal(t, "routed while retired", routedModel(t, ff), "")
	declarePools(t, ff, `{"pool_ids":["pool-a"]}`)
	equal(t, "reason on return", onlyPool(t, ff).Unavailable, "")
	equal(t, "routed model", routedModel(t, ff), "new-model")
}

func TestRedeclaredPoolRevivesClean(t *testing.T) {
	ff := newFleetFixture(t)
	failingPool(t, ff)
	declarePools(t, ff, `{"pool_ids":[]}`)
	declarePools(t, ff, `{"pool_ids":["pool-a"]}`)
	view := unwrap(ff.svc.Now(t.Context(), owner.ID))(t)
	equal(t, "active pool count", len(*view.Pools.Value), 1)
	pool := (*view.Pools.Value)[0]
	equal(t, "revived pool", pool.ID, domain.ID("pool-a"))
	equal(t, "availability", pool.Unavailable, domain.PoolUnavailableAwaitingProbe)
	equal(t, "circuit", pool.Circuit, domain.CircuitClosed)
	if pool.IncidentID != "" || pool.RetryAt != nil || pool.ProbeOK != nil || pool.LastProbeAt != nil {
		t.Fatalf("revived pool retains stale health: %+v", pool)
	}
	open := domain.AlertOpen
	equal(t, "open alerts", len(unwrap(ff.db.tx.Alerts(t.Context(), &open))(t)), 0)
}
