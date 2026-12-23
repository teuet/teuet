package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

// withRepo adds the checkout of "repo" to a node.json.
func withRepo(config, root string) string {
	return fmt.Sprintf(`{"repo_roots":{"repo":%q},`, root) + strings.TrimPrefix(config, "{")
}

func writeConfigFile(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestConfigChangeAppliesWhileRunning(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, NodeConfigName)
	repo := testRepository(t)
	wtBase := t.TempDir()

	initialJSON := `{"concurrency":2,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice","models":[{"name":"m1","tier":"mid","cost":1.0}]}]}`
	writeConfigFile(t, cfgPath, withRepo(initialJSON, repo))

	aliceStarted := make(chan plugin.StartRequest, 2)
	aliceRelease := make(chan struct{})
	bobStarted := make(chan plugin.StartRequest, 2)
	bobRelease := make(chan struct{})

	aliceRT := &fakeRuntime{
		hs:        plugin.Handshake{InstructionSurfaceDigest: "digest-alice"},
		probeResp: plugin.ProbeResponse{OK: true, RemainingPercent: ptr(80.0)},
		startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			aliceStarted <- req
			select {
			case <-aliceRelease:
			case <-ctx.Done():
				return ctx.Err()
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	bobRT := &fakeRuntime{
		hs:        plugin.Handshake{InstructionSurfaceDigest: "digest-bob"},
		probeResp: plugin.ProbeResponse{OK: true, RemainingPercent: ptr(90.0)},
		startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
			bobStarted <- req
			select {
			case <-bobRelease:
			case <-ctx.Done():
				return ctx.Err()
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
		},
	}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{
			"cmd-alice": aliceRT,
			"cmd-bob":   bobRT,
		},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"cmd-alice": {Passed: true},
			"cmd-bob":   {Passed: true},
		},
	}

	client := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{
			Leased:     true,
			PathClaims: []domain.PathClaim{{RepoID: "repo"}},
			Run: &domain.Run{
				ID: "run-alice-1", DossierID: ptr(domain.ID("d-alice-1")), Role: domain.RunWorker,
				Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1,
			},
		}},
	}
	var stderr syncBuffer
	ag := New(Config{
		NodeID:            "node-alice",
		Concurrency:       2,
		HeartbeatInterval: 5 * time.Millisecond,
		PollInterval:      2 * time.Millisecond,
		Runtimes: []RuntimeSpec{{
			Name: "alice", Command: "cmd-alice", PoolID: "pool-alice",
			Models: []string{"m1"}, ModelCapabilities: []domain.ModelCapability{{Name: "m1", Tier: domain.TierMid, Cost: ptr(1.0)}},
		}},
		RepoRoots:  map[domain.ID]string{"repo": repo},
		ConfigFile: cfgPath,
		Stderr:     &stderr,
	}, client, host, &fakeKeystore{}, NewGitWorktreeManager(wtBase), nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})

	// Wait for alice's run to start and hold aliceRT.
	select {
	case <-aliceStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for alice run to start")
	}

	// 1. Add bob and change alice's models, tier, cost, tags, and reserve while alice's run is in flight.
	updatedJSON := `{"concurrency":2,"runtimes":[
		{"name":"alice","command":"cmd-alice","pool_id":"pool-alice","reserve":15,"models":[{"name":"m2","tier":"strong","cost":3.5,"tags":["review"]}]},
		{"name":"bob","command":"cmd-bob","pool_id":"pool-bob","models":[{"name":"b1","tier":"low","cost":0.5}]}
	]}`
	writeConfigFile(t, cfgPath, withRepo(updatedJSON, repo))

	waitUntil(t, "heartbeat with alice and bob", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.heartbeats) == 0 {
			return false
		}
		hb := client.heartbeats[len(client.heartbeats)-1]
		return slices.Equal(hb.Runtimes, []string{"alice", "bob"}) &&
			slices.Equal(hb.PoolIDs, []domain.ID{"pool-alice", "pool-bob"}) &&
			hb.ConfigError == ""
	})

	// Verify updated alice probe (model m2, strong, cost 3.5, tag review, reserve 15 -> 80-15=65%) and bob probe.
	waitUntil(t, "updated alice and bob probes", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		var gotAlice, gotBob bool
		for _, p := range client.probes {
			if p.PoolID == "pool-alice" && slices.Equal(p.Models, []string{"m2"}) &&
				len(p.ModelCapabilities) == 1 && p.ModelCapabilities[0].Tier == domain.TierStrong &&
				p.ModelCapabilities[0].Cost != nil && *p.ModelCapabilities[0].Cost == 3.5 &&
				slices.Equal(p.ModelCapabilities[0].Tags, []string{"review"}) &&
				p.ReservePercent != nil && *p.ReservePercent == 15 &&
				p.RemainingPercent != nil && *p.RemainingPercent == 65 {
				gotAlice = true
			}
			if p.PoolID == "pool-bob" && p.OK && slices.Equal(p.Models, []string{"b1"}) {
				gotBob = true
			}
		}
		return gotAlice && gotBob
	})

	// 2. Remove alice while alice's run is still in progress; bob stays and takes new work.
	removedJSON := `{"concurrency":2,"runtimes":[{"name":"bob","command":"cmd-bob","pool_id":"pool-bob","models":[{"name":"b1","tier":"low","cost":0.5}]}]}`
	writeConfigFile(t, cfgPath, withRepo(removedJSON, repo))

	waitUntil(t, "heartbeat with only bob", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.heartbeats) == 0 {
			return false
		}
		hb := client.heartbeats[len(client.heartbeats)-1]
		return slices.Equal(hb.Runtimes, []string{"bob"}) &&
			slices.Equal(hb.PoolIDs, []domain.ID{"pool-bob"}) &&
			hb.ConfigError == ""
	})

	// Alice's adapter must still be open while its in-progress run has not finished.
	aliceRT.mu.Lock()
	aliceClosedEarly := aliceRT.closed
	aliceRT.mu.Unlock()
	if aliceClosedEarly {
		t.Fatal("alice adapter was closed while its run was still in progress")
	}

	// Enqueue a bob run and a late alice run (which must be refused since alice was removed).
	client.mu.Lock()
	client.pulls = append(client.pulls,
		kernel.PullLeaseResult{
			Leased:     true,
			PathClaims: []domain.PathClaim{{RepoID: "repo"}},
			Run: &domain.Run{
				ID: "run-bob-1", DossierID: ptr(domain.ID("d-bob-1")), Role: domain.RunWorker,
				Runtime: "bob", PoolID: "pool-bob", LeaseEpoch: 1,
			},
		},
		kernel.PullLeaseResult{
			Leased:     true,
			PathClaims: []domain.PathClaim{{RepoID: "repo"}},
			Run: &domain.Run{
				ID: "run-alice-late", DossierID: ptr(domain.ID("d-alice-2")), Role: domain.RunWorker,
				Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1,
			},
		},
	)
	client.mu.Unlock()
	ag.(*agent).resetLeasePolls()

	select {
	case <-bobStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bob run to start")
	}

	// Finish both in-progress runs.
	close(aliceRelease)
	close(bobRelease)

	waitUntil(t, "all three receipts", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.receipts) == 3
	})

	// After alice's run ends, its retired adapter must be closed.
	waitUntil(t, "retired alice adapter closed", func() bool {
		aliceRT.mu.Lock()
		defer aliceRT.mu.Unlock()
		return aliceRT.closed
	})

	client.mu.Lock()
	defer client.mu.Unlock()
	outcomes := make(map[domain.ID]kernel.RunReceipt, len(client.receipts))
	for _, r := range client.receipts {
		outcomes[r.RunID] = r
	}
	if r := outcomes["run-alice-1"]; r.Outcome != domain.RunSucceeded || r.InstructionSurfaceDigest != "digest-alice" {
		t.Fatalf("in-progress alice receipt = %+v, want succeeded with digest-alice", r)
	}
	if r := outcomes["run-bob-1"]; r.Outcome != domain.RunSucceeded || r.InstructionSurfaceDigest != "digest-bob" {
		t.Fatalf("bob receipt = %+v, want succeeded with digest-bob", r)
	}
	if r := outcomes["run-alice-late"]; r.Outcome != domain.RunCancelled || r.ErrorClass != "" {
		t.Fatalf("late alice receipt = %+v, want clean refusal", r)
	}
	if strings.Contains(stderr.String(), "failed") {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
}

type perRunGate struct {
	mu      sync.Mutex
	gates   map[domain.ID]chan struct{}
	started chan domain.ID
	active  int
	maxSeen int
}

func newPerRunGate(ids ...domain.ID) *perRunGate {
	g := &perRunGate{gates: make(map[domain.ID]chan struct{}, len(ids)), started: make(chan domain.ID, len(ids))}
	for _, id := range ids {
		g.gates[id] = make(chan struct{})
	}
	return g
}

func (g *perRunGate) enter(ctx context.Context, id domain.ID) {
	g.mu.Lock()
	g.active++
	if g.active > g.maxSeen {
		g.maxSeen = g.active
	}
	ch := g.gates[id]
	g.mu.Unlock()
	g.started <- id
	select {
	case <-ch:
	case <-ctx.Done():
	}
	g.mu.Lock()
	g.active--
	g.mu.Unlock()
}

func (g *perRunGate) release(id domain.ID) {
	close(g.gates[id])
}

func (g *perRunGate) releaseAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, ch := range g.gates {
		select {
		case <-ch:
		default:
			close(ch)
		}
		delete(g.gates, id)
	}
}

func (g *perRunGate) activeCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

type gatedVerifier struct {
	gate *perRunGate
}

func (v *gatedVerifier) Verify(ctx context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
	v.gate.enter(ctx, req.RunID)
	return plugin.VerifyResult{Result: domain.VerificationPass}, nil
}

func gatedVerifierPull(t *testing.T, id domain.ID) kernel.PullLeaseResult {
	t.Helper()
	brief, err := json.Marshal(map[string]any{
		"checks": []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: string(id), Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	run := domain.Run{ID: id, Role: domain.RunVerifier, DossierID: ptr(domain.ID("d-" + string(id))), IntentRev: 1, LeaseEpoch: 1}
	return kernel.PullLeaseResult{Leased: true, Run: &run, Brief: string(brief)}
}

func TestConcurrencyChangeKeepsRunningWork(t *testing.T) {
	t.Run("worker concurrency lowers and raises", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, NodeConfigName)
		repo := testRepository(t)
		wtBase := t.TempDir()

		writeConfigFile(t, cfgPath, withRepo(`{"concurrency":2,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`, repo))

		ids := []domain.ID{"w-1", "w-2", "w-3", "w-4"}
		gate := newPerRunGate(ids...)
		t.Cleanup(gate.releaseAll)

		var pulls []kernel.PullLeaseResult
		for _, id := range ids {
			pulls = append(pulls, kernel.PullLeaseResult{
				Leased:     true,
				PathClaims: []domain.PathClaim{{RepoID: "repo"}},
				Run:        &domain.Run{ID: id, DossierID: ptr(domain.ID("d-" + string(id))), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1},
			})
		}
		client := &fakeKernelClient{pulls: pulls}
		rt := &fakeRuntime{
			probeResp: plugin.ProbeResponse{OK: true},
			startHandler: func(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
				gate.enter(ctx, req.RunID)
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
			},
		}
		host := &fakeHost{
			runtimes:   map[string]*fakeRuntime{"cmd-alice": rt},
			qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}},
		}
		ag := New(Config{
			NodeID: "node-alice", Concurrency: 2, HeartbeatInterval: 5 * time.Millisecond, PollInterval: 2 * time.Millisecond,
			Runtimes:   []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
			RepoRoots:  map[domain.ID]string{"repo": repo},
			ConfigFile: cfgPath,
		}, client, host, &fakeKeystore{}, NewGitWorktreeManager(wtBase), nil, nil, fixedClock{baseTime}).(*agent)
		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx, ctx) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Run = %v", err)
			}
		})

		first := <-gate.started
		second := <-gate.started

		// Lower concurrency to 1 while 2 runs are active.
		writeConfigFile(t, cfgPath, withRepo(`{"concurrency":1,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`, repo))
		waitUntil(t, "concurrency lowered to 1", func() bool {
			ag.mu.Lock()
			defer ag.mu.Unlock()
			return ag.concurrency == 1
		})

		// Finish one run: the other is still active (1 >= 1), so no 3rd run may start yet.
		gate.release(first)
		waitUntil(t, "first receipt recorded", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.receipts) == 1
		})
		// Wait for at least two heartbeats to confirm no 3rd run starts while second is running.
		hbBefore := len(client.heartbeats)
		waitUntil(t, "two heartbeats while second still runs", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.heartbeats) >= hbBefore+2
		})
		if gate.activeCount() != 1 {
			t.Fatalf("active workers = %d while lowered to 1, want 1", gate.activeCount())
		}

		// Finish second run: now third run starts under limit 1.
		gate.release(second)
		third := <-gate.started
		waitUntil(t, "second receipt recorded", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.receipts) == 2
		})
		if gate.activeCount() != 1 {
			t.Fatalf("active workers = %d under limit 1, want 1", gate.activeCount())
		}

		// Raise concurrency to 2: fourth run must start at once while third is still running.
		writeConfigFile(t, cfgPath, withRepo(`{"concurrency":2,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`, repo))
		fourth := <-gate.started

		gate.release(third)
		gate.release(fourth)
		waitUntil(t, "all four worker receipts", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.receipts) == 4
		})
	})

	t.Run("verifier concurrency lowers and raises", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, NodeConfigName)

		writeConfigFile(t, cfgPath, `{"concurrency":4,"verifier_concurrency":2}`)

		ids := []domain.ID{"v-1", "v-2", "v-3", "v-4", "v-5"}
		gate := newPerRunGate(ids...)
		t.Cleanup(gate.releaseAll)
		verifier := &gatedVerifier{gate: gate}

		var pulls []kernel.PullLeaseResult
		for _, id := range ids {
			pulls = append(pulls, gatedVerifierPull(t, id))
		}
		client := &fakeKernelClient{pulls: pulls}
		ag := New(Config{
			NodeID: "node-bob", Concurrency: 4, VerifierConcurrency: 2,
			HeartbeatInterval: 5 * time.Millisecond, PollInterval: 2 * time.Millisecond,
			ConfigFile: cfgPath,
		}, client, nil, nil, nil, nil, verifier, fixedClock{baseTime}).(*agent)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx, ctx) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Run = %v", err)
			}
		})

		first := <-gate.started
		second := <-gate.started

		// Lower verifier_concurrency to 1 while 2 verifiers are active.
		writeConfigFile(t, cfgPath, `{"concurrency":4,"verifier_concurrency":1}`)
		waitUntil(t, "verifier_concurrency lowered to 1", func() bool {
			ag.mu.Lock()
			defer ag.mu.Unlock()
			return ag.verifierConfigured == 1
		})

		// Finish first verifier: second still runs (1 >= 1), so no 3rd verifier starts.
		gate.release(first)
		waitUntil(t, "first verifier receipt", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.receipts) == 1
		})
		hbBefore := func() int {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.heartbeats)
		}()
		waitUntil(t, "two heartbeats while second verifier still runs", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.heartbeats) >= hbBefore+2
		})
		if gate.activeCount() != 1 {
			t.Fatalf("active verifiers = %d while lowered to 1, want 1", gate.activeCount())
		}

		// Finish second verifier: third starts under limit 1.
		gate.release(second)
		third := <-gate.started

		// Raise verifier_concurrency to 3: fourth and fifth must start at once while third runs.
		writeConfigFile(t, cfgPath, `{"concurrency":4,"verifier_concurrency":3}`)
		fourth := <-gate.started
		fifth := <-gate.started

		gate.release(third)
		gate.release(fourth)
		gate.release(fifth)
		waitUntil(t, "all five verifier receipts", func() bool {
			client.mu.Lock()
			defer client.mu.Unlock()
			return len(client.receipts) == 5
		})
	})
}

func TestInvalidConfigKeepsRunningOne(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, NodeConfigName)

	initialJSON := `{"concurrency":2,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`
	writeConfigFile(t, cfgPath, initialJSON)

	aliceRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	bobRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{
			"cmd-alice": aliceRT,
			"cmd-bob":   bobRT,
		},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"cmd-alice": {Passed: true},
			"cmd-bob":   {Passed: true},
		},
	}
	client := &fakeKernelClient{}
	var stderr syncBuffer
	ag := New(Config{
		NodeID: "node-alice", Concurrency: 2, HeartbeatInterval: 5 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		Runtimes:   []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
		ConfigFile: cfgPath,
		Stderr:     &stderr,
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime}).(*agent)

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})

	waitUntil(t, "initial clean heartbeat", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.heartbeats) >= 1 && client.heartbeats[len(client.heartbeats)-1].ConfigError == ""
	})

	// 1. Write a broken file (unknown field): running config stays untouched, logged once, reported on heartbeat.
	writeConfigFile(t, cfgPath, `{"concurrency":3,"unknown_knob":true,"runtimes":[{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}]}`)
	waitUntil(t, "heartbeat reporting unknown field error", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.heartbeats) == 0 {
			return false
		}
		hb := client.heartbeats[len(client.heartbeats)-1]
		return strings.Contains(hb.ConfigError, "unknown_knob") && slices.Equal(hb.Runtimes, []string{"alice"})
	})
	// Wait for 3 more heartbeats and confirm stderr logged the error only once for this change.
	hbCount := func() int {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.heartbeats)
	}()
	waitUntil(t, "three more heartbeats on unchanged broken file", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.heartbeats) >= hbCount+3
	})
	if n := strings.Count(stderr.String(), "unknown_knob"); n != 1 {
		t.Fatalf("stderr logged unknown_knob %d times, want 1:\n%s", n, stderr.String())
	}
	ag.mu.Lock()
	if ag.concurrency != 2 {
		ag.mu.Unlock()
		t.Fatalf("concurrency changed on broken file to %d, want 2", ag.concurrency)
	}
	ag.mu.Unlock()

	// 2. Write a syntactically valid file adding bob, whose program is missing.
	writeConfigFile(t, cfgPath, `{"concurrency":3,"runtimes":[
		{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"},
		{"name":"bob","command":"cmd-missing","pool_id":"pool-bob"}
	]}`)
	waitUntil(t, "heartbeat reporting missing program", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.heartbeats) == 0 {
			return false
		}
		hb := client.heartbeats[len(client.heartbeats)-1]
		return strings.Contains(hb.ConfigError, "cmd-missing") &&
			slices.Equal(hb.Runtimes, []string{"alice"}) &&
			slices.Equal(hb.PoolIDs, []domain.ID{"pool-alice"})
	})
	hbCount = func() int {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.heartbeats)
	}()
	waitUntil(t, "two more heartbeats on unchanged missing program", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.heartbeats) >= hbCount+2
	})
	if n := strings.Count(stderr.String(), "cmd-missing"); n != 1 {
		t.Fatalf("stderr logged missing program %d times, want 1:\n%s", n, stderr.String())
	}
	ag.mu.Lock()
	if ag.concurrency != 3 {
		ag.mu.Unlock()
		t.Fatalf("concurrency of a valid file with a missing program = %d, want 3", ag.concurrency)
	}
	ag.mu.Unlock()

	// 3. Name bob's real program: the file applies atomically and clears ConfigError.
	writeConfigFile(t, cfgPath, `{"concurrency":3,"runtimes":[
		{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"},
		{"name":"bob","command":"cmd-bob","pool_id":"pool-bob","models":["b1"]}
	]}`)
	waitUntil(t, "repaired config applied and ConfigError cleared", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.heartbeats) == 0 {
			return false
		}
		hb := client.heartbeats[len(client.heartbeats)-1]
		return hb.ConfigError == "" &&
			slices.Equal(hb.Runtimes, []string{"alice", "bob"}) &&
			slices.Equal(hb.PoolIDs, []domain.ID{"pool-alice", "pool-bob"})
	})
	ag.mu.Lock()
	gotConc := ag.concurrency
	ag.mu.Unlock()
	if gotConc != 3 {
		t.Fatalf("concurrency after repair = %d, want 3", gotConc)
	}
	if !strings.Contains(stderr.String(), "config reload failed") {
		t.Fatalf("expected stderr to record prior reload failures: %s", stderr.String())
	}
	_ = fmt.Sprint(aliceRT.closed)
}

func TestRuntimeVendorDeclared(t *testing.T) {
	// 1. Default: omitting vendor leaves Vendor empty, so PoolVendor defaults to runtime name.
	cfgDefault, err := ParseNodeConfig([]byte(`{"concurrency":1,"runtimes":[
		{"name":"alice","command":"cmd-alice","pool_id":"pool-alice","models":["m1"]}
	]}`))
	if err != nil {
		t.Fatalf("ParseNodeConfig default: %v", err)
	}
	if cfgDefault.Runtimes[0].Vendor != "" {
		t.Fatalf("default vendor = %q, want empty", cfgDefault.Runtimes[0].Vendor)
	}
	if got := domain.PoolVendor(domain.PoolSnapshot{Runtime: cfgDefault.Runtimes[0].Name, Vendor: cfgDefault.Runtimes[0].Vendor}); got != "alice" {
		t.Fatalf("effective default vendor = %q, want alice", got)
	}

	// 2. Declared value: parsed, trimmed, and reported on probe.
	cfgDeclared, err := ParseNodeConfig([]byte(`{"concurrency":1,"runtimes":[
		{"name":"alice","vendor":" example ","command":"cmd-alice","pool_id":"pool-alice","models":["m1"]},
		{"name":"bob","command":"cmd-bob","pool_id":"pool-bob","models":["b1"]}
	]}`))
	if err != nil {
		t.Fatalf("ParseNodeConfig declared: %v", err)
	}
	if cfgDeclared.Runtimes[0].Vendor != "example" || cfgDeclared.Runtimes[1].Vendor != "" {
		t.Fatalf("declared vendors = (%q, %q), want (example, \"\")", cfgDeclared.Runtimes[0].Vendor, cfgDeclared.Runtimes[1].Vendor)
	}

	// 3. Live change: updating vendor in node.json triggers a fresh probe with the new vendor.
	cfgPath := filepath.Join(t.TempDir(), NodeConfigName)
	initialJSON := `{"concurrency":1,"runtimes":[
		{"name":"alice","vendor":"example","command":"cmd-alice","pool_id":"pool-alice","models":["m1"]},
		{"name":"bob","command":"cmd-bob","pool_id":"pool-bob","models":["b1"]}
	]}`
	writeConfigFile(t, cfgPath, initialJSON)

	aliceRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true, RemainingPercent: ptr(80.0)}}
	bobRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true, RemainingPercent: ptr(90.0)}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{"cmd-alice": aliceRT, "cmd-bob": bobRT},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"cmd-alice": {Passed: true},
			"cmd-bob":   {Passed: true},
		},
	}
	client := &fakeKernelClient{}
	var stderr syncBuffer
	ag := New(Config{
		NodeID:            "node-alice",
		Concurrency:       1,
		HeartbeatInterval: 5 * time.Millisecond,
		PollInterval:      5 * time.Millisecond,
		Runtimes:          cfgDeclared.Runtimes,
		ConfigFile:        cfgPath,
		Stderr:            &stderr,
	}, client, host, &fakeKeystore{}, nil, nil, nil, fixedClock{time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})

	waitUntil(t, "initial probes with declared and default vendor", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		var gotAlice, gotBob bool
		for _, p := range client.probes {
			if p.PoolID == "pool-alice" && p.Vendor == "example" {
				gotAlice = true
			}
			if p.PoolID == "pool-bob" && p.Vendor == "" {
				gotBob = true
			}
		}
		return gotAlice && gotBob
	})

	// Change alice's vendor live from "example" to "other", and give bob a vendor.
	writeConfigFile(t, cfgPath, `{"concurrency":1,"runtimes":[
		{"name":"alice","vendor":"other","command":"cmd-alice","pool_id":"pool-alice","models":["m1"]},
		{"name":"bob","vendor":"example","command":"cmd-bob","pool_id":"pool-bob","models":["b1"]}
	]}`)

	waitUntil(t, "reprobe after live vendor change", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		var gotAlice, gotBob bool
		for _, p := range client.probes {
			if p.PoolID == "pool-alice" && p.Vendor == "other" {
				gotAlice = true
			}
			if p.PoolID == "pool-bob" && p.Vendor == "example" {
				gotBob = true
			}
		}
		return gotAlice && gotBob
	})

	// Clear alice's vendor back to default (omitted) live.
	writeConfigFile(t, cfgPath, `{"concurrency":1,"runtimes":[
		{"name":"alice","command":"cmd-alice","pool_id":"pool-alice","models":["m1"]},
		{"name":"bob","vendor":"example","command":"cmd-bob","pool_id":"pool-bob","models":["b1"]}
	]}`)

	waitUntil(t, "reprobe after clearing vendor to default", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		for i := len(client.probes) - 1; i >= 0; i-- {
			if client.probes[i].PoolID == "pool-alice" {
				return client.probes[i].Vendor == ""
			}
		}
		return false
	})
}

func TestConfigReloadLogsAppliedChange(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), NodeConfigName)
	const alice = `{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}`
	writeConfigFile(t, cfgPath, `{"concurrency":2,"runtimes":[`+alice+`]}`)
	var stderr syncBuffer
	ag := New(Config{
		NodeID: "node-alice", Concurrency: 2, Runtimes: []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
		ConfigFile: cfgPath, Stderr: &stderr,
	}, &fakeKernelClient{}, &fakeHost{}, &fakeKeystore{}, nil, nil, nil, fixedClock{baseTime}).(*agent)
	ag.runtimes = map[string]plugin.Runtime{"alice": &fakeRuntime{}}
	ag.specs = map[string]RuntimeSpec{"alice": ag.cfg.Runtimes[0]}
	ag.lastConfigBytes, ag.lastConfigExists = mustRead(t, cfgPath), true

	writeConfigFile(t, cfgPath, `{"concurrency":3,"verifier_concurrency":2,"runtimes":[`+alice+`]}`)
	ag.maybeReloadConfig(t.Context())
	ag.reloads.Wait()
	want := "teuet node run: config applied: concurrency 3, verifier limit 2, runtimes alice\n"
	if stderr.String() != want {
		t.Fatalf("stderr after applied change = %q, want %q", stderr.String(), want)
	}
	ag.maybeReloadConfig(t.Context())
	ag.reloads.Wait()
	if stderr.String() != want {
		t.Fatalf("unchanged file wrote: %q", stderr.String())
	}
	writeConfigFile(t, cfgPath, `{"concurrency":4,"unknown_knob":true}`)
	ag.maybeReloadConfig(t.Context())
	ag.reloads.Wait()
	if got := strings.Count(stderr.String(), "config applied"); got != 1 || !strings.Contains(stderr.String(), "config reload failed") {
		t.Fatalf("refused change stderr = %q", stderr.String())
	}
}

// TestReloadKeepsTheRestWhenARuntimeHasNoQuota applies a file whose new runtime has no quota, as
// a start would, and still refuses a wrong file as a whole (SPEC §9.3).
func TestReloadKeepsTheRestWhenARuntimeHasNoQuota(t *testing.T) {
	const (
		alice = `{"name":"alice","command":"cmd-alice","pool_id":"pool-alice"}`
		bob   = `{"name":"bob","command":"cmd-bob","pool_id":"pool-bob"}`
		carol = `{"name":"carol","command":"cmd-carol","pool_id":"pool-carol"}`
	)
	path := filepath.Join(t.TempDir(), NodeConfigName)
	file := func(concurrency int, runtimes ...string) string {
		return fmt.Sprintf(`{"concurrency":%d,"runtimes":[%s]}`, concurrency, strings.Join(runtimes, ","))
	}
	writeConfigFile(t, path, file(4, alice))
	noQuota := &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "usage limit"}
	aliceRT := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{
			"cmd-alice": aliceRT,
			"cmd-bob":   {probeResp: plugin.ProbeResponse{Error: noQuota}},
			"cmd-carol": {probeResp: plugin.ProbeResponse{OK: true}},
		},
		qualifyRes: map[string]plugin.ProbeSuiteResult{
			"cmd-alice": {Passed: true},
			"cmd-bob":   {FailureReason: "usage limit", RuntimeError: noQuota},
			"cmd-carol": {Passed: true},
		},
	}
	client := &fakeKernelClient{}
	clock := &mutableClock{at: baseTime}
	var stderr syncBuffer
	a := New(Config{
		NodeID: "node-alice", Concurrency: 4, ConfigFile: path, Stderr: &stderr,
		Runtimes: []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
	}, client, host, &fakeKeystore{}, nil, nil, nil, clock).(*agent)
	if err := a.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	// beat sends two heartbeats, so that a repeated message or probe shows.
	beat := func(step string, concurrency int, refused string, qualifications int, runtimes ...string) {
		t.Helper()
		for range 2 {
			if err := a.sendHeartbeat(t.Context()); err != nil {
				t.Fatal(err)
			}
			a.reloads.Wait()
		}
		hb := client.heartbeats[len(client.heartbeats)-1]
		if a.concurrency != concurrency || !slices.Equal(hb.Runtimes, runtimes) || len(host.qualifyReqs) != qualifications {
			t.Fatalf("%s: concurrency %d, runtimes %v, %d qualifications; want %d, %v, %d",
				step, a.concurrency, hb.Runtimes, len(host.qualifyReqs), concurrency, runtimes, qualifications)
		}
		if (hb.ConfigError != "") != (refused != "") || !strings.Contains(hb.ConfigError, refused) {
			t.Fatalf("%s: reported %q, want %q", step, hb.ConfigError, refused)
		}
	}

	writeConfigFile(t, path, file(1, alice, bob, carol))
	beat("bob has no quota", 1, "", 3, "alice", "carol")
	if n := strings.Count(stderr.String(), "runtime bob waits: "); n != 1 || !strings.Contains(stderr.String(), "usage limit") {
		t.Fatalf("message names bob %d times, want once with the reason:\n%s", n, stderr.String())
	}
	if !slices.ContainsFunc(client.probes, func(p kernel.ReportProbeRequest) bool {
		return p.PoolID == "pool-bob" && !p.OK && p.ErrorClass == string(plugin.ErrorQuota)
	}) {
		t.Fatalf("no quota failure reported for pool-bob: %+v", client.probes)
	}

	probes := len(client.probes)
	writeConfigFile(t, path, file(5, alice, strings.Replace(bob, "pool-bob", "pool-new", 1),
		`{"name":"dave","command":"cmd-missing"}`))
	beat("a missing program", 5, "cmd-missing", 3, "alice", "carol")
	writeConfigFile(t, path, strings.Replace(file(6, alice), "{", `{"unknown_knob":true,`, 1))
	beat("an unknown field", 5, "unknown_knob", 3, "alice", "carol")
	if len(client.probes) != probes {
		t.Fatalf("a refused file reported pools: %+v", client.probes[probes:])
	}

	// Neither the running nor the waiting runtimes are probed for a change that is not theirs.
	writeConfigFile(t, path, file(2, alice, bob, carol))
	beat("only the concurrency", 2, "", 3, "alice", "carol")
	if aliceRT.closed {
		t.Fatal("the adapter of alice was replaced")
	}

	clock.Advance(defaultRequalifyBackoff)
	if err := a.requalifyFailed(t.Context()); err != nil {
		t.Fatal(err)
	}
	beat("bob joins", 2, "", 4, "alice", "bob", "carol")

	// A running runtime whose changed entry fails its probe stops working; removed, it is forgotten.
	host.qualifyErr = map[string]error{"cmd-dave": plugin.ErrProbeFailed}
	host.runtimes["cmd-dave"] = &fakeRuntime{}
	writeConfigFile(t, path, file(2, alice, strings.Replace(bob, "cmd-bob", "cmd-dave", 1), carol))
	beat("bob changes", 2, "", 5, "alice", "carol")
	writeConfigFile(t, path, file(2, alice, carol))
	beat("bob is removed", 2, "", 5, "alice", "carol")
	clock.Advance(defaultRequalifyBackoff)
	if due := a.dueRequalifications(); len(due) != 0 {
		t.Fatalf("a removed runtime is retried: %v", due)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
