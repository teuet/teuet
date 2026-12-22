package kernel

import (
	"context"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// A pull that found nothing means room until the node misses its next one; a filled pull means
// full. Merge-only and acceptance pulls say nothing about model runs.
func TestEmptyPullMeansRoom(t *testing.T) {
	ff := newFleetFixture(t)
	start := ff.clock.at
	var idle map[domain.ID]bool
	leased := false
	ff.svc.(*service).cfg.Dispatch.(*fakeDispatch).pullFn = func(_ context.Context, _ store.Tx, req dispatch.PullRequest) (dispatch.PullResult, error) {
		idle = req.Idle
		return dispatch.PullResult{Leased: leased, Run: &domain.Run{Role: domain.RunCoordinator}}, nil
	}
	target := dispatch.AcceptanceTarget{Role: domain.RunVerifier, DossierID: "item", IntentRev: 1, ArtifactSHA256: domain.SHA256Hex([]byte("delivery"))}
	for _, step := range []struct {
		name   string
		after  time.Duration
		req    PullLeaseRequest
		leased bool
		want   bool // the node had room before this pull
	}{
		{name: "nothing known after a start"},
		{name: "last pull was empty", after: time.Second, want: true},
		{name: "next pull 32 s later", after: 33 * time.Second, want: true},
		{name: "missed pull", after: 70 * time.Second},
		{name: "filled pull", after: 71 * time.Second, leased: true, want: true},
		{name: "merge-only pull after a filled one", after: 72 * time.Second, req: PullLeaseRequest{OnlyRoles: []domain.RunRole{domain.RunMerge}}},
		{name: "acceptance pull", after: 73 * time.Second, req: PullLeaseRequest{Target: &target}},
		{name: "still full", after: 74 * time.Second, req: PullLeaseRequest{ExcludeRoles: []domain.RunRole{domain.RunVerifier}}},
		{name: "empty pull without verifiers counts", after: 75 * time.Second, want: true},
	} {
		ff.clock.at, leased = start.Add(step.after), step.leased
		step.req.NodeID = ff.node.ID
		unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, step.req))(t)
		equal(t, step.name, idle[ff.node.ID], step.want)
	}
}
