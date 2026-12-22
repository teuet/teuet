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

type recordingPluginRT struct {
	started []plugin.StartRequest
	events  []plugin.Event
}

func (r *recordingPluginRT) Handshake() plugin.Handshake {
	return plugin.Handshake{Kind: plugin.KindRuntime, ContractVersion: plugin.ContractVersion}
}

func (r *recordingPluginRT) Probe(context.Context, plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	return plugin.ProbeResponse{OK: true}, nil
}

func (r *recordingPluginRT) Start(_ context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	r.started = append(r.started, req)
	for _, ev := range r.events {
		if err := onEvent(ev); err != nil {
			return err
		}
	}
	return nil
}

func (r *recordingPluginRT) Resume(ctx context.Context, req plugin.StartRequest, onEvent func(plugin.Event) error) error {
	return r.Start(ctx, req, onEvent)
}

func (r *recordingPluginRT) Close() error { return nil }

func (r *recordingPluginRT) Pgid() (int, bool) { return 0, false }

type recordingPluginHost struct {
	rt *recordingPluginRT
}

func (h recordingPluginHost) StartRuntime(context.Context, string, ...string) (plugin.Runtime, error) {
	return h.rt, nil
}

func (h recordingPluginHost) QualifyRuntime(context.Context, plugin.Runtime, plugin.ProbeRequest) (plugin.ProbeSuiteResult, error) {
	return plugin.ProbeSuiteResult{Passed: true, WorkspaceWrite: true, CompoundCommand: true, GitCommit: true, ReceiptDelivery: true, SessionCaptured: true}, nil
}

// TestDispatchChoosesEffortAndAdapterReceivesIt verifies the end-to-end flow:
//  1. --runtime JSON parses per-model capability declarations alongside plain names.
//  2. Qualify reports model_capabilities on the pool snapshot.
//  3. Dispatch chooses the lowest declared effort meeting the role's tier floor, records it on the Run,
//     and passes it through nodeagent to the runtime adapter's StartRequest.
//  4. After a capability failure, dispatch raises effort on the same model before switching to a stronger model.
func TestDispatchChoosesEffortAndAdapterReceivesIt(t *testing.T) {
	ctx := t.Context()
	spec, err := parseRuntimeSpec(`{
		"name":"codex",
		"command":"codex-adapter",
		"pool_id":"pool-codex",
		"models":[
			{"name":"astra-mid","tier":"mid","efforts":["low",{"name":"medium","tier":"mid"},{"name":"high","tier":"high"}],"tags":["code"]},
			{"name":"astra-strong","tier":"strong","efforts":[{"name":"medium","tier":"mid"},{"name":"high","tier":"high"},{"name":"xhigh","tier":"strong"}],"tags":["code","review"]}
		]
	}`)
	if err != nil {
		t.Fatalf("parseRuntimeSpec: %v", err)
	}
	if len(spec.Models) != 2 || len(spec.ModelCapabilities) != 2 {
		t.Fatalf("parsed spec = %+v, want 2 models and 2 capabilities", spec)
	}

	home := t.TempDir()
	db, err := store.OpenSQLite(ctx, filepath.Join(home, "effort.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	clock, ids := fixedClock{}, localIDs{testActor.ID}
	svc := kernel.New(db, clock, ids, kernel.NewFleetConfig(db, clock, ids, nil, 0), nil, nil)

	listRuns := func(dossierID domain.ID) []domain.Run {
		t.Helper()
		var runs []domain.Run
		if err := db.View(ctx, func(r store.Reader) error {
			var err error
			runs, err = r.Runs(ctx, &dossierID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return runs
	}

	if _, err := svc.SetRollingCap(ctx, testActor, kernel.SetRollingCapRequest{Scope: "team", DailyCapUSD: 100}); err != nil {
		t.Fatal(err)
	}
	node, err := svc.RegisterNode(ctx, testActor, kernel.RegisterNodeRequest{
		ID: "node-effort-1", Owner: testActor.ID, TokenHash: api.TokenHash("effort-fixture-token"), Runtimes: []string{"codex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	client := directKernelClient{svc: svc, actor: nodeActor}

	rt := &recordingPluginRT{events: []plugin.Event{
		{SessionID: "sess-effort"},
		{Output: "Done.\n\nApproach: minimal change", Approach: "minimal change"},
		{Exit: &plugin.ExitEvent{Code: 0}},
	}}
	ag := nodeagent.New(nodeagent.Config{
		NodeID:   node.ID,
		Runtimes: []nodeagent.RuntimeSpec{spec},
	}, client, recordingPluginHost{rt: rt}, stubKeystore{}, nodeagent.NewGitWorktreeManager(t.TempDir()), stubMergeRunner{}, stubVerifier{}, clock)

	if err := ag.Qualify(ctx); err != nil {
		t.Fatalf("Qualify: %v", err)
	}

	o, err := svc.CreateObjective(ctx, testActor, "Effort selection", 1)
	if err != nil {
		t.Fatal(err)
	}
	kr, err := svc.CreateKeyResult(ctx, testActor, o.ID, "Verify effort routing")
	if err != nil {
		t.Fatal(err)
	}
	medium := domain.ComplexityM
	d, err := svc.CreateDossier(ctx, testActor, domain.DossierDraft{
		KRID: kr.ID, Owner: testActor.ID, ComplexityTier: &medium, Intent: domain.IntentDraft{Goal: "Test default effort"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}

	// Pull and execute until the worker run for our dossier runs.
	var workerRun *domain.Run
	for i := 0; i < 10; i++ {
		worked, err := ag.RunOnce(ctx)
		if err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if !worked {
			break
		}
		for _, r := range listRuns(d.ID) {
			if r.Role == domain.RunWorker && r.EndedAt != nil {
				cp := r
				workerRun = &cp
				break
			}
		}
		if workerRun != nil {
			break
		}
	}
	if workerRun == nil {
		t.Fatal("worker run did not execute")
	}
	if workerRun.Model == nil || *workerRun.Model != "astra-mid" {
		t.Fatalf("initial worker model = %v, want astra-mid", workerRun.Model)
	}
	// Default effort for worker (base floor mid) from ["low","medium","high"] is "medium".
	if workerRun.Effort != "medium" {
		t.Fatalf("recorded Run.Effort = %q, want %q", workerRun.Effort, "medium")
	}
	var gotStart *plugin.StartRequest
	for i := range rt.started {
		if rt.started[i].RunID == workerRun.ID {
			gotStart = &rt.started[i]
			break
		}
	}
	if gotStart == nil {
		t.Fatalf("adapter never received StartRequest for run %s", workerRun.ID)
	}
	if gotStart.Effort != "medium" || gotStart.Model != "astra-mid" {
		t.Fatalf("adapter received model=%q effort=%q, want astra-mid / medium", gotStart.Model, gotStart.Effort)
	}

	// Now verify escalation after a capability failure:
	// Failure 1 raises effort on astra-mid (medium -> high) before switching to astra-strong.
	// Failure 2 exhausts astra-mid's efforts and switches to astra-strong.
	fc := domain.FailureCapability
	seedCapFailures := func(goal string, count int) domain.Dossier {
		t.Helper()
		dos, err := svc.CreateDossier(ctx, testActor, domain.DossierDraft{
			KRID: kr.ID, Owner: testActor.ID, ComplexityTier: &medium, Intent: domain.IntentDraft{Goal: goal},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx store.Tx) error {
			cur, err := tx.Dossier(ctx, dos.ID)
			if err != nil {
				return err
			}
			for i := 1; i <= count; i++ {
				cur.Attempts = append(cur.Attempts, domain.Attempt{
					AttemptNo: i, IntentRev: cur.Intent.Rev, Approach: "prior try",
					Verification: domain.Verification{Result: domain.VerificationFail},
					FailureClass: &fc, CountsAgainstBudget: true,
					RouterStateVer: "router-v1", PolicyPackVer: "policy-v1", DecidedBy: testActor,
				})
			}
			base := cur.Rev
			cur.Rev++
			ev := domain.AuditRow{
				EventID: ids.NewID(), Kind: domain.EventAttemptRecorded, EntityKind: domain.EntityDossier,
				EntityID: cur.ID, DossierID: &cur.ID, DossierRev: &cur.Rev, Actor: testActor, At: clock.Now(),
			}
			return tx.UpdateDossier(ctx, base, cur, ev)
		}); err != nil {
			t.Fatal(err)
		}
		return dos
	}

	d2 := seedCapFailures("Test effort escalation", 1)
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	leasedWorker := func(id domain.ID) domain.Run {
		t.Helper()
		for range 10 {
			if run := escalatedWorker(t, listRuns(id)); run.LeaseEpoch > 0 {
				return run
			}
			if _, err := ag.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
		}
		t.Fatalf("no worker of %s was leased", id)
		return domain.Run{}
	}
	run2 := leasedWorker(d2.ID)
	if modelText(run2.Model) != "astra-mid" || run2.Effort != "high" {
		t.Fatalf("1st capability failure selected model=%s effort=%q, want astra-mid / high (raise effort before switching model)", modelText(run2.Model), run2.Effort)
	}

	// Second capability failure exhausts astra-mid's effort ladder -> switches to astra-strong.
	d3 := seedCapFailures("Test model escalation after efforts exhausted", 2)
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	run3 := leasedWorker(d3.ID)
	if modelText(run3.Model) != "astra-strong" || run3.Effort != "xhigh" {
		t.Fatalf("2nd capability failure selected model=%s effort=%q, want astra-strong / xhigh", modelText(run3.Model), run3.Effort)
	}
}

func escalatedWorker(t *testing.T, runs []domain.Run) domain.Run {
	t.Helper()
	var workers []domain.Run
	for _, r := range runs {
		if r.Role == domain.RunWorker {
			workers = append(workers, r)
		}
	}
	if len(workers) != 1 {
		t.Fatalf("expected 1 worker run, got %d", len(workers))
	}
	return workers[0]
}

func modelText(m *string) string {
	if m == nil {
		return "<nil>"
	}
	return *m
}
