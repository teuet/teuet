package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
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

type slotInspectClient struct {
	*fakeKernelClient
	ordinaryEmpty      chan struct{}
	receipts           chan domain.ID
	heartbeats         chan struct{}
	ordinaryMissedExcl atomic.Bool
}

func (c *slotInspectClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	ordinary := len(req.OnlyRoles) == 0
	if ordinary && !slices.Contains(req.ExcludeRoles, domain.RunVerifier) {
		c.ordinaryMissedExcl.Store(true)
	}
	res, err := c.fakeKernelClient.PullLease(ctx, req)
	if ordinary && !res.Leased {
		select {
		case c.ordinaryEmpty <- struct{}{}:
		default:
		}
	}
	return res, err
}

func (c *slotInspectClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	run, err := c.fakeKernelClient.RecordReceipt(ctx, req)
	c.receipts <- req.RunID
	return run, err
}

func (c *slotInspectClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	res, err := c.fakeKernelClient.Heartbeat(ctx, req)
	select {
	case c.heartbeats <- struct{}{}:
	default:
	}
	return res, err
}

// TestVerifierHasItsOwnSlots proves verifier runs execute in dedicated slots on top of
// ordinary concurrency, an ordinary slot never claims a verifier, a second verifier waits
// at limit 1, and live changes to verifier_concurrency apply in both directions (SPEC §4.11).
func TestVerifierHasItsOwnSlots(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, NodeConfigName)
	const rtJSON = `{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}`
	writeConfigFile(t, cfgPath, `{"concurrency":1,"verifier_concurrency":1,"runtimes":[`+rtJSON+`]}`)

	workerStarted := make(chan struct{})
	workerRelease := make(chan struct{})
	workerRun := domain.Run{ID: "worker-alice", DossierID: ptr(domain.ID("d-alice")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}
	rt := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true},
		startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			close(workerStarted)
			select {
			case <-workerRelease:
			case <-ctx.Done():
				return ctx.Err()
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd-alice": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}},
	}

	gate := newPerRunGate("v-alice", "v-bob", "v-alice-2")
	t.Cleanup(gate.releaseAll)
	verifier := &gatedVerifier{gate: gate}

	client := &slotInspectClient{
		fakeKernelClient: &fakeKernelClient{pulls: []kernel.PullLeaseResult{
			{Leased: true, Run: &workerRun, RepoIDs: []domain.ID{"repo"}},
			gatedVerifierPull(t, "v-alice"),
			gatedVerifierPull(t, "v-bob"),
			gatedVerifierPull(t, "v-alice-2"),
		}},
		ordinaryEmpty: make(chan struct{}, 1),
		receipts:      make(chan domain.ID, 8),
		heartbeats:    make(chan struct{}, 1),
	}

	ag := New(Config{
		NodeConfig: NodeConfig{
			Concurrency:         1,
			VerifierConcurrency: 1,
			Runtimes:            []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
		},
		NodeID: "node-alice", ConfigFile: cfgPath,
		HeartbeatInterval: 5 * time.Millisecond, PollInterval: 2 * time.Millisecond,
	}, client, host, &fakeKeystore{}, nil, nil, verifier, fixedClock{baseTime}).(*agent)
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	t.Cleanup(func() {
		select {
		case <-workerRelease:
		default:
			close(workerRelease)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})

	// With concurrency 1, the model run and first verifier run execute at the same time.
	<-workerStarted
	v1 := <-gate.started

	// Finish the model run so the ordinary slot is free and polls while two verifiers remain queued.
	close(workerRelease)
	if id := <-client.receipts; id != workerRun.ID {
		t.Fatalf("first receipt = %s, want %s", id, workerRun.ID)
	}
	<-client.ordinaryEmpty
	if gate.activeCount() != 1 {
		t.Fatalf("active verifiers = %d at limit 1, want 1", gate.activeCount())
	}
	select {
	case id := <-gate.started:
		t.Fatalf("second verifier %s started while limit was 1", id)
	default:
	}

	// Raise verifier_concurrency to 2 (above concurrency 1): second verifier starts immediately.
	writeConfigFile(t, cfgPath, `{"concurrency":1,"verifier_concurrency":2,"runtimes":[`+rtJSON+`]}`)
	v2 := <-gate.started

	// Lower verifier_concurrency back to 1 while both verifiers are running.
	writeConfigFile(t, cfgPath, `{"concurrency":1,"verifier_concurrency":1,"runtimes":[`+rtJSON+`]}`)
	for {
		<-client.heartbeats
		ag.mu.Lock()
		limit := ag.verifierConfigured
		ag.mu.Unlock()
		if limit == 1 {
			break
		}
	}

	// Finishing v1 leaves v2 running (1 >= 1), so v3 must wait until v2 ends.
	gate.release(v1)
	if id := <-client.receipts; id != v1 {
		t.Fatalf("receipt = %s, want %s", id, v1)
	}
	for {
		<-client.heartbeats
		ag.mu.Lock()
		active := ag.activeVerifiers
		ag.mu.Unlock()
		if active == 1 {
			break
		}
	}
	<-client.heartbeats
	select {
	case id := <-gate.started:
		t.Fatalf("third verifier %s started while limit was lowered to 1", id)
	default:
	}

	// Finishing v2 frees the sole verifier slot for v3.
	gate.release(v2)
	if id := <-client.receipts; id != v2 {
		t.Fatalf("receipt = %s, want %s", id, v2)
	}
	v3 := <-gate.started
	gate.release(v3)
	if id := <-client.receipts; id != v3 {
		t.Fatalf("receipt = %s, want %s", id, v3)
	}

	if client.ordinaryMissedExcl.Load() {
		t.Fatal("ordinary slot issued PullLease without excluding RunVerifier")
	}
}
