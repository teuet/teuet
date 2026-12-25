package kernel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

// The attention list names once a runtime without quota that the supervisor restricted items to
// while another one could take them, and never a restriction of a person.
func TestAttentionNamesTheRuntimeItemsAreStuckOn(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	verified := func(context.Context, domain.ID, string, time.Time) (bool, error) { return true, nil }
	svc := New(db, clock, ids, Config{}, steer.NewWithVerifier(ids, verified), nil)
	alice := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	l3 := domain.Principal{ID: alice.ID, Kind: domain.PrincipalL3}
	node := domain.Principal{ID: "node", Kind: domain.PrincipalNode}
	unwrap(svc.RegisterNode(ctx, alice, RegisterNodeRequest{ID: node.ID, Owner: alice.ID, TokenHash: domain.SHA256Hex([]byte("node")),
		AcceptFrom: []domain.ID{alice.ID}, Runtimes: []string{"one", "two"}, Capabilities: []string{"gpu"}}))(t)
	quota := func(runtime string, tier domain.ModelTier, units int) {
		t.Helper()
		unwrap(svc.ReportProbe(ctx, node, ReportProbeRequest{PoolID: domain.ID("pool-" + runtime), NodeID: node.ID, Runtime: runtime, OK: true,
			ModelCapabilities: []domain.ModelCapability{{Name: "model", Tier: tier, Cost: ptr(1.0)}}, RemainingUnits: &units, CapacityUnits: ptr(10)}))(t)
	}
	quota("one", domain.TierMid, 5)
	quota("two", domain.TierMid, 5)

	o := unwrap(svc.CreateObjective(ctx, alice, "Objective", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, alice, o.ID, "Result"))(t)
	create := func(by domain.Principal, caps ...string) domain.Dossier {
		t.Helper()
		return unwrap(svc.CreateDossier(ctx, by, domain.DossierDraft{KRID: kr.ID, Owner: alice.ID,
			ComplexityTier: ptr(domain.ComplexityM), Intent: domain.IntentDraft{Goal: "Deliver"}, RequiredCapabilities: caps}))(t)
	}
	route := func(by domain.Principal, d domain.Dossier, relayed bool, caps ...string) {
		t.Helper()
		d = unwrap(svc.Dossier(ctx, d.ID))(t)
		req := steer.Request{DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{RequiredCapabilities: &caps}}
		if relayed {
			req.OnBehalfOf, req.SourceMsgID = &alice.ID, "msg-1"
		}
		equal(t, "steer outcome", unwrap(svc.ApplySteer(ctx, by, req))(t).Outcome, steer.Applied)
	}
	lines := func(what string, want ...string) {
		t.Helper()
		got := unwrap(svc.AttentionView(ctx, l3, alice.ID))(t).Reminders
		equal(t, what+": lines", len(got), len(want))
		for i := range want {
			equal(t, what, got[i], want[i])
		}
	}

	named := create(l3, "one/model")
	steered := create(alice)
	route(l3, steered, false, "gpu", "one")
	create(l3)                                           // unrestricted
	create(alice, "one")                                 // a person restricted it
	route(l3, create(alice, "one"), false, "gpu", "one") // and the supervisor kept that
	route(l3, create(l3), true, "one")                   // or passed it on
	route(alice, create(l3, "one"), false, "gpu", "one") // or a person repeated it

	lines("quota on both")
	quota("one", domain.TierMid, 0)
	line := "one has no quota and another runtime could take the items restricted to it (2): teuet route " +
		named.Handle.Handle + " none; teuet route " + steered.Handle.Handle + " gpu"
	lines("no quota", line)
	quota("two", domain.TierMid, 0)
	lines("no other runtime with quota")
	quota("two", domain.TierLow, 5)
	lines("the other runtime is below the needed tier")
	quota("two", domain.TierMid, 5)
	lines("another runtime again", line)

	route(l3, named, false)
	lines("one restriction gone", "one has no quota and another runtime could take the items restricted to it (1): teuet route "+
		steered.Handle.Handle+" gpu")
	quota("one", domain.TierMid, 5)
	lines("quota back")

	quota("one", domain.TierMid, 0)
	unwrap(svc.ReportProbe(ctx, node, ReportProbeRequest{PoolID: "pool-one", NodeID: node.ID, Runtime: "one",
		ErrorClass: "auth", ModelCapabilities: []domain.ModelCapability{{Name: "model", Tier: domain.TierMid, Cost: ptr(1.0)}}}))(t)
	t.Run("sign-in required", func(t *testing.T) {
		got := unwrap(svc.AttentionView(ctx, l3, alice.ID))(t).Reminders
		equal(t, "sign-in should not look like quota exhaustion", len(got), 0)
	})
	quota("one", domain.TierMid, 5)

	d := create(alice, "prefer:two")
	route(l3, d, false, "one", "prefer:two")
	quota("one", domain.TierMid, 0)
	t.Run("person's preference", func(t *testing.T) {
		got := unwrap(svc.AttentionView(ctx, l3, alice.ID))(t).Reminders
		want := "one has no quota and another runtime could take the items restricted to it (2): teuet route " +
			steered.Handle.Handle + " gpu; teuet route " + d.Handle.Handle + " prefer:two"
		equal(t, "preserve the person's preference", strings.Join(got, "\n"), want)
	})
}
