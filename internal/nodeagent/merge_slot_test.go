package nodeagent

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// busyRun is a canned worker lease whose adapter blocks in Start until release
// closes, so it occupies its worker slot indefinitely.
func busyRun(id domain.ID, release <-chan struct{}) (domain.Run, func(context.Context, plugin.StartRequest, func(plugin.Event) error) error) {
	run := domain.Run{ID: id, DossierID: ptr(domain.ID("d-" + string(id))), Role: domain.RunWorker, Runtime: "fake", PoolID: "pool", LeaseEpoch: 1}
	start := func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
	}
	return run, start
}

// TestMergeRunLeasesWhenAllSlotsBusy proves a merge lease is claimed and run even
// when every one of the node's worker slots is already busy on a model run (SPEC §4,
// requirement 6): merge runs are short and deterministic and must never wait for a
// model slot, and do not count toward Config.Concurrency. The live incident this
// guards against was a merge run queued for 25+ minutes behind busy worker slots.
func TestMergeRunLeasesWhenAllSlotsBusy(t *testing.T) {
	release := make(chan struct{})
	run1, start1 := busyRun("worker-1", release)
	run2, start2 := busyRun("worker-2", release)
	mergeRun := domain.Run{ID: "merge-1", Role: domain.RunMerge, PoolID: "pool-merge", LeaseEpoch: 1}
	batchJSON, err := json.Marshal(merge.Batch{
		RepoID: "repo-1", TargetRef: "refs/heads/main",
		Candidates: []merge.Candidate{{DossierID: "d-1", IntentRev: 1, RunID: "run-w1", Branch: "fleet/d-1/run-w1", TargetRef: "refs/heads/main"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{
		{Leased: true, Run: &run1, RepoIDs: []domain.ID{"repo"}},
		{Leased: true, Run: &run2, RepoIDs: []domain.ID{"repo"}},
		{Leased: true, Run: &mergeRun, LeaseNonce: "lease-nonce", Brief: string(batchJSON)},
	}}
	var calls atomic.Int64
	rt := &fakeRuntime{startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
		calls.Add(1)
		switch req.RunID {
		case run1.ID:
			return start1(ctx, req, emit)
		case run2.ID:
			return start2(ctx, req, emit)
		default:
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		}
	}}
	host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
	mergeRunner := &fakeMergeRunner{res: merge.RunResult{PublishedOID: "abc123", Committed: []merge.Candidate{{DossierID: "d-1"}}}}

	ag := New(Config{
		NodeID: "node-1", Concurrency: 2, MergeConcurrency: 1,
		HeartbeatInterval: 5 * time.Millisecond, PollInterval: 2 * time.Millisecond,
		Runtimes:  []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool"}},
		RepoRoots: map[domain.ID]string{"repo-1": "/repo/one"},
	}, client, host, &fakeKeystore{}, nil, mergeRunner, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	t.Cleanup(func() {
		close(release)
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})

	// Both worker slots must be occupied by the two busy runs before the merge can
	// prove anything: otherwise an idle worker slot, not the dedicated merge slot,
	// could have claimed it.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if calls.Load() >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker slots never both started (calls=%d)", calls.Load())
		}
	}

	// The merge lease must still be claimed and reported while both worker slots
	// stay busy (release has not been closed yet).
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		client.mu.Lock()
		n := len(client.receipts)
		client.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("merge run was never leased and reported while all worker slots were busy")
		}
	}

	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.receipts) != 1 || client.receipts[0].RunID != mergeRun.ID || client.receipts[0].Outcome != domain.RunSucceeded {
		t.Fatalf("receipts = %+v, want one succeeded merge receipt", client.receipts)
	}
}
