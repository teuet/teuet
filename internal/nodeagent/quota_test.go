package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

type quotaProbeClient struct {
	*fakeKernelClient
	service kernel.Service
	node    domain.Principal
}

func (c quotaProbeClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	return c.service.ReportProbe(ctx, c.node, req)
}

func TestReserveIsSubtractedFromProbe(t *testing.T) {
	var spec RuntimeSpec
	if err := json.Unmarshal([]byte(`{"name":"fake","command":"fake","pool_id":"pool-alice","models":["fake-mid","fake-high"],"reserve":10}`), &spec); err != nil {
		t.Fatal(err)
	}
	saved, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var restored RuntimeSpec
	if err := json.Unmarshal(saved, &restored); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored.Reserve, new(10.0)) {
		t.Fatalf("runtime reserve lost on save: %s", saved)
	}
	for _, raw := range []string{`{"reserve":-0.1}`, `{"reserve":100.1}`} {
		if err := json.Unmarshal([]byte(raw), &RuntimeSpec{}); err == nil {
			t.Errorf("accepted out-of-range declaration %s", raw)
		}
	}

	for _, tc := range []struct {
		name                  string
		percent, actual, left *float64
		units, capacity, want *int
		unavailable           string
	}{
		{name: "above", percent: new(25.0), actual: new(25.0), left: new(15.0), units: new(50), capacity: new(200), want: new(30)},
		{name: "at", percent: new(10.0), actual: new(10.0), left: new(0.0), units: new(20), capacity: new(200), want: new(0)},
		{name: "below", percent: new(8.0), actual: new(8.0), left: new(0.0), units: new(16), capacity: new(200), want: new(0)},
		{name: "only units", actual: new(25.0), units: new(50), capacity: new(200), want: new(30)},
		{name: "whole units", actual: new(20.0), units: new(3), capacity: new(15), want: new(1)},
		{name: "no capacity", units: new(50), want: new(50)},
		{name: "unavailable", unavailable: "quota_source_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &fakeKernelClient{}
			ag := New(Config{NodeID: "node-alice"}, client, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
			rt := &probeTestRuntime{
				fakeRuntime: &fakeRuntime{},
				onProbe: func(_ context.Context, req plugin.ProbeRequest) (plugin.ProbeResponse, error) {
					if !slices.Equal(req.Models, restored.Models) {
						t.Errorf("probe models = %v, want %v", req.Models, restored.Models)
					}
					return plugin.ProbeResponse{
						OK: true, RemainingPercent: tc.percent, RemainingUnits: tc.units, CapacityUnits: tc.capacity, QuotaUnavailable: tc.unavailable,
					}, nil
				},
			}
			if _, err := ag.probeSpec(t.Context(), restored, rt, true, nil); err != nil {
				t.Fatal(err)
			}
			req := client.probes[0]
			if !reflect.DeepEqual(req.RemainingPercent, tc.left) || !reflect.DeepEqual(req.RemainingUnits, tc.want) ||
				!reflect.DeepEqual(req.CapacityUnits, tc.capacity) || !reflect.DeepEqual(req.ActualRemainingPercent, tc.actual) ||
				!reflect.DeepEqual(req.ReservePercent, restored.Reserve) || req.QuotaUnavailable != tc.unavailable {
				t.Fatalf("unexpected quota report: %+v", req)
			}
		})
	}
}

func TestReserveExhaustsAndRecovers(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "ledger.sqlite"))
	check(err)
	t.Cleanup(func() { _ = db.Close() })
	clock, ids := &fixedClock{baseTime}, &testIDs{}
	svc := kernel.New(db, clock, ids, kernel.Config{}, nil, nil)
	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	node := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
	_, err = svc.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
		ID: node.ID, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("test-token")),
		Runtimes: []string{"fake"},
	})
	check(err)
	client := quotaProbeClient{fakeKernelClient: &fakeKernelClient{}, service: svc, node: node}
	agent := New(Config{NodeID: node.ID}, client, nil, nil, nil, nil, clock).(*agent)
	reset := baseTime.Add(time.Hour)
	alice := RuntimeSpec{Name: "fake", PoolID: "pool-alice", Models: []string{"fake-mid"}, Reserve: new(10.0)}
	bob := RuntimeSpec{Name: "fake", PoolID: "pool-bob", Models: alice.Models}
	windows := []domain.QuotaReading{
		{Name: "5h", RemainingPercent: new(45.0), ResetsAt: new(baseTime.Add(time.Minute))},
		{Name: "weekly", RemainingPercent: new(8.0), ResetsAt: &reset},
		{Name: "another model", RemainingPercent: new(0.0), Informational: true},
	}
	rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true, Windows: windows}}
	retry, err := agent.probeSpec(ctx, alice, rt, true, nil)
	check(err)
	if retry == nil || !retry.Equal(reset) {
		t.Fatalf("quota circuit retry = %v, want %v", retry, reset)
	}
	wantWindows := slices.Clone(windows)
	wantWindows[1].Governing = true
	check(db.View(ctx, func(r store.Reader) error {
		pool, err := r.Pool(ctx, alice.PoolID)
		if err == nil && (pool.Circuit != domain.CircuitOpen || !reflect.DeepEqual(pool.ActualRemainingPercent, new(8.0)) ||
			!reflect.DeepEqual(pool.ReservePercent, alice.Reserve) || !reflect.DeepEqual(pool.RemainingFraction.Value, new(0.0)) ||
			pool.Window != "weekly" || !reflect.DeepEqual(pool.ResetsAt, &reset) || !reflect.DeepEqual(pool.Windows, wantWindows)) {
			t.Errorf("stored pool did not preserve display quota or open its circuit: %+v", pool)
		}
		return err
	}))
	now, err := svc.Now(ctx, owner.ID)
	check(err)
	if !slices.ContainsFunc(now.Status, func(line domain.StatusLine) bool {
		return line.Ref == alice.PoolID && reflect.DeepEqual(line.Windows, wantWindows)
	}) {
		t.Fatalf("status did not carry measured windows: %+v", now.Status)
	}
	rt.probeResp = plugin.ProbeResponse{OK: true, RemainingUnits: new(1), CapacityUnits: new(1)}
	_, err = agent.probeSpec(ctx, bob, rt, true, nil)
	check(err)
	if len(rt.startReqs)+len(rt.resumeReqs) != 0 {
		t.Fatal("quota probes spent a model turn")
	}

	obj, err := svc.CreateObjective(ctx, owner, "Ship the fixture", 1)
	check(err)
	kr, err := svc.CreateKeyResult(ctx, owner, obj.ID, "Meet acceptance")
	check(err)
	for range 2 {
		_, err = svc.CreateDossier(ctx, owner, domain.DossierDraft{
			KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Deliver the fixture"},
		})
		check(err)
	}
	check(svc.Sweep(ctx))
	lease, err := svc.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
	check(err)
	if !lease.Leased || lease.Run.PoolID != bob.PoolID {
		t.Fatalf("expected the fallback pool, got %+v", lease)
	}
	clock.at = baseTime.Add(time.Minute)
	check(svc.Sweep(ctx))
	second, err := svc.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
	check(err)
	if second.Leased {
		t.Fatalf("leased a second dossier without quota recovery: %+v", second)
	}
	rt.probeResp = plugin.ProbeResponse{
		OK: true, RemainingPercent: new(11.0), RemainingUnits: new(11), CapacityUnits: new(100), ResetsAt: &reset,
	}
	retry, err = agent.probeSpec(ctx, alice, rt, true, nil)
	check(err)
	if retry != nil {
		t.Fatalf("positive adjusted quota still waiting until %v", retry)
	}
	check(svc.Sweep(ctx))
	recovered, err := svc.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
	check(err)
	if !recovered.Leased || recovered.Run.PoolID != alice.PoolID {
		t.Fatalf("expected a lease after a positive probe, got %+v", recovered)
	}
}

func TestQualificationQuotaFailureIsNotCredentialFailure(t *testing.T) {
	reset := baseTime.Add(time.Hour)
	spec := RuntimeSpec{Name: "fake", Command: "fake", PoolID: "pool-a"}
	rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true}}
	host := &fakeHost{
		runtimes: map[string]*fakeRuntime{spec.Command: rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{spec.Command: {
			RuntimeError: &plugin.RuntimeError{Class: plugin.ErrorQuota, RetryAt: &reset},
		}},
	}
	client := &fakeKernelClient{}
	ag := New(Config{NodeID: "node-a", Runtimes: []RuntimeSpec{spec}}, client, host, nil, nil, nil, fixedClock{baseTime})
	if err := ag.Qualify(t.Context()); err == nil {
		t.Fatal("quota-exhausted runtime qualified")
	}
	if len(client.probes) != 1 {
		t.Fatalf("expected one pool report, got %d", len(client.probes))
	}
	report := client.probes[0]
	if report.OK || report.ErrorClass != "quota" || report.RemainingPercent == nil || *report.RemainingPercent != 0 ||
		report.RetryAt == nil || !report.RetryAt.Equal(reset) || report.ResetsAt == nil || !report.ResetsAt.Equal(reset) {
		t.Fatalf("expected quota exhaustion with vendor reset, got %+v", report)
	}
}

func TestReserveOfHundredTakesNoWork(t *testing.T) {
	for name, probe := range map[string]plugin.ProbeResponse{
		"with figures":    {OK: true, RemainingPercent: new(80.0)},
		"without figures": {OK: true, QuotaUnavailable: "not_reported"},
	} {
		t.Run(name, func(t *testing.T) {
			path, repo := filepath.Join(t.TempDir(), NodeConfigName), testRepository(t)
			reserve := func(percent int) {
				writeConfigFile(t, path, withRepo(fmt.Sprintf(`{"runtimes":[
					{"name":"alice","command":"cmd-alice","pool_id":"pool-alice","models":["a1"],"reserve":%d},
					{"name":"bob","command":"cmd-bob","pool_id":"pool-bob","models":["b1"]}]}`, percent), repo))
			}
			started, release := make(chan struct{}, 1), make(chan struct{})
			alice := &fakeRuntime{probeResp: probe, startHandler: func(_ context.Context, _ plugin.StartRequest, emit func(plugin.Event) error) error {
				started <- struct{}{}
				<-release
				return emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: "limit"}})
			}}
			host := &fakeHost{
				runtimes:   map[string]*fakeRuntime{"cmd-alice": alice, "cmd-bob": {probeResp: plugin.ProbeResponse{OK: true}}},
				qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd-alice": {Passed: true}, "cmd-bob": {Passed: true}},
			}
			reserve(100)
			config, err := ParseNodeConfig(mustRead(t, path))
			if err != nil {
				t.Fatal(err)
			}
			client := &fakeKernelClient{}
			ag := New(Config{NodeID: "node-alice", NodeConfig: config, ConfigFile: path, Stderr: io.Discard},
				client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime}).(*agent)

			// reports returns how often the pool of alice was reported, and the last report.
			reports := func() (n int, last kernel.ReportProbeRequest) {
				client.mu.Lock()
				defer client.mu.Unlock()
				for _, p := range client.probes {
					if p.PoolID == "pool-alice" {
						n, last = n+1, p
					}
				}
				return n, last
			}
			empty := func(when string, want int) {
				t.Helper()
				n, last := reports()
				if n != want || last.RemainingPercent == nil || *last.RemainingPercent != 0 || last.ReservePercent == nil || *last.ReservePercent != 100 {
					t.Fatalf("%s: %d reports, last %+v; want %d and an empty pool, 100 %% reserved", when, n, last, want)
				}
				if got := ag.QualifiedRuntimes(); !slices.Equal(got, []string{"bob"}) {
					t.Fatalf("%s: runtimes in use = %v, want [bob]", when, got)
				}
			}
			heartbeat := func() {
				t.Helper()
				_ = ag.checkHeartbeatConfig(t.Context())
				if err := ag.sendHeartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				ag.reloads.Wait()
				if last := client.heartbeats[len(client.heartbeats)-1]; last.ConfigError != "" || !slices.Equal(last.Runtimes, []string{"alice", "bob"}) {
					t.Fatalf("heartbeat = %+v, want both runtimes and no error", last)
				}
			}

			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			empty("start", 1)
			if err := ag.probePool(t.Context(), ag.specs["alice"]); err != nil {
				t.Fatal(err)
			}
			empty("periodic probe", 2)
			if results, err := DiscoverRuntimes(t.Context(), host, config.Runtimes[:1]); err != nil || !results[0].Qualified {
				t.Fatalf("doctor = %+v, %v; want nothing to complain about", results, err)
			}
			if host.started["cmd-alice"] || alice.probeCount != 0 {
				t.Fatal("a completely reserved runtime was started or probed")
			}

			reserve(10)
			heartbeat()
			if _, last := reports(); !last.OK || *last.ReservePercent != 10 || last.RemainingPercent != nil && *last.RemainingPercent != 70 {
				t.Fatalf("report after lowering the reserve = %+v", last)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				ag.runClaimedLease(t.Context(), kernel.PullLeaseResult{Leased: true, PathClaims: []domain.PathClaim{{RepoID: "repo"}},
					Run: &domain.Run{ID: "run-1", DossierID: new(domain.ID("item-1")), Role: domain.RunWorker, Runtime: "alice", PoolID: "pool-alice", LeaseEpoch: 1}})
			}()
			select {
			case <-started:
			case <-done:
				t.Fatalf("the run did not reach the runtime: %+v", client.receipts)
			}

			before, _ := reports()
			reserve(100)
			heartbeat()
			empty("reserved during a run", before+1)
			if alice.closed {
				t.Fatal("the adapter was closed under a run in progress")
			}
			close(release)
			<-done
			if r := client.receipts[0]; r.ErrorClass != string(plugin.ErrorQuota) {
				t.Fatalf("receipt = %+v, want the run's own end", r)
			}
			empty("after a run that ended on quota", before+2)
			if !alice.closed {
				t.Fatal("the adapter stayed open after its last run")
			}
		})
	}
}

func TestReserveOfHundredDuringProbe(t *testing.T) {
	client := &fakeKernelClient{}
	alice := RuntimeSpec{Name: "alice", Command: "cmd-alice", PoolID: "pool-alice"}
	ag := New(Config{NodeID: "node-alice", Runtimes: []RuntimeSpec{alice}}, client, &fakeHost{}, nil, nil, nil, fixedClock{baseTime}).(*agent)
	err := ag.unlessReserved(t.Context(), "alice", func() error {
		reserved := alice
		reserved.Reserve = new(100.0)
		ag.specs["alice"] = reserved
		return errors.New("late failure")
	})
	if err != nil || len(client.probes) != 1 || *client.probes[0].ReservePercent != 100 {
		t.Fatalf("error %v, reports %+v; want the reserved pool as the last report", err, client.probes)
	}
}
