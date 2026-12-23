package kernel

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

// TestNodeRunSyncsDeclaredRuntimes covers requirement 1: `teuet node run` syncs the node's own
// declaration's runtimes to the runtimes it was started with, using its node token, and routing
// then follows that synced declaration (SPEC §9.3).
func TestNodeRunSyncsDeclaredRuntimes(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.SetRollingCap(ctx, owner, SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}))(t)

	// The node joined with --runtime claude only.
	node := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-codex", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-codex-token")),
		AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"claude"}, Capabilities: []string{"git"},
	}))(t)
	nodeAct := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}

	// `teuet node run --runtime claude... --runtime codex...` syncs its declaration after
	// runtime qualification, using its own node token.
	updated := unwrap(ff.svc.SyncNodeDeclaration(ctx, nodeAct, SyncNodeDeclarationRequest{
		NodeID: node.ID, Runtimes: []string{"claude", "codex"}, Repos: []domain.ID{},
	}))(t)
	if !slices.Equal(updated.Runtimes, []string{"claude", "codex"}) {
		t.Fatalf("runtimes = %v, want [claude codex]", updated.Runtimes)
	}
	equal(t, "rev advances on a real change", updated.Rev, node.Rev+1)

	// Re-syncing the same set is a no-op: no rev bump, no event.
	beforeEvents := len(ff.db.tx.events)
	same := unwrap(ff.svc.SyncNodeDeclaration(ctx, nodeAct, SyncNodeDeclarationRequest{
		NodeID: node.ID, Runtimes: []string{"codex", "claude"}, Repos: []domain.ID{},
	}))(t)
	equal(t, "no-op keeps rev", same.Rev, updated.Rev)
	equal(t, "no-op writes no event", len(ff.db.tx.events), beforeEvents)

	// Only codex serves this pool; it is routed to the node once codex joins its declaration.
	unwrap(ff.svc.ReportProbe(ctx, nodeAct, ReportProbeRequest{
		PoolID: "pool-codex", NodeID: node.ID, Runtime: "codex", Models: []string{"codex-model"}, OK: true,
	}))(t)

	d := ff.create()
	check(t, ff.svc.Sweep(ctx))
	lease := unwrap(ff.svc.PullLease(ctx, nodeAct, PullLeaseRequest{NodeID: node.ID}))(t)
	if !lease.Leased {
		t.Fatalf("expected the codex-only dossier %s to be routed to the synced node", d.ID)
	}
}

// TestNodeTokenCannotWidenOtherDeclarationFields covers requirement 2: a node token cannot
// change another node's declaration, and cannot touch any declaration field beyond its own
// runtimes and repositories (SPEC §9.3).
func TestNodeTokenCannotWidenOtherDeclarationFields(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()

	other := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-other", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-other-token")),
		AcceptFrom: []domain.ID{owner.ID}, Runtimes: []string{"claude"}, Capabilities: []string{"git"},
	}))(t)

	// node-1's token cannot sync node-other's declaration.
	_, err := ff.svc.SyncNodeDeclaration(ctx, ff.nodeAct, SyncNodeDeclarationRequest{
		NodeID: other.ID, Runtimes: []string{"claude", "codex"}, Repos: []domain.ID{},
	})
	equal(t, "cross-node sync forbidden", errors.Is(err, ErrForbidden), true)

	// A human token, not a node token, cannot use this node-only path either.
	_, err = ff.svc.SyncNodeDeclaration(ctx, owner, SyncNodeDeclarationRequest{
		NodeID: ff.node.ID, Runtimes: []string{"fake", "codex"}, Repos: []domain.ID{},
	})
	equal(t, "human token forbidden on the node-only path", errors.Is(err, ErrForbidden), true)

	// A node from before the report named repositories must not withdraw them all.
	_, err = ff.svc.SyncNodeDeclaration(ctx, ff.nodeAct, SyncNodeDeclarationRequest{NodeID: ff.node.ID, Runtimes: []string{"fake"}})
	equal(t, "missing repository list refused", errors.Is(err, ErrInvalid), true)

	ff.db.tx.repositories = []domain.Repository{{ID: "repo-1"}, {ID: "repo-2"}}
	// A report changes only runtimes and repositories, and the event names both.
	updated := unwrap(ff.svc.SyncNodeDeclaration(ctx, ff.nodeAct, SyncNodeDeclarationRequest{
		NodeID: ff.node.ID, Runtimes: []string{"fake", "codex"}, Repos: []domain.ID{"repo-1", "repo-2"},
	}))(t)
	want := ff.node
	want.Rev, want.Runtimes, want.Repos = ff.node.Rev+1, []string{"codex", "fake"}, []domain.ID{"repo-1", "repo-2"}
	if !reflect.DeepEqual(updated, want) {
		t.Fatalf("node = %+v, want %+v", updated, want)
	}
	event := ff.db.tx.events[len(ff.db.tx.events)-1]
	equal(t, "event", event.Kind, domain.EventNodeDeclarationChanged)
	equal(t, "changed fields", len(event.Detail.Changes), 2)
}
