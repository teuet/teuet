package kernel

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

func TestDrainingNodeIsNotOnline(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Draining: true}))(t)
	view := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	node := (*view.Nodes.Value)[0]
	if node.Healthy || node.Online() || *view.NodeHealth.Value != 0 {
		t.Fatalf("draining node: healthy=%v online=%v count=%d", node.Healthy, node.Online(), *view.NodeHealth.Value)
	}
	equal(t, "drain heartbeat still recorded", *node.LastHeartbeat.Value, ff.clock.at)
	team := unwrap(ff.svc.TeamView(ctx, TeamFilter{}))(t)
	equal(t, "team shows draining worker offline", team.Nodes[0].Online(), false)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID}))(t)
	view = unwrap(ff.svc.Now(ctx, owner.ID))(t)
	equal(t, "worker accepts work again", (*view.Nodes.Value)[0].Healthy, true)
}

func TestDrainedWorkerLeavesSupervisorOnline(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Instance: "worker", Draining: true}))(t)
	unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID, Instance: "supervisor", Hosting: true}))(t)
	view := unwrap(ff.svc.Now(ctx, owner.ID))(t)
	node := (*view.Nodes.Value)[0]
	equal(t, "drained worker takes no work", node.Healthy, false)
	equal(t, "supervisor-only status", node.SupervisorOnly, true)
	equal(t, "online node count", *view.NodeHealth.Value, 1)
}

func TestRetireNodeDrainsLeaseAndRevokesTokens(t *testing.T) {
	for _, end := range []string{"completion", "expiry"} {
		t.Run(end, func(t *testing.T) {
			ff := newFleetFixture(t)
			ctx := t.Context()
			request := RetireNodeRequest{NodeID: ff.node.ID, Reason: "decommissioned"}
			for _, actor := range []domain.Principal{ff.nodeAct, {ID: "another-human", Kind: domain.PrincipalHuman}, {ID: owner.ID, Kind: domain.PrincipalL3}} {
				if err := ff.svc.RetireNode(ctx, actor, request); !errors.Is(err, ErrForbidden) {
					t.Fatalf("retirement by %v = %v, want ErrForbidden", actor, err)
				}
			}

			extra := IssueTokenRequest{Principal: ff.nodeAct, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("secondary node credential"))}
			unwrap(ff.svc.IssueToken(ctx, owner, extra))(t)
			unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
			check(t, ff.svc.Sweep(ctx))
			pull := PullLeaseRequest{NodeID: ff.node.ID}
			leased := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, pull))(t)
			if !leased.Leased {
				t.Fatal("expected a lease before retirement")
			}
			run := leased.Run
			unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t)
			check(t, ff.svc.Sweep(ctx))

			check(t, ff.svc.RetireNode(ctx, owner, request))
			check(t, ff.svc.RetireNode(ctx, owner, request))
			events := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}}))(t)
			equal(t, "one retirement event", len(events), 1)
			equal(t, "retired node ID", events[0].EntityID, ff.node.ID)
			equal(t, "retirement actor", events[0].Actor, owner)
			equal(t, "retirement reason", events[0].Detail.ReasonCode, request.Reason)
			equal(t, "retired node cannot pull queued work", unwrap(ff.svc.PullLease(ctx, ff.nodeAct, pull))(t).Leased, false)
			for _, hash := range []domain.Hash{ff.node.TokenHash, extra.TokenHash} {
				auth := unwrap(ff.svc.AuthenticateToken(ctx, hash))(t)
				equal(t, "node token authenticates while draining", auth.Principal, ff.nodeAct)
			}

			if end == "completion" {
				ff.clock.at = ff.clock.at.Add(30 * time.Second)
				unwrap(ff.svc.Heartbeat(ctx, ff.nodeAct, HeartbeatRequest{NodeID: ff.node.ID,
					Leases: []domain.LeaseHeartbeat{{RunID: run.ID, LeaseEpoch: run.LeaseEpoch}},
				}))(t)
				ff.clock.advanceWithSweeps(t, ff.svc, *run.LeaseExpiresAt)
				finished := unwrap(ff.svc.RecordReceipt(ctx, ff.nodeAct, bundleReceipt(t, *run, "retiring node delivery")))(t)
				equal(t, "lease completed at the original epoch", finished.LeaseEpoch, run.LeaseEpoch)
				equal(t, "receipt succeeded", *finished.Outcome, domain.RunSucceeded)
			} else {
				ff.clock.advanceWithSweeps(t, ff.svc, *run.LeaseExpiresAt)
				check(t, ff.svc.Sweep(ctx))
				lost := unwrap(ff.db.tx.Run(ctx, run.ID))(t)
				equal(t, "lease expired normally", *lost.Outcome, domain.RunLeaseLost)
			}

			for _, hash := range []domain.Hash{ff.node.TokenHash, extra.TokenHash} {
				if _, err := ff.svc.AuthenticateToken(ctx, hash); !errors.Is(err, ErrForbidden) {
					t.Fatalf("drained node token authentication = %v, want ErrForbidden", err)
				}
			}
			revocations := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventTokenRevoked}}))(t)
			equal(t, "both tokens revoked through the ledger", len(revocations), 2)
			extra.TokenHash = domain.SHA256Hex([]byte("replacement node credential"))
			if _, err := ff.svc.IssueToken(ctx, owner, extra); !errors.Is(err, ErrForbidden) {
				t.Fatalf("issuing token for retired node = %v, want ErrForbidden", err)
			}
		})
	}
}

// TestTeamOwnerRetiresLostNodeOfOtherMember: the team owner (the first human to
// write to the ledger, established here by newFleetFixture's CreateObjective as
// `owner`) may retire another member's node once it is lost or was never
// heartbeated, even though only that member could retire it while live.
func TestTeamOwnerRetiresLostNodeOfOtherMember(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	member := domain.ID("member-2")

	t.Run("never heartbeated", func(t *testing.T) {
		node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
			ID: "node-never-hb", Owner: member, TokenHash: domain.SHA256Hex([]byte("member-2 node token A")),
		}))(t)
		check(t, ff.svc.RetireNode(ctx, owner, RetireNodeRequest{NodeID: node.ID, Reason: "stale, never came up"}))
		events := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}}))(t)
		equal(t, "one retirement event for this node", len(slices.DeleteFunc(events, func(ev domain.AuditRow) bool { return ev.EntityID != node.ID })), 1)
	})

	t.Run("lost_at set", func(t *testing.T) {
		node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
			ID: "node-lost", Owner: member, TokenHash: domain.SHA256Hex([]byte("member-2 node token B")),
		}))(t)
		nodeAct := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
		unwrap(ff.svc.Heartbeat(ctx, nodeAct, HeartbeatRequest{NodeID: node.ID}))(t)
		lost := node
		now := ff.clock.at
		lost.LostAt = &now
		ff.db.tx.nodes[node.ID] = lost

		check(t, ff.svc.RetireNode(ctx, owner, RetireNodeRequest{NodeID: node.ID, Reason: "lost for days"}))
		events := unwrap(ff.svc.Audit(ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventNodeRetired}}))(t)
		var found bool
		for _, ev := range events {
			if ev.EntityID == node.ID {
				found = true
				equal(t, "retirement recorded the team owner as actor", ev.Actor, owner)
			}
		}
		equal(t, "lost node retired", found, true)
	})
}

// TestTeamOwnerCannotRetireLiveNodeOfOtherMember: a live node of another member
// stays owner-only, even for the team owner.
func TestTeamOwnerCannotRetireLiveNodeOfOtherMember(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	member := domain.ID("member-2")
	node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-live", Owner: member, TokenHash: domain.SHA256Hex([]byte("member-2 node token C")),
	}))(t)
	nodeAct := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	unwrap(ff.svc.Heartbeat(ctx, nodeAct, HeartbeatRequest{NodeID: node.ID}))(t)

	if err := ff.svc.RetireNode(ctx, owner, RetireNodeRequest{NodeID: node.ID, Reason: "cleanup"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("team owner retiring another member's live node = %v, want ErrForbidden", err)
	}
	memberAct := domain.Principal{ID: member, Kind: domain.PrincipalHuman}
	if err := ff.svc.RetireNode(ctx, memberAct, RetireNodeRequest{NodeID: node.ID, Reason: "cleanup"}); err != nil {
		t.Fatalf("node's own owner retiring its live node = %v, want nil", err)
	}
}
