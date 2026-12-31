package kernel

import (
	"errors"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestServeTeamSwitch(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "laptop", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("laptop")),
		AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"fake"},
	}))(t)
	act := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(ff.svc.ReportProbe(ctx, act, ReportProbeRequest{PoolID: "laptop-pool", NodeID: node.ID, Runtime: "fake", Models: []string{"model"}, OK: true}))(t)
	unwrap(ff.svc.Heartbeat(ctx, act, HeartbeatRequest{NodeID: node.ID}))(t)
	pull := func() PullLeaseResult {
		t.Helper()
		check(t, ff.svc.Sweep(ctx))
		return unwrap(ff.svc.PullLease(ctx, act, PullLeaseRequest{NodeID: node.ID}))(t)
	}
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	file := func() {
		t.Helper()
		draft := ff.draft()
		draft.Owner = bob.ID
		unwrap(ff.svc.CreateDossier(ctx, bob, draft))(t)
	}
	file()
	equal(t, "default machine leases a teammate's item", pull().Leased, false)

	for _, actor := range []domain.Principal{bob, {ID: owner.ID, Kind: domain.PrincipalL3}, act} {
		_, err := ff.svc.ServeTeam(ctx, actor, ServeTeamRequest{NodeID: node.ID, On: true})
		equal(t, "refused for "+string(actor.Kind)+" "+string(actor.ID), errors.Is(err, ErrForbidden), true)
	}

	person := domain.Principal{ID: owner.ID, Kind: domain.PrincipalHuman}
	proof := domain.SHA256Hex([]byte("proof"))
	selected := unwrap(ff.svc.SwitchL3(ctx, person, L3SwitchRequest{ExpectedEpoch: new(int64(0)), Mode: domain.L3Manual, Runtime: "alpha", ProofHash: proof}))(t)
	_, err := ff.svc.ServeTeam(WithL3Session(ctx, selected.Epoch, proof), person, ServeTeamRequest{NodeID: node.ID, On: true})
	equal(t, "refused for a supervisor with the credential of its person", errors.Is(err, ErrForbidden), true)

	on := unwrap(ff.svc.ServeTeam(ctx, owner, ServeTeamRequest{NodeID: node.ID, On: true}))(t)
	equal(t, "both fields set", slices.Equal(on.AcceptFrom, []domain.ID{"team"}) && on.QuotaSharing == domain.QuotaTeamPool, true)
	event := ff.db.tx.events[len(ff.db.tx.events)-1]
	equal(t, "event", event.Kind, domain.EventNodeDeclarationChanged)
	equal(t, "actor", event.Actor, owner)
	equal(t, "changed fields", len(event.Detail.Changes), 2)
	events := len(ff.db.tx.events)
	unwrap(ff.svc.ServeTeam(ctx, owner, ServeTeamRequest{NodeID: node.ID, On: true}))(t)
	equal(t, "the same setting writes nothing", len(ff.db.tx.events), events)

	lease := pull()
	equal(t, "serving machine leases a teammate's item", lease.Leased, true)
	file()
	off := unwrap(ff.svc.ServeTeam(ctx, owner, ServeTeamRequest{NodeID: node.ID}))(t)
	equal(t, "both fields back", slices.Equal(off.AcceptFrom, []domain.ID{owner.ID}) && off.QuotaSharing == domain.QuotaOwnOnly, true)
	equal(t, "machine leases another item after it was turned off", pull().Leased, false)
	unwrap(ff.svc.Heartbeat(ctx, act, HeartbeatRequest{NodeID: node.ID, Leases: []domain.LeaseHeartbeat{{RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch}}}))(t)
	check(t, ff.db.View(ctx, func(r store.Reader) error {
		run := unwrap(r.Run(ctx, lease.Run.ID))(t)
		equal(t, "the leased run goes on", run.EndedAt == nil && run.LeaseEpoch == lease.Run.LeaseEpoch, true)
		return nil
	}))
}

// Items of two members in one key result wake two coordinators, each on its member's machine.
func TestCoordinatorPacksSplitByOwner(t *testing.T) {
	f := newWakeFixture(t)
	ctx := t.Context()
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	bobNode := domain.Principal{ID: "bob-node", Kind: domain.PrincipalNode}
	unwrap(f.svc.RegisterNode(ctx, bob, RegisterNodeRequest{
		ID: bobNode.ID, Owner: bob.ID, TokenHash: domain.SHA256Hex([]byte("bob-node")), AcceptFrom: []domain.ID{bob.ID}, Runtimes: []string{"fake"},
	}))(t)
	unwrap(f.svc.ReportProbe(ctx, bobNode, ReportProbeRequest{
		PoolID: "bob-pool", NodeID: bobNode.ID, Runtime: "fake", Models: []string{"strong"}, OK: true,
		ModelCapabilities: []domain.ModelCapability{{Name: "strong", Tier: domain.TierHigh}},
	}))(t)
	draft := f.draft()
	draft.Owner = bob.ID
	f.wake(f.create())
	f.wake(unwrap(f.svc.CreateDossier(ctx, bob, draft))(t))
	f.wake(f.create())
	f.sweep()

	runs := f.coordinatorRuns()
	equal(t, "coordinator runs", len(runs), 2)
	check(t, f.backingStore().View(ctx, func(r store.Reader) error {
		for _, run := range runs {
			items := unwrap(dispatch.CoordinatorItems(ctx, r, run))(t)
			for _, d := range items {
				equal(t, "owner in one pack", d.Owner, items[0].Owner)
			}
		}
		return nil
	}))
}
