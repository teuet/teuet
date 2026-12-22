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
)

type funcClock func() time.Time

func (f funcClock) Now() time.Time { return domain.UTC(f()) }

type probeRecordClient struct {
	*fakeKernelClient
	mu      sync.Mutex
	clock   domain.Clock
	times   []time.Time
	onProbe func(req kernel.ReportProbeRequest) domain.PoolSnapshot
}

func (c *probeRecordClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	c.mu.Lock()
	c.times = append(c.times, c.clock.Now())
	fn := c.onProbe
	c.mu.Unlock()
	if fn != nil {
		return fn(req), nil
	}
	return c.fakeKernelClient.ReportProbe(ctx, req)
}

func (c *probeRecordClient) probeTimes() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Time, len(c.times))
	copy(out, c.times)
	return out
}

type scriptedProbeRuntime struct {
	fakeRuntime
	mu    sync.Mutex
	resps []plugin.ProbeResponse
	idx   int
}

func (r *scriptedProbeRuntime) Probe(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.resps) == 0 {
		return r.probeResp, nil
	}
	i := r.idx
	if i >= len(r.resps) {
		i = len(r.resps) - 1
	} else {
		r.idx++
	}
	return r.resps[i], nil
}

type singleRuntimeHost struct {
	*fakeHost
	rt plugin.Runtime
}

func (h singleRuntimeHost) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return h.rt, nil
}

func TestProbeRunsAtTheResetTime(t *testing.T) {
	t.Run("learned from failed run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := funcClock(time.Now)
			start := clock.Now()
			resetAt := start.Add(3 * time.Minute)

			rt := &scriptedProbeRuntime{
				fakeRuntime: fakeRuntime{
					startHandler: func(_ context.Context, _ plugin.StartRequest, onEvent func(plugin.Event) error) error {
						return onEvent(plugin.Event{
							Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "quota exhausted", RetryAt: &resetAt},
						})
					},
				},
				resps: []plugin.ProbeResponse{
					{OK: false, Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "still out", RetryAt: &resetAt}, RemainingPercent: new(0.0), ResetsAt: &resetAt},
					{OK: true, RemainingPercent: new(100.0)},
				},
			}
			host := singleRuntimeHost{rt: rt}
			runID := uniqueRunID(t)
			dossierID := domain.ID("dos-alice")
			baseClient := &fakeKernelClient{
				pulls: []kernel.PullLeaseResult{{
					Leased: true,
					Run: &domain.Run{
						ID:         runID,
						DossierID:  &dossierID,
						Role:       domain.RunWorker,
						Runtime:    "codex",
						PoolID:     "pool-alice",
						LeaseEpoch: 1,
						IntentRev:  1,
					},
					RepoIDs: []domain.ID{"repo-1"},
					Brief:   "goal",
				}},
			}
			client := &probeRecordClient{
				fakeKernelClient: baseClient,
				clock:            clock,
				onProbe: func(req kernel.ReportProbeRequest) domain.PoolSnapshot {
					if !req.OK {
						return domain.PoolSnapshot{
							ID:          req.PoolID,
							Circuit:     domain.CircuitOpen,
							RetryAt:     req.RetryAt,
							QuotaWindow: req.QuotaWindow,
						}
					}
					return domain.PoolSnapshot{ID: req.PoolID, Circuit: domain.CircuitClosed}
				},
			}
			spec := RuntimeSpec{Name: "codex", PoolID: "pool-alice", Command: "codex", Models: []string{"codex-mid"}}
			ag := New(Config{
				NodeID:        "node-alice",
				ProbeInterval: 10 * time.Minute,
				RepoRoots:     map[domain.ID]string{"repo-1": t.TempDir()},
				Runtimes:      []RuntimeSpec{spec},
			}, client, host, nil, &fakeWorktrees{result: Worktree{Path: t.TempDir()}}, nil, nil, clock).(*agent)
			ag.runtimes[spec.Name] = rt

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				ag.probeLoop(ctx, spec)
			}()
			synctest.Wait()

			// 1 minute in, a run fails for quota with RetryAt at start+3m.
			time.Sleep(time.Minute)
			synctest.Wait()
			if len(client.probeTimes()) != 0 {
				t.Fatalf("probed before reset: %v", client.probeTimes())
			}
			worked, err := ag.RunOnce(ctx)
			if err != nil || !worked {
				t.Fatalf("RunOnce: worked=%v err=%v", worked, err)
			}
			baseClient.mu.Lock()
			receipts := append([]kernel.RunReceipt(nil), baseClient.receipts...)
			baseClient.mu.Unlock()
			if len(receipts) != 1 || receipts[0].ErrorClass != string(plugin.ErrorQuota) {
				t.Fatalf("receipts = %+v, want 1 receipt with error class %q", receipts, plugin.ErrorQuota)
			}
			synctest.Wait()

			// Still no probe 1s before the reset time.
			time.Sleep(2*time.Minute - time.Second)
			synctest.Wait()
			if len(client.probeTimes()) != 0 {
				t.Fatalf("probed before reset time: %v", client.probeTimes())
			}

			// Exactly at the reset time, the pool probes once instead of waiting until +10m.
			time.Sleep(time.Second)
			synctest.Wait()
			times := client.probeTimes()
			if len(times) != 1 || !times[0].Equal(resetAt) {
				t.Fatalf("probe times = %v, want [%v]", times, resetAt)
			}

			// That probe still reported no quota at the same resetAt: normal 10m schedule applies.
			time.Sleep(10*time.Minute - time.Second)
			synctest.Wait()
			if len(client.probeTimes()) != 1 {
				t.Fatalf("unexpected extra probe before normal interval: %v", client.probeTimes())
			}
			time.Sleep(time.Second)
			synctest.Wait()
			times = client.probeTimes()
			if len(times) != 2 || !times[1].Equal(resetAt.Add(10*time.Minute)) {
				t.Fatalf("probe times = %v, want second probe at %v", times, resetAt.Add(10*time.Minute))
			}

			cancel()
			<-done
		})
	})

	t.Run("learned from probe", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := funcClock(time.Now)
			start := clock.Now()
			firstProbeAt := start.Add(10 * time.Minute)
			resetAt := firstProbeAt.Add(2 * time.Minute)

			rt := &scriptedProbeRuntime{
				resps: []plugin.ProbeResponse{
					{OK: true, RemainingPercent: new(0.0), ResetsAt: &resetAt},
					{OK: true, RemainingPercent: new(0.0), ResetsAt: &resetAt},
					{OK: true, RemainingPercent: new(100.0)},
				},
			}
			host := singleRuntimeHost{rt: rt}
			client := &probeRecordClient{
				fakeKernelClient: &fakeKernelClient{},
				clock:            clock,
				onProbe: func(req kernel.ReportProbeRequest) domain.PoolSnapshot {
					if req.RemainingPercent != nil && *req.RemainingPercent == 0 {
						return domain.PoolSnapshot{
							ID:          req.PoolID,
							Circuit:     domain.CircuitOpen,
							RetryAt:     req.ResetsAt,
							QuotaWindow: req.QuotaWindow,
						}
					}
					return domain.PoolSnapshot{ID: req.PoolID, Circuit: domain.CircuitClosed}
				},
			}
			spec := RuntimeSpec{Name: "codex", PoolID: "pool-bob", Command: "codex", Models: []string{"codex-mid"}}
			ag := New(Config{
				NodeID:        "node-bob",
				ProbeInterval: 10 * time.Minute,
				Runtimes:      []RuntimeSpec{spec},
			}, client, host, nil, nil, nil, nil, clock).(*agent)
			ag.runtimes[spec.Name] = rt

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				ag.probeLoop(ctx, spec)
			}()
			synctest.Wait()

			// First normal periodic probe at +10m learns resetAt = +12m.
			time.Sleep(10 * time.Minute)
			synctest.Wait()
			times := client.probeTimes()
			if len(times) != 1 || !times[0].Equal(firstProbeAt) {
				t.Fatalf("first probe times = %v, want [%v]", times, firstProbeAt)
			}

			// Probe #2 fires at +12m (resetAt) instead of waiting until +20m.
			time.Sleep(2*time.Minute - time.Second)
			synctest.Wait()
			if len(client.probeTimes()) != 1 {
				t.Fatalf("probed before reset time: %v", client.probeTimes())
			}
			time.Sleep(time.Second)
			synctest.Wait()
			times = client.probeTimes()
			if len(times) != 2 || !times[1].Equal(resetAt) {
				t.Fatalf("probe times = %v, want second probe at %v", times, resetAt)
			}

			// Probe #2 still reported no quota: normal 10m schedule resumes (+22m).
			time.Sleep(10*time.Minute - time.Second)
			synctest.Wait()
			if len(client.probeTimes()) != 2 {
				t.Fatalf("unexpected extra probe before normal interval: %v", client.probeTimes())
			}
			time.Sleep(time.Second)
			synctest.Wait()
			times = client.probeTimes()
			if len(times) != 3 || !times[2].Equal(resetAt.Add(10*time.Minute)) {
				t.Fatalf("probe times = %v, want third probe at %v", times, resetAt.Add(10*time.Minute))
			}

			cancel()
			<-done
		})
	})

	t.Run("runtime added later wakes at reset time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			clock := funcClock(time.Now)
			start := clock.Now()
			resetAt := start.Add(4 * time.Minute)

			rt := &scriptedProbeRuntime{
				resps: []plugin.ProbeResponse{
					{OK: true, RemainingPercent: new(100.0)},
				},
			}
			host := singleRuntimeHost{rt: rt}
			client := &probeRecordClient{
				fakeKernelClient: &fakeKernelClient{},
				clock:            clock,
				onProbe: func(req kernel.ReportProbeRequest) domain.PoolSnapshot {
					return domain.PoolSnapshot{ID: req.PoolID, Circuit: domain.CircuitClosed}
				},
			}
			ag := New(Config{
				NodeID:        "node-alice",
				ProbeInterval: 10 * time.Minute,
			}, client, host, nil, nil, nil, nil, clock).(*agent)

			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				ag.runProbeLoops(ctx)
			}()
			synctest.Wait()

			// 1 minute in, a new runtime is added via config reload and learns a quota reset at +4m.
			time.Sleep(time.Minute)
			synctest.Wait()
			spec := RuntimeSpec{Name: "bob", PoolID: "pool-bob", Command: "bob", Models: []string{"bob-mid"}}
			ag.mu.Lock()
			ag.specs[spec.Name] = spec
			ag.runtimes[spec.Name] = rt
			ag.mu.Unlock()
			ag.notifyProbeLoops()
			synctest.Wait()

			ag.noteQuotaReset(spec.PoolID, resetAt)
			synctest.Wait()

			time.Sleep(3*time.Minute - time.Second)
			synctest.Wait()
			if len(client.probeTimes()) != 0 {
				t.Fatalf("probed before reset time: %v", client.probeTimes())
			}

			time.Sleep(time.Second)
			synctest.Wait()
			times := client.probeTimes()
			if len(times) != 1 || !times[0].Equal(resetAt) {
				t.Fatalf("probe times = %v, want [%v]", times, resetAt)
			}

			// Removing the runtime stops its probe loop.
			ag.mu.Lock()
			delete(ag.specs, spec.Name)
			delete(ag.runtimes, spec.Name)
			ag.mu.Unlock()
			ag.notifyProbeLoops()
			synctest.Wait()

			time.Sleep(15 * time.Minute)
			synctest.Wait()
			if len(client.probeTimes()) != 1 {
				t.Fatalf("removed runtime kept probing: %v", client.probeTimes())
			}

			cancel()
			<-done
		})
	})
}
