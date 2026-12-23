package kernel

import "testing"

// TestRunLimitFollowsTheWorkerHeartbeat shows the agent's own words in both views until it drains.
func TestRunLimitFollowsTheWorkerHeartbeat(t *testing.T) {
	ff := newFleetFixture(t)
	beat := func(req HeartbeatRequest, want string) {
		t.Helper()
		req.NodeID = ff.node.ID
		unwrap(ff.svc.Heartbeat(t.Context(), ff.nodeAct, req))(t)
		equal(t, "limit in Now", (*unwrap(ff.svc.Now(t.Context()))(t).Nodes.Value)[0].RunLimit, want)
		equal(t, "limit in Team", unwrap(ff.svc.TeamView(t.Context(), TeamFilter{}))(t).Nodes[0].RunLimit, want)
	}
	worker := HeartbeatRequest{Instance: "worker", Runtimes: []string{"alpha"}, RunLimit: "given limit (1 runs at once)"}
	beat(worker, worker.RunLimit)
	host := "alpha"
	beat(HeartbeatRequest{Instance: "host", HostRuntime: &host}, worker.RunLimit)
	worker.RunLimit, worker.Draining = "", true
	beat(worker, "")
}
