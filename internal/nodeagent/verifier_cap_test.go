package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// blockingVerifier blocks every Verify call until release closes, tracking the peak
// number of calls running at once.
type blockingVerifier struct {
	release chan struct{}

	mu      sync.Mutex
	active  int
	maxSeen int
}

func (v *blockingVerifier) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	v.mu.Lock()
	v.active++
	if v.active > v.maxSeen {
		v.maxSeen = v.active
	}
	v.mu.Unlock()
	select {
	case <-v.release:
	case <-ctx.Done():
	}
	v.mu.Lock()
	v.active--
	v.mu.Unlock()
	return plugin.VerifyResult{Result: domain.VerificationPass}, nil
}

func (v *blockingVerifier) snapshot() (active, maxSeen int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.active, v.maxSeen
}

// verifierRunPull builds a canned lease for a bare verifier run (no worktree, no
// repo) with one trivial required probe: enough to drive executeVerifierRun without
// any Git fixture, since the fake plugin.Verifier never looks at the worktree.
func verifierRunPull(t *testing.T, id domain.ID) kernel.PullLeaseResult {
	t.Helper()
	brief, err := json.Marshal(map[string]any{
		"checks": []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: id, Role: domain.RunVerifier, DossierID: ptr(domain.ID("d-" + string(id))), IntentRev: 1, LeaseEpoch: 1}
	return kernel.PullLeaseResult{Leased: true, Run: &run, Brief: string(brief)}
}

// TestNodeCapsConcurrentVerifiers proves a node never runs more verifier/probe runs
// at once than its configured cap, even with worker slots free to claim more leases
// (SPEC §4, requirement 4: verification that scales) -- the live incident this
// guards against was 9 verifiers running the full suite at once on one node.
func TestNodeCapsConcurrentVerifiers(t *testing.T) {
	const capN = 2
	const queued = 4
	verifier := &blockingVerifier{release: make(chan struct{})}
	var pulls []kernel.PullLeaseResult
	for i := range queued {
		pulls = append(pulls, verifierRunPull(t, domain.ID(fmt.Sprintf("v-%d", i))))
	}
	client := &fakeKernelClient{pulls: pulls}
	ag := New(Config{
		NodeID: "node-1", Concurrency: queued, VerifierConcurrency: capN,
		HeartbeatInterval: 5 * time.Millisecond, PollInterval: 2 * time.Millisecond,
	}, client, nil, nil, nil, nil, verifier, fixedClock{baseTime})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		if active, _ := verifier.snapshot(); active >= capN {
			break
		}
		if time.Now().After(deadline) {
			active, _ := verifier.snapshot()
			t.Fatalf("node never reached its verifier cap of %d (active=%d)", capN, active)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The node has 4 worker slots and 4 verifier runs queued: give it every chance to
	// overshoot the cap before checking the high-water mark.
	time.Sleep(100 * time.Millisecond)
	if _, maxSeen := verifier.snapshot(); maxSeen > capN {
		t.Fatalf("node ran %d verifiers at once, want at most %d", maxSeen, capN)
	}

	close(verifier.release)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		client.mu.Lock()
		n := len(client.receipts)
		client.mu.Unlock()
		if n == queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("receipts = %d, want %d", n, queued)
		}
	}
}

// brokenBaseVerifier reports the same skipped packages on every check, out of order.
type brokenBaseVerifier struct{ packages []string }

func (v brokenBaseVerifier) Verify(context.Context, plugin.VerifyRequest) (plugin.VerifyResult, error) {
	return plugin.VerifyResult{Result: domain.VerificationPass, BrokenOnBase: v.packages}, nil
}

func TestReceiptCarriesPackagesBrokenOnBase(t *testing.T) {
	var many []string
	for i := 29; i >= 0; i-- {
		many = append(many, fmt.Sprintf("example.invalid/alice/p%02d", i))
	}
	for name, tc := range map[string]struct{ reported, want []string }{
		"none":       {nil, nil},
		"sorted":     {[]string{"example.invalid/bob", "example.invalid/alice", "example.invalid/bob"}, []string{"example.invalid/alice", "example.invalid/bob"}},
		"at most 20": {many, slices.Sorted(slices.Values(many))[:domain.MaxPackagesBrokenOnBase]},
	} {
		t.Run(name, func(t *testing.T) {
			pull := verifierRunPull(t, "v-alice")
			ag := New(Config{NodeID: "node-1"}, &fakeKernelClient{}, nil, nil, nil, nil, brokenBaseVerifier{tc.reported}, fixedClock{baseTime}).(*agent)
			receipt := ag.executeVerifierRun(t.Context(), *pull.Run, pull.Brief, nil)
			if receipt.Outcome != domain.RunSucceeded || !slices.Equal(receipt.PackagesBrokenOnBase, tc.want) {
				t.Fatalf("outcome %v packages %v, want %v", receipt.Outcome, receipt.PackagesBrokenOnBase, tc.want)
			}
		})
	}
}
