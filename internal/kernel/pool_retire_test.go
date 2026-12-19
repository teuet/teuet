package kernel

import (
	"encoding/json"
	"slices"
	"testing"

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
	view := unwrap(ff.svc.Now(ctx))(t)
	equal(t, "active pool count", len(*view.Pools.Value), 1)
	equal(t, "active pool", (*view.Pools.Value)[0].ID, domain.ID("pool-b"))
	history := unwrap(ff.svc.NowAll(ctx))(t)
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

func TestRedeclaredPoolRevivesClean(t *testing.T) {
	ff := newFleetFixture(t)
	failingPool(t, ff)
	declarePools(t, ff, `{"pool_ids":[]}`)
	declarePools(t, ff, `{"pool_ids":["pool-a"]}`)
	view := unwrap(ff.svc.Now(t.Context()))(t)
	equal(t, "active pool count", len(*view.Pools.Value), 1)
	pool := (*view.Pools.Value)[0]
	equal(t, "revived pool", pool.ID, domain.ID("pool-a"))
	equal(t, "availability", pool.Unavailable, "")
	equal(t, "circuit", pool.Circuit, domain.CircuitClosed)
	if pool.IncidentID != "" || pool.RetryAt != nil || pool.ProbeOK != nil || pool.LastProbeAt != nil {
		t.Fatalf("revived pool retains stale health: %+v", pool)
	}
	open := domain.AlertOpen
	equal(t, "open alerts", len(unwrap(ff.db.tx.Alerts(t.Context(), &open))(t)), 0)
}
