package nodeagent

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/testutil/testcmd"
)

type probeTestClient struct {
	*fakeKernelClient
	onProbe func(context.Context, kernel.ReportProbeRequest) (domain.PoolSnapshot, error)
}

func (c *probeTestClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	if c.onProbe != nil {
		return c.onProbe(ctx, req)
	}
	return c.fakeKernelClient.ReportProbe(ctx, req)
}

type probeTestRuntime struct {
	*fakeRuntime
	onProbe func(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error)
	onLogin func(context.Context, plugin.LoginRequest) (plugin.LoginResponse, error)
}

func (r *probeTestRuntime) Probe(ctx context.Context, req plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	if r.onProbe != nil {
		return r.onProbe(ctx, req)
	}
	return r.fakeRuntime.Probe(ctx, req)
}

func (r *probeTestRuntime) Login(ctx context.Context, req plugin.LoginRequest) (plugin.LoginResponse, error) {
	if r.onLogin != nil {
		return r.onLogin(ctx, req)
	}
	return r.fakeRuntime.Login(ctx, req)
}

type probeTestHost struct {
	mu      sync.Mutex
	start   func(ctx context.Context, command string, seq int) (plugin.Runtime, error)
	starts  map[string]int
	spawned []*fakeRuntime
}

func (h *probeTestHost) StartRuntime(ctx context.Context, command string, _ ...string) (plugin.Runtime, error) {
	h.mu.Lock()
	if h.starts == nil {
		h.starts = map[string]int{}
	}
	seq := h.starts[command]
	h.starts[command] = seq + 1
	h.mu.Unlock()

	rt, err := h.start(ctx, command, seq)
	if err != nil {
		return nil, err
	}
	if seq > 0 {
		h.mu.Lock()
		switch v := rt.(type) {
		case *fakeRuntime:
			h.spawned = append(h.spawned, v)
		case *probeTestRuntime:
			h.spawned = append(h.spawned, v.fakeRuntime)
		}
		h.mu.Unlock()
	}
	return rt, nil
}

func (h *probeTestHost) QualifyRuntime(_ context.Context, _ plugin.Runtime, _ plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	return plugin.ProbeSuiteResult{Passed: true}, nil
}

func (h *probeTestHost) assertAllSpawnedClosed(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.spawned) == 0 {
		t.Fatal("expected at least one short-lived probe adapter process")
	}
	for i, rt := range h.spawned {
		rt.mu.Lock()
		closed := rt.closed
		rt.mu.Unlock()
		if !closed {
			t.Fatalf("short-lived probe adapter %d was not closed", i)
		}
	}
}

func TestProbeRunsWhileRuntimeIsBusy(t *testing.T) {
	runStarted := make(chan struct{})
	var startOnce sync.Once
	qualified := &fakeRuntime{
		probeResp: plugin.ProbeResponse{OK: true, RemainingPercent: new(80.0)},
		startHandler: func(ctx context.Context, _ plugin.StartRequest, _ func(plugin.Event) error) error {
			startOnce.Do(func() { close(runStarted) })
			<-ctx.Done()
			return ctx.Err()
		},
	}

	host := &probeTestHost{
		start: func(_ context.Context, _ string, seq int) (plugin.Runtime, error) {
			if seq == 0 {
				return qualified, nil
			}
			return &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true, RemainingPercent: new(75.0)}}, nil
		},
	}

	periodicProbes := make(chan kernel.ReportProbeRequest, 4)
	baseClient := &fakeKernelClient{
		pulls: []kernel.PullLeaseResult{{
			Leased: true,
			Run: &domain.Run{
				ID:         uniqueRunID(t),
				DossierID:  ptr(domain.ID("d-alice")),
				Role:       domain.RunWorker,
				Runtime:    "alice",
				PoolID:     "pool-alice",
				LeaseEpoch: 1,
			},
			RepoIDs: []domain.ID{"repo"}, Brief: "long-running work",
		}},
	}
	var qualifiedDone sync.Mutex
	inRun := false
	client := &probeTestClient{
		fakeKernelClient: baseClient,
		onProbe: func(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
			snap, err := baseClient.ReportProbe(ctx, req)
			qualifiedDone.Lock()
			notify := inRun
			qualifiedDone.Unlock()
			if notify {
				select {
				case periodicProbes <- req:
				default:
				}
			}
			return snap, err
		},
	}

	ag := New(Config{
		NodeID:            "node-alice",
		HeartbeatInterval: time.Hour,
		ProbeInterval:     5 * time.Millisecond,
		PollInterval:      5 * time.Millisecond,
		Runtimes:          []RuntimeSpec{{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}},
	}, client, host, nil, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	qualifiedDone.Lock()
	inRun = true
	qualifiedDone.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()

	select {
	case <-runStarted:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for alice run to start")
	}

	var got kernel.ReportProbeRequest
	select {
	case got = <-periodicProbes:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for periodic probe while runtime is busy")
	}
	if got.PoolID != "pool-alice" || !got.OK || got.RemainingPercent == nil || *got.RemainingPercent != 75.0 {
		t.Fatalf("periodic probe = %+v, want OK with 75%% remaining for pool-alice", got)
	}

	baseClient.mu.Lock()
	receipts := len(baseClient.receipts)
	baseClient.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("receipts = %d while run should still be in flight, want 0", receipts)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	host.assertAllSpawnedClosed(t)
}

func TestSlowProbeDoesNotDelayOtherPools(t *testing.T) {
	prevTimeout := probeTimeout
	probeTimeout = 30 * time.Millisecond
	defer func() { probeTimeout = prevTimeout }()

	aliceHanging := make(chan struct{})
	bobReported := make(chan struct{})
	var bobOnce sync.Once
	aliceReports := make(chan kernel.ReportProbeRequest, 8)

	host := &probeTestHost{
		start: func(_ context.Context, command string, seq int) (plugin.Runtime, error) {
			if command == "cmd-alice" && seq == 1 {
				return &probeTestRuntime{
					fakeRuntime: &fakeRuntime{},
					onProbe: func(ctx context.Context, _ plugin.ProbeRequest) (plugin.ProbeResponse, error) {
						close(aliceHanging)
						select {
						case <-bobReported:
						case <-t.Context().Done():
							return plugin.ProbeResponse{}, ctx.Err()
						}
						<-ctx.Done()
						return plugin.ProbeResponse{}, ctx.Err()
					},
				}, nil
			}
			return &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true, RemainingPercent: new(90.0)}}, nil
		},
	}

	var inRunMu sync.Mutex
	inRun := false
	baseClient := &fakeKernelClient{}
	client := &probeTestClient{
		fakeKernelClient: baseClient,
		onProbe: func(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
			snap, err := baseClient.ReportProbe(ctx, req)
			inRunMu.Lock()
			notify := inRun
			inRunMu.Unlock()
			if !notify {
				return snap, err
			}
			switch req.PoolID {
			case "pool-bob":
				if req.OK {
					bobOnce.Do(func() { close(bobReported) })
				}
			case "pool-alice":
				select {
				case aliceReports <- req:
				default:
				}
			}
			return snap, err
		},
	}

	ag := New(Config{
		NodeID:            "node-multi",
		HeartbeatInterval: time.Hour,
		ProbeInterval:     5 * time.Millisecond,
		PollInterval:      time.Hour,
		Runtimes: []RuntimeSpec{
			{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"},
			{Name: "bob", Command: "cmd-bob", PoolID: "pool-bob"},
		},
	}, client, host, nil, nil, nil, fixedClock{baseTime})

	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatal(err)
	}
	inRunMu.Lock()
	inRun = true
	inRunMu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx, ctx) }()

	select {
	case <-aliceHanging:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for alice periodic probe to start hanging")
	}

	select {
	case <-bobReported:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for bob periodic probe while alice is hanging")
	}

	var firstAlice kernel.ReportProbeRequest
	select {
	case firstAlice = <-aliceReports:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for alice failure report")
	}
	if firstAlice.OK || firstAlice.ErrorClass != string(plugin.ErrorEnvironment) {
		t.Fatalf("first alice periodic probe = %+v, want OK=false ErrorClass=%q", firstAlice, plugin.ErrorEnvironment)
	}

	var secondAlice kernel.ReportProbeRequest
	select {
	case secondAlice = <-aliceReports:
	case <-time.After(testcmd.WaitTimeout):
		t.Fatal("timed out waiting for alice recovery probe")
	}
	if !secondAlice.OK {
		t.Fatalf("second alice periodic probe = %+v, want OK=true", secondAlice)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	host.assertAllSpawnedClosed(t)
}

func TestPeriodicProbeDeadlines(t *testing.T) {
	t.Run("login_timeout_reports_environment_failure", func(t *testing.T) {
		prevTimeout := probeTimeout
		probeTimeout = 20 * time.Millisecond
		defer func() { probeTimeout = prevTimeout }()

		host := &probeTestHost{
			start: func(_ context.Context, _ string, seq int) (plugin.Runtime, error) {
				if seq == 0 {
					return &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}, nil
				}
				return &probeTestRuntime{
					fakeRuntime: &fakeRuntime{
						hs:        plugin.Handshake{Capabilities: []string{plugin.CapabilityLogin}},
						probeResp: plugin.ProbeResponse{OK: false, Error: &plugin.RuntimeError{Class: plugin.ErrorAuth}},
					},
					onLogin: func(ctx context.Context, _ plugin.LoginRequest) (plugin.LoginResponse, error) {
						<-ctx.Done()
						return plugin.LoginResponse{}, ctx.Err()
					},
				}, nil
			},
		}
		client := &fakeKernelClient{}
		spec := RuntimeSpec{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}
		ag := New(Config{
			NodeID:   "node-alice",
			Runtimes: []RuntimeSpec{spec},
		}, client, host, nil, nil, nil, fixedClock{baseTime}).(*agent)

		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := ag.probePool(t.Context(), spec); err != nil {
			t.Fatalf("probePool = %v", err)
		}
		client.mu.Lock()
		got := client.probes[len(client.probes)-1]
		client.mu.Unlock()
		if got.OK || got.ErrorClass != string(plugin.ErrorEnvironment) {
			t.Fatalf("probe report after login timeout = %+v, want OK=false ErrorClass=%q", got, plugin.ErrorEnvironment)
		}
		host.assertAllSpawnedClosed(t)
	})

	t.Run("hanging_report_does_not_stop_loop", func(t *testing.T) {
		prevReportTimeout := probeReportTimeout
		probeReportTimeout = 20 * time.Millisecond
		defer func() { probeReportTimeout = prevReportTimeout }()

		host := &probeTestHost{
			start: func(_ context.Context, _ string, _ int) (plugin.Runtime, error) {
				return &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}, nil
			},
		}
		baseClient := &fakeKernelClient{}
		var mu sync.Mutex
		inRun := false
		hungOnce := false
		recovered := make(chan struct{})
		var recOnce sync.Once
		client := &probeTestClient{
			fakeKernelClient: baseClient,
			onProbe: func(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
				mu.Lock()
				running := inRun
				hang := running && !hungOnce
				if hang {
					hungOnce = true
				}
				mu.Unlock()
				if hang {
					<-ctx.Done()
					return domain.PoolSnapshot{}, ctx.Err()
				}
				snap, err := baseClient.ReportProbe(ctx, req)
				if running {
					recOnce.Do(func() { close(recovered) })
				}
				return snap, err
			},
		}

		ag := New(Config{
			NodeID:            "node-bob",
			HeartbeatInterval: time.Hour,
			ProbeInterval:     5 * time.Millisecond,
			PollInterval:      time.Hour,
			Runtimes:          []RuntimeSpec{{Name: "bob", Command: "cmd-bob", PoolID: "pool-bob"}},
		}, client, host, nil, nil, nil, fixedClock{baseTime})

		if err := ag.Qualify(t.Context()); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		inRun = true
		mu.Unlock()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx, ctx) }()

		select {
		case <-recovered:
		case <-time.After(testcmd.WaitTimeout):
			t.Fatal("timed out waiting for probe loop to continue after hanging report")
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run = %v", err)
		}
		host.assertAllSpawnedClosed(t)
	})
}

// TestQualificationAndProbeTakeTurns: whichever asks about a pool first also reports first, in
// either order, so an older reading never reaches L0 last.
func TestQualificationAndProbeTakeTurns(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second func(*agent, context.Context, RuntimeSpec) error
	}{
		{"qualification first", (*agent).qualifyOne, (*agent).probePool},
		{"probe first", (*agent).probePool, (*agent).qualifyOne},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := &probeTestHost{start: func(context.Context, string, int) (plugin.Runtime, error) {
					return &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}, nil
				}}
				hold := false
				reporting, release := make(chan struct{}), make(chan struct{})
				client := &probeTestClient{fakeKernelClient: &fakeKernelClient{}}
				client.onProbe = func(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
					if hold {
						hold = false
						close(reporting)
						<-release
					}
					return client.fakeKernelClient.ReportProbe(ctx, req)
				}
				spec := RuntimeSpec{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}
				ag := New(Config{NodeID: "node-alice", Runtimes: []RuntimeSpec{spec}}, client, host, nil, nil, nil, fixedClock{baseTime}).(*agent)
				if err := ag.qualifyOne(t.Context(), spec); err != nil {
					t.Fatal(err)
				}

				hold = true
				done := make(chan error, 2)
				go func() { done <- tc.first(ag, t.Context(), spec) }()
				<-reporting
				go func() { done <- tc.second(ag, t.Context(), spec) }()
				synctest.Wait()
				host.mu.Lock()
				starts := host.starts["cmd-alice"]
				host.mu.Unlock()
				if starts != 2 {
					t.Errorf("adapter starts while the first report is open = %d, want 2", starts)
				}
				close(release)
				for range 2 {
					if err := <-done; err != nil {
						t.Error(err)
					}
				}
			})
		})
	}
}
