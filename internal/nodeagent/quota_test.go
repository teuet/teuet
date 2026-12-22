package nodeagent

import (
	"context"
	"path/filepath"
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

func TestDepletedPoolFailsOverWithoutTurn(t *testing.T) {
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
	spec := RuntimeSpec{Name: "fake", PoolID: "pool-a", Models: []string{"fake-mid"}}
	rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true, RemainingUnits: ptr(10), CapacityUnits: ptr(10)}}
	_, err = agent.probeSpec(ctx, spec, rt, true, nil)
	check(err)
	rt.probeResp = plugin.ProbeResponse{OK: true, RemainingPercent: ptr(0.0)}
	retry, err := agent.probeSpec(ctx, spec, rt, true, nil)
	check(err)
	if retry == nil {
		t.Fatal("measured exhaustion did not open the quota circuit")
	}
	spec.PoolID = "pool-b"
	rt.probeResp = plugin.ProbeResponse{OK: true, RemainingUnits: ptr(1), CapacityUnits: ptr(1)}
	_, err = agent.probeSpec(ctx, spec, rt, true, nil)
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
	if !lease.Leased || lease.Run.PoolID != spec.PoolID {
		t.Fatalf("expected the fallback pool, got %+v", lease)
	}
	clock.at = retry.Add(time.Second)
	check(svc.Sweep(ctx))
	second, err := svc.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
	check(err)
	if second.Leased {
		t.Fatalf("leased a second dossier without quota recovery: %+v", second)
	}
	spec.PoolID = "pool-a"
	_, err = agent.probeSpec(ctx, spec, rt, true, nil)
	check(err)
	check(svc.Sweep(ctx))
	recovered, err := svc.PullLease(ctx, node, kernel.PullLeaseRequest{NodeID: node.ID})
	check(err)
	if !recovered.Leased || recovered.Run.PoolID != spec.PoolID {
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
