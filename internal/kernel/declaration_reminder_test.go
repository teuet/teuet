package kernel

import (
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func declarationFixture(t *testing.T) (Service, *manualClock, domain.Principal, domain.Principal, ReportProbeRequest) {
	t.Helper()
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	node := unwrap(svc.RegisterNode(ctx, alice, RegisterNodeRequest{
		ID: "node", TokenHash: domain.SHA256Hex([]byte("fixture-token")), Runtimes: []string{"test"},
	}))(t)
	report := ReportProbeRequest{NodeID: node.ID, PoolID: "pool", Runtime: "test", OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "model", Cost: ptr(1.0)}}}
	return svc, clock, alice, domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}, report
}

func TestStaleDeclarationRemindsOnce(t *testing.T) {
	ctx := t.Context()
	svc, clock, alice, node, report := declarationFixture(t)
	reminders := func() []string { return unwrap(svc.AttentionView(ctx, alice, alice.ID))(t).Reminders }
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	clock.at = clock.at.Add(30 * 24 * time.Hour)
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	equal(t, "reminders at 30 days", len(reminders()), 0)
	clock.at = clock.at.Add(time.Second)
	unwrap(svc.Heartbeat(ctx, node, HeartbeatRequest{NodeID: node.ID, Runtimes: []string{"test"}}))(t)
	unwrap(svc.ReportProbe(ctx, node, report))(t)

	uncosted := report
	uncosted.PoolID, uncosted.ModelCapabilities, uncosted.Models = "uncosted", nil, []string{"model"}
	unwrap(svc.ReportProbe(ctx, node, uncosted))(t)
	want := reminders()
	equal(t, "one reminder per affected pool", len(want), 2)
	equal(t, "repeated reminders are stable", slices.Equal(reminders(), want), true)

	clock.at = clock.at.Add(31 * 24 * time.Hour)
	equal(t, "one reminder when both conditions hold", len(reminders()), 2)
	report.ModelCapabilities[0].Tags = []string{"review"}
	unwrap(svc.ReportProbe(ctx, node, report))(t)
	equal(t, "a declaration edit refreshes only its pool", len(reminders()), 1)
}
