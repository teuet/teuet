package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// TestRunLimitFollowsTheWorkerHeartbeat shows the agent's own words in both views until it drains.
func TestRunLimitFollowsTheWorkerHeartbeat(t *testing.T) {
	ff := newFleetFixture(t)
	beat := func(req HeartbeatRequest, want string) {
		t.Helper()
		req.NodeID = ff.node.ID
		unwrap(ff.svc.Heartbeat(t.Context(), ff.nodeAct, req))(t)
		equal(t, "limit in Now", (*unwrap(ff.svc.Now(t.Context(), owner.ID))(t).Nodes.Value)[0].RunLimit, want)
		equal(t, "limit in Team", unwrap(ff.svc.TeamView(t.Context(), TeamFilter{}))(t).Nodes[0].RunLimit, want)
	}
	worker := HeartbeatRequest{Instance: "worker", Runtimes: []string{"alpha"}, Capacity: &domain.NodeCapacity{Reason: "given limit (1 runs at once)", Memory: "worker 4.00 GiB (recent process tree peaks)"}}
	want := worker.Capacity.Reason + " · " + worker.Capacity.Memory
	beat(worker, want)
	host := "alpha"
	beat(HeartbeatRequest{Instance: "host", HostRuntime: &host}, want)
	worker.Capacity, worker.Draining = nil, true
	beat(worker, "")
}
