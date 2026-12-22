package nodeagent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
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
	if err := json.Unmarshal([]byte(`{"name":"fake","command":"fake","pool_id":"pool-alice","models":["fake-mid"],"reserve":10}`), &spec); err != nil {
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
	for _, raw := range []string{`{"reserve":-0.1}`, `{"reserve":100}`} {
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
			ag := New(Config{NodeID: "node-alice"}, client, nil, nil, nil, nil, nil, fixedClock{baseTime}).(*agent)
			rt := &fakeRuntime{probeResp: plugin.ProbeResponse{
				OK: true, RemainingPercent: tc.percent, RemainingUnits: tc.units, CapacityUnits: tc.capacity, QuotaUnavailable: tc.unavailable,
			}}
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
	svc := kernel.New(db, clock, ids, kernel.NewFleetConfig(db, clock, ids, nil, 0), nil, nil)
	owner := domain.Principal{ID: "alice", Kind: domain.PrincipalHuman}
	node := domain.Principal{ID: "node-1", Kind: domain.PrincipalNode}
	_, err = svc.RegisterNode(ctx, owner, kernel.RegisterNodeRequest{
		ID: node.ID, Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("test-token")),
		Runtimes: []string{"fake"},
	})
	check(err)
	client := quotaProbeClient{fakeKernelClient: &fakeKernelClient{}, service: svc, node: node}
	agent := New(Config{NodeID: node.ID}, client, nil, nil, nil, nil, nil, clock).(*agent)
	reset := baseTime.Add(time.Hour)
	alice := RuntimeSpec{Name: "fake", PoolID: "pool-alice", Models: []string{"fake-mid"}, Reserve: new(10.0)}
	bob := RuntimeSpec{Name: "fake", PoolID: "pool-bob", Models: alice.Models}
	rt := &fakeRuntime{probeResp: plugin.ProbeResponse{
		OK: true, RemainingPercent: new(10.0), RemainingUnits: new(10), CapacityUnits: new(100), ResetsAt: &reset,
	}}
	retry, err := agent.probeSpec(ctx, alice, rt, true, nil)
	check(err)
	if retry == nil || !retry.Equal(reset) {
		t.Fatalf("quota circuit retry = %v, want %v", retry, reset)
	}
	check(db.View(ctx, func(r store.Reader) error {
		pool, err := r.Pool(ctx, alice.PoolID)
		if err == nil && (pool.Circuit != domain.CircuitOpen || !reflect.DeepEqual(pool.ActualRemainingPercent, new(10.0)) ||
			!reflect.DeepEqual(pool.ReservePercent, alice.Reserve)) {
			t.Errorf("stored pool did not preserve display quota or open its circuit: %+v", pool)
		}
		return err
	}))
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
	ag := New(Config{NodeID: "node-a", Runtimes: []RuntimeSpec{spec}}, client, host, nil, nil, nil, nil, fixedClock{baseTime})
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
