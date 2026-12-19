package nodeagent

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// A node must never execute a run leased for a runtime it does not actually
// qualify, whatever the kernel's own routing view of the node's declaration says
// (SPEC §4.3, §8.3): it returns the run to the queue for re-routing by ending it
// cleanly, with no error class, so the kernel neither charges it as a lost lease
// nor an attempt.
func TestNodeRefusesRunForUnservedRuntime(t *testing.T) {
	run := domain.Run{
		ID: "run-1", DossierID: ptr(domain.ID("d-1")), Role: domain.RunWorker,
		Runtime: "ghost", PoolID: "pool-1", LeaseEpoch: 3,
	}
	rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{
			Leased:     true,
			Run:        &run,
			Brief:      "work",
			PathClaims: []domain.PathClaim{{RepoID: "repo-1"}},
		}},
	}
	ks := &fakeKeystore{}
	wt := &fakeWorktrees{result: Worktree{Path: "/wt/d-1/run-1", CommonGitDir: "/repo/.git", Branch: "fleet/d-1/run-1"}}
	ag := New(Config{
		NodeID:    "node-1",
		Runtimes:  []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-1"}},
		RepoRoots: map[domain.ID]string{"repo-1": "/repo"},
	}, client, host, ks, wt, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	worked, err := ag.RunOnce(t.Context())
	if !worked || err != nil {
		t.Fatalf("RunOnce = (%v, %v)", worked, err)
	}

	if len(rt.startReqs) != 0 || len(rt.resumeReqs) != 0 {
		t.Fatalf("node must never run a lease for a runtime it does not serve: start=%d resume=%d",
			len(rt.startReqs), len(rt.resumeReqs))
	}
	if len(wt.prepared) != 0 {
		t.Fatalf("node must not touch a worktree for a refused run: %+v", wt.prepared)
	}

	if len(client.receipts) != 1 {
		t.Fatalf("receipts = %d, want 1", len(client.receipts))
	}
	rcpt := client.receipts[0]
	if rcpt.RunID != run.ID || rcpt.LeaseEpoch != run.LeaseEpoch {
		t.Fatalf("receipt identifies the wrong run: %+v", rcpt)
	}
	if rcpt.Outcome != domain.RunCancelled {
		t.Fatalf("Outcome = %q, want %q: not lease_lost, not a failed attempt", rcpt.Outcome, domain.RunCancelled)
	}
	if rcpt.ErrorClass != "" {
		t.Fatalf("ErrorClass = %q, want empty: a refusal must not count as an attempt", rcpt.ErrorClass)
	}
}
