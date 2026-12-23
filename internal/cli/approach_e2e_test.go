package cli

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/teuet/teuet/internal/api"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/store"
)

// directKernelClient adapts a real kernel.Service into a nodeagent.KernelClient for a node
// actor, without going through the socket/HTTP transport: the node-authenticated actor that
// transport attaches is supplied directly instead (SPEC §8.3, §9.2).
type directKernelClient struct {
	svc   kernel.Service
	actor domain.Principal
}

func (c directKernelClient) PullLease(ctx context.Context, req kernel.PullLeaseRequest) (kernel.PullLeaseResult, error) {
	return c.svc.PullLease(ctx, c.actor, req)
}
func (c directKernelClient) RequestHostL3(ctx context.Context, req kernel.HostL3Request) (domain.HostedL3Lease, error) {
	return c.svc.RequestHostL3(ctx, c.actor, req)
}
func (c directKernelClient) Heartbeat(ctx context.Context, req kernel.HeartbeatRequest) (kernel.HeartbeatResult, error) {
	return c.svc.Heartbeat(ctx, c.actor, req)
}
func (c directKernelClient) LiveMessages(ctx context.Context, req kernel.LiveMessagesRequest) (kernel.LiveMessagesResult, error) {
	return c.svc.LiveMessages(ctx, c.actor, req)
}
func (c directKernelClient) SyncNodeDeclaration(ctx context.Context, req kernel.SyncNodeDeclarationRequest) (domain.Node, error) {
	return c.svc.SyncNodeDeclaration(ctx, c.actor, req)
}
func (c directKernelClient) ReportProbe(ctx context.Context, req kernel.ReportProbeRequest) (domain.PoolSnapshot, error) {
	return c.svc.ReportProbe(ctx, c.actor, req)
}
func (c directKernelClient) ReportLoginChallenge(ctx context.Context, req kernel.ReportLoginChallengeRequest) (domain.Ask, error) {
	return c.svc.ReportLoginChallenge(ctx, c.actor, req)
}
func (c directKernelClient) RecordReceipt(ctx context.Context, req kernel.RunReceipt) (domain.Run, error) {
	return c.svc.RecordReceipt(ctx, c.actor, req)
}
func (c directKernelClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	return c.svc.CheckSideEffect(ctx, c.actor, req)
}
func (c directKernelClient) ResolveSideEffect(ctx context.Context, req kernel.ResolveSideEffectRequest) (domain.SideEffect, error) {
	return c.svc.ResolveSideEffect(ctx, c.actor, req)
}

func (c directKernelClient) RecordSideEffect(ctx context.Context, req kernel.RecordSideEffectRequest) (domain.SideEffect, error) {
	return c.svc.RecordSideEffect(ctx, c.actor, req)
}
func (c directKernelClient) ApplyCoordinatorDecision(ctx context.Context, req kernel.ApplyCoordinatorDecisionRequest) (kernel.ApplyCoordinatorDecisionResult, error) {
	return c.svc.ApplyCoordinatorDecision(ctx, c.actor, req)
}
func (c directKernelClient) SubmitAuditFindings(ctx context.Context, req kernel.SubmitAuditFindingsRequest) ([]domain.AuditFinding, error) {
	return c.svc.SubmitAuditFindings(ctx, c.actor, req)
}
func (c directKernelClient) SubmitProposal(ctx context.Context, req kernel.SubmitProposalRequest) (domain.Proposal, error) {
	return c.svc.SubmitProposal(ctx, c.actor, req)
}
func (c directKernelClient) RecordShadowResult(ctx context.Context, req kernel.RecordShadowResultRequest) (domain.ShadowObservation, error) {
	return c.svc.RecordShadowResult(ctx, c.actor, req)
}
func (c directKernelClient) RepositoryIDs(ctx context.Context) ([]domain.ID, error) {
	repos, err := c.svc.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]domain.ID, len(repos))
	for i, r := range repos {
		ids[i] = r.ID
	}
	return ids, nil
}

// TestWorkerApproachEndToEndFakeRuntime proves the full pipeline end to end against a real
// kernel.Service: a fake worker runtime's final message carries an "Approach:" section
// (plugin.Event.Approach), the real node agent carries that text onto the worker run's receipt,
// and L0 records it as the dossier's attempt approach, instead of "not reported"
// (dossier id-VEGFAQMLCZ7O5LV4ROHU7NL64Z).
func TestWorkerApproachEndToEndFakeRuntime(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(home, "approach-e2e.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock, ids := fixedClock{}, localIDs{testActor.ID}
	svc := kernel.New(db, clock, ids, kernel.NewFleetConfig(db, clock, ids, nil, 0), nil, nil)

	if _, err := svc.SetRollingCap(ctx, testActor, kernel.SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}); err != nil {
		t.Fatal(err)
	}
	node, err := svc.RegisterNode(ctx, testActor, kernel.RegisterNodeRequest{
		ID: "node-approach-1", Owner: testActor.ID, TokenHash: api.TokenHash("approach-fixture-token"), Runtimes: []string{"fake"},
	})
	if err != nil {
		t.Fatal(err)
	}
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	if _, err := svc.ReportProbe(ctx, nodeActor, kernel.ReportProbeRequest{
		NodeID: node.ID, PoolID: "pool-approach", Runtime: "fake", OK: true, Models: []string{"fake-model"},
	}); err != nil {
		t.Fatal(err)
	}

	o, err := svc.CreateObjective(ctx, testActor, "Ship the fixture", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, testActor, o.ID, "Meet acceptance")
	if err != nil {
		t.Fatal(err)
	}
	d, err := svc.CreateDossier(ctx, testActor, domain.DossierDraft{
		KRID: kr.ID, Owner: testActor.ID, Intent: domain.IntentDraft{Goal: "Ship the change"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	wantApproach := "Mapped requirement 1 by adding X; requirement 2 by Y."
	client := directKernelClient{svc: svc, actor: nodeActor}
	host := stubPluginHost{rt: &stubPluginRT{events: []plugin.Event{
		{SessionID: "sess-approach"},
		{Output: "Shipped the change.\n\nApproach: " + wantApproach, Approach: wantApproach},
		{Exit: &plugin.ExitEvent{Code: 0}},
	}}}
	ag := nodeagent.New(nodeagent.Config{
		NodeID:   node.ID,
		Runtimes: []nodeagent.RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-approach", Models: []string{"fake-model"}}},
	}, client, host, stubKeystore{}, nodeagent.NewGitWorktreeManager(t.TempDir()), stubMergeRunner{}, stubVerifier{}, clock)

	if err := ag.Qualify(ctx); err != nil {
		t.Fatalf("qualify: %v", err)
	}
	// The node may also be eligible to lease an unrelated fleet-maintenance run (a
	// coordinator or auditor run with no bearing on this dossier) before the worker run
	// this test cares about; keep pulling until that worker run lands.
	var got domain.Dossier
	for i := 0; i < 10; i++ {
		worked, err := ag.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce = (%v, %v)", worked, err)
		}
		if !worked {
			break
		}
		got, err = svc.Dossier(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Attempts) > 0 {
			break
		}
	}
	if len(got.Attempts) != 1 {
		t.Fatalf("attempts = %+v, state=%v waiting=%v", got.Attempts, got.State, got.WaitingOn)
	}
	if got.Attempts[0].Approach != wantApproach {
		t.Fatalf("attempt approach = %q, want %q", got.Attempts[0].Approach, wantApproach)
	}
}
