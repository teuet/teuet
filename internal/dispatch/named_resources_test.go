package dispatch

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestNamedResourceDispatchOrder(t *testing.T) {
	for _, tc := range []struct {
		name        string
		held        int
		waiting     bool
		alternative bool
		repository  bool
		want        domain.ID
	}{
		{"full", 1, true, true, false, "run-2"},
		{"free", 0, true, true, false, "run-1"},
		{"nobody waiting", 1, false, true, false, "run-1"},
		{"no alternative", 1, true, false, false, "run-1"},
		{"repository majority", 1, true, true, true, "run-2"},
		{"repository tie", 1, true, true, true, "run-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChoiceFleet(t)
			f.online("bob", false)
			f.queue("run-1")
			if tc.alternative {
				f.queue("run-2")
			}
			measured := func(id, item domain.ID, seconds float64) {
				f.ended(id, item, "alice", "codex")
				run := f.tx.runs[id]
				run.MemoryRepo = "repo-1"
				run.Resources = &domain.RunResources{Named: map[string]domain.NamedResourceUsage{
					"compile": {HeldSeconds: seconds, WaitSeconds: 1},
				}}
				f.tx.runs[id] = run
			}
			if tc.repository {
				measured("past-a", "item-a", 5)
				if tc.want == "run-2" {
					measured("past-b", "item-b", 5)
				}
				measured("past-c", "item-run-2", 0)
				item := f.tx.dossiers["item-run-1"]
				item.First = &domain.Setting{By: domain.Principal{Kind: domain.PrincipalHuman}, At: f.now}
				f.tx.dossiers[item.ID] = item
			} else {
				measured("past", "item-run-1", 5)
			}
			status := domain.NamedResourceStatus{Total: 1, Held: tc.held}
			if tc.waiting {
				f.tx.runs["waiting"] = domain.Run{ID: "waiting", Role: domain.RunWorker, NodeID: "alice", LeaseEpoch: 1,
					QueuedAt: f.now.Add(-time.Minute), LeaseExpiresAt: new(f.now.Add(LeaseTTL))}
				status.Waiting = []domain.ID{"waiting"}
			}
			resources := map[string]domain.NamedResourceStatus{"compile": status}
			f.tx.beats = []domain.NodeHeartbeat{{NodeID: "alice", LastSeenAt: f.now,
				Capacity: &domain.NodeCapacity{Active: 1, More: 1, NamedResources: resources}}}
			if tc.want == "run-2" {
				f.reason(0, `waiting for resource "compile" on alice`)
			} else {
				f.reason(0, "")
			}
			f.leases("alice", tc.want, 0)
			if tc.want == "run-2" {
				req := PullRequest{NodeID: "alice", Now: f.now.Add(time.Second), Capacity: &domain.NodeCapacity{
					Active: 2, More: 1, NamedResources: map[string]domain.NamedResourceStatus{"compile": {Total: 1}},
				}}
				res, err := f.s.Pull(t.Context(), f.tx, req)
				if err != nil || res.Run == nil || res.Run.ID != "run-1" {
					t.Fatalf("pull after release = %+v, %v, want run-1", res.Run, err)
				}
			}
		})
	}
}
