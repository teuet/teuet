package kernel

import (
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestWrongRuntimeAndFamilyRefusedImmediately(t *testing.T) {
	f := newL3HoldFixture(t)
	node := unwrap(f.svc.RegisterNode(f.ctx, owner, RegisterNodeRequest{
		ID: "node-rt", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-rt-token")),
		Runtimes: []string{"agy-gemini", "agy-claude", "codex"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	for _, p := range []ReportProbeRequest{
		{PoolID: "pool-gem", NodeID: node.ID, Runtime: "agy-gemini", Vendor: "google", Models: []string{"gemini-2.5-pro", "claude-sonnet-4"}, QuotaWindow: domain.QuotaWindow{QuotaFamily: "gemini"}, OK: true},
		{PoolID: "pool-cl", NodeID: node.ID, Runtime: "agy-claude", Vendor: "anthropic", Models: []string{"claude-sonnet-4", "gemini-2.5-pro"}, QuotaWindow: domain.QuotaWindow{QuotaFamily: "claude/gpt"}, OK: true},
		{PoolID: "pool-cx", NodeID: node.ID, Runtime: "codex", Vendor: "openai", Models: []string{"gpt-5-codex"}, OK: true},
	} {
		unwrap(f.svc.ReportProbe(f.ctx, nodeActor, p))(t)
	}

	d := f.createDossier(t)
	// Wrong runtime name is refused at once with the runtimes that exist.
	bad := []string{"bogus/gpt-9"}
	_, err := f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &bad},
	})
	if err == nil || !strings.Contains(err.Error(), `unknown runtime "bogus"`) ||
		!strings.Contains(err.Error(), "agy-claude") || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("wrong runtime err = %v, want unknown runtime listing available runtimes", err)
	}

	// Cross-family models on mixed-list pools are refused in both directions with a working alternative,
	// even though ReportProbe sorts Models alphabetically (putting claude-sonnet-4 before gemini-2.5-pro).
	cross := []string{"agy-gemini/claude-opus-5"}
	_, err = f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &cross},
	})
	if err == nil || !strings.Contains(err.Error(), "agy-gemini") ||
		!strings.Contains(err.Error(), "claude-opus-5") || !strings.Contains(err.Error(), "agy-claude/claude-opus-5") {
		t.Fatalf("cross-family err = %v, want family refusal with working alternative", err)
	}

	revCross := []string{"agy-claude/gemini-3-ultra"}
	_, err = f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &revCross},
	})
	if err == nil || !strings.Contains(err.Error(), "agy-claude") ||
		!strings.Contains(err.Error(), "gemini-3-ultra") || !strings.Contains(err.Error(), "agy-gemini/gemini-3-ultra") {
		t.Fatalf("reverse cross-family err = %v, want family refusal with working alternative", err)
	}

	// Same-family models dispatch to their matching mixed-list pool.
	sameGem := []string{"agy-gemini/gemini-2.5-pro"}
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &sameGem},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	lease := unwrap(f.svc.PullLease(f.ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	if !lease.Leased || lease.Run.PoolID != "pool-gem" || lease.Run.Model == nil || *lease.Run.Model != "gemini-2.5-pro" {
		t.Fatalf("same-family lease = %+v, want pool-gem / gemini-2.5-pro", lease.Run)
	}
}

func (f l3HoldFixture) declareModels(t *testing.T, models ...string) {
	t.Helper()
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
		NodeID: f.node.ID, PoolID: "pool", Runtime: "test", OK: true, Models: models,
	}))(t)
}

func TestRerunSkipsRemovedModel(t *testing.T) {
	f := newL3HoldFixture(t)
	d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
		Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Write a report"},
		RequiredCapabilities: []string{"test/test-model"},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	worker := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, d, domain.RunWorker)))(t)
	if !worker.Leased || worker.Run.ModelName() != "test-model" {
		t.Fatalf("initial lease = %+v", worker)
	}
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, *worker.Run, "report")))(t)
	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	review := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, d, domain.RunReviewer)))(t)
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, approveReceipt(*review.Run, domain.Artifact{SHA256: d.Delivery.ArtifactSHA256})))(t)
	unwrap(f.svc.RecordVerdict(f.ctx, owner, verdict(d, "approve", domain.DecisionApprove)))(t)

	f.declareModels(t, "replacement")
	reopened := unwrap(f.svc.ReopenDossier(f.ctx, owner, ReopenRequest{
		DossierID: d.ID, Reason: "Missing a section", Evidence: []string{"report.md:1"},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	equal(t, "reopened wait", view.Wait.WaitingOn, domain.WaitNode)
	for _, run := range view.Runs {
		if run.Role == domain.RunWorker && run.IntentRev == reopened.Intent.Rev {
			t.Fatalf("unexpected rerun: %+v", run)
		}
	}
	f.declareModels(t, "test-model", "replacement")
	check(t, f.svc.Sweep(f.ctx))
	next := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, reopened, domain.RunWorker)))(t)
	if !next.Leased || next.Run.ModelName() != "test-model" {
		t.Fatalf("lease after restoring the model = %+v", next)
	}
}

func TestUnlistedNamedModelWaitSaysWhy(t *testing.T) {
	f := newL3HoldFixture(t)
	d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
		Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Write a report"},
		RequiredCapabilities: []string{"test/missing"},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	if view.Wait == nil || view.Wait.WaitingOn != domain.WaitNode || view.Wait.Detail == nil || len(view.Asks) != 0 {
		t.Fatalf("wait = %+v, asks = %+v", view.Wait, view.Asks)
	}
	reason := view.Wait.Detail.Token
	for _, part := range []string{"no node lists test/missing", "runtime config", "teuet route " + d.Handle.Handle + " none"} {
		if !strings.Contains(reason, part) {
			t.Fatalf("wait %q lacks %q", reason, part)
		}
	}
	status := unwrap(f.svc.DossierStatus(f.ctx, owner.ID, d.ID))(t)
	equal(t, "status reason", status.Reason, reason)
}

func TestUnknownModelStopsWithoutRetryOrL2AndTellsNamer(t *testing.T) {
	f := newL3HoldFixture(t)
	d := f.createDossier(t)

	f.declareModels(t)
	// The owner names an unlisted model on the item (only the owner or their supervisor may change it).
	caps := []string{"test/gpt-99"}
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &caps},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))

	lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	if !lease.Leased || lease.Run.Model == nil || *lease.Run.Model != "gpt-99" || lease.Run.ModelTier != nil {
		t.Fatalf("leased unlisted run = %+v, want model=gpt-99 and nil ModelTier", lease.Run)
	}

	// DossierView has no settled usage while the first run is active.
	activeView := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	if activeView.Cost.Value != nil || activeView.Cost.Unavailable != "unsettled run (1)" {
		t.Fatalf("active unlisted cost = %+v, want unavailable by cause, without the run ID", activeView.Cost)
	}

	// Vendor refuses the model name.
	const vendorMsg = "The model 'gpt-99' does not exist or you do not have access to it."
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: string(plugin.ErrorUnknownModel), ErrorMessage: vendorMsg,
	}))(t)

	after := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "held on L3", after.WaitingOn, domain.WaitL3)

	view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	wantReason := "test does not know the model gpt-99: " + vendorMsg
	if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Token != wantReason {
		t.Fatalf("wait = %+v, want %q", view.Wait, wantReason)
	}

	// No retry queued, no L2 wake, pool circuit stays closed.
	if len(view.Runs) != 1 {
		t.Fatalf("runs = %d, want 1 (no retry)", len(view.Runs))
	}
	check(t, f.svc.Sweep(f.ctx))
	if len(unwrap(f.svc.DossierView(f.ctx, d.ID))(t).Runs) != 1 {
		t.Fatalf("Sweep must not retry an unknown-model item")
	}
	nowView := unwrap(f.svc.Now(f.ctx, owner.ID))(t)
	if nowView.Pools.Value != nil {
		for _, p := range *nowView.Pools.Value {
			if p.ID == "pool" {
				equal(t, "pool circuit stays closed", p.Circuit, domain.CircuitClosed)
			}
		}
	}

	// The owner (who named the model) is told via the hold Ask.
	if len(view.Asks) != 1 || view.Asks[0].Addressee != owner.ID || !strings.Contains(view.Asks[0].Question, wantReason) {
		t.Fatalf("asks = %+v, want one Ask addressed to %s with %q", view.Asks, owner.ID, wantReason)
	}

	// The same route with --now ends nothing here, and the refused model is not tried again.
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &after.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance, Now: true,
		Payload: domain.SteerPayload{RequiredCapabilities: &caps},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	view = unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	if view.Dossier.WaitingOn != domain.WaitL3 || view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Token != wantReason ||
		len(view.Runs) != 1 || len(view.Asks) != 1 || view.Asks[0].State != domain.AskOpen {
		t.Fatalf("same route with --now: wait %+v, runs %d, asks %+v, want the hold and its Ask unchanged", view.Wait, len(view.Runs), view.Asks)
	}
	after = view.Dossier

	// Fixing the route withdraws the Ask and queues a fresh worker.
	fixed := []string{"test/test-model"}
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &after.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &fixed},
	}))(t)
	resumed := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	equal(t, "hold cleared", resumed.WaitingOn, domain.WaitNone)
	if len(unwrap(f.svc.DossierView(f.ctx, d.ID))(t).Runs) != 2 {
		t.Fatalf("expected fresh worker after reroute")
	}
}

func TestUnknownModelTellsCreatorAndMovesToLaterEditor(t *testing.T) {
	f := newL3HoldFixture(t)
	f.declareModels(t, "test-model", "gpt-99", "gpt-100")
	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Named model creator", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Meet acceptance"))(t)
	bob := domain.Principal{ID: "bob", Kind: domain.PrincipalHuman}
	d := unwrap(f.svc.CreateDossier(f.ctx, bob, domain.DossierDraft{
		KRID: kr.ID, Owner: bob.ID,
		Intent:               domain.IntentDraft{Title: "Created by bob", Goal: "Run bob's named model"},
		RequiredCapabilities: []string{"test/gpt-99"},
	}))(t)
	for _, id := range []domain.ID{owner.ID, bob.ID} {
		unwrap(f.svc.UpsertMember(f.ctx, owner, UpsertMemberRequest{MemberID: id, Timezone: "UTC"}))(t)
	}
	unwrap(f.svc.TransferDossier(f.ctx, bob, d.ID, owner.ID, "owner continues it"))(t)
	check(t, f.svc.Sweep(f.ctx))

	lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	if !lease.Leased {
		t.Fatal("expected initial worker lease")
	}
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
		RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: string(plugin.ErrorUnknownModel), ErrorMessage: "model: gpt-99",
	}))(t)

	view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	if len(view.Asks) != 1 || view.Asks[0].Addressee != "bob" {
		t.Fatalf("creator asks = %+v, want Ask addressed to bob", view.Asks)
	}

	// A later routing edit by alice moves the notice to alice.
	after := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	nextCaps := []string{"test/gpt-100"}
	unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &after.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &nextCaps},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))
	lease2 := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
	if !lease2.Leased {
		t.Fatal("expected second worker lease")
	}
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
		RunID: lease2.Run.ID, LeaseEpoch: lease2.Run.LeaseEpoch, Outcome: domain.RunFailed,
		ErrorClass: string(plugin.ErrorUnknownModel), ErrorMessage: "model: gpt-100",
	}))(t)

	view2 := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	var open []domain.Ask
	for _, a := range view2.Asks {
		if a.State == domain.AskOpen {
			open = append(open, a)
		}
	}
	if len(open) != 1 || open[0].Addressee != owner.ID {
		t.Fatalf("editor open asks = %+v, want Ask addressed to %s", open, owner.ID)
	}
}

func TestEmptyFleetRefusesUnknownRuntimeOnCreateAndRoute(t *testing.T) {
	ctx := t.Context()
	db := unwrap(store.OpenSQLite(ctx, ":memory:"))(t)
	t.Cleanup(func() { check(t, db.Close()) })
	clock := &manualClock{at: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}
	ids := &sequentialIDs{}
	svc := New(db, clock, ids, Config{}, steer.New(ids), nil)
	obj := unwrap(svc.CreateObjective(ctx, owner, "Empty fleet", 1))(t)
	kr := unwrap(svc.CreateKeyResult(ctx, owner, obj.ID, "Meet acceptance"))(t)

	_, err := svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID,
		Intent:               domain.IntentDraft{Title: "Bad runtime", Goal: "Run bogus model"},
		RequiredCapabilities: []string{"bogus/gpt-9"},
	})
	if err == nil || !strings.Contains(err.Error(), `unknown runtime "bogus"`) || !strings.Contains(err.Error(), "no runtime is registered yet") {
		t.Fatalf("create on empty fleet err = %v, want unknown runtime with no runtime registered yet", err)
	}

	d := unwrap(svc.CreateDossier(ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID,
		Intent: domain.IntentDraft{Title: "Plain item", Goal: "Route later"},
	}))(t)
	bad := []string{"bogus/gpt-9"}
	_, err = svc.ApplySteer(ctx, owner, steer.Request{
		DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &bad},
	})
	if err == nil || !strings.Contains(err.Error(), `unknown runtime "bogus"`) || !strings.Contains(err.Error(), "no runtime is registered yet") {
		t.Fatalf("route on empty fleet err = %v, want unknown runtime with no runtime registered yet", err)
	}
}

func TestLateUnknownModelAfterRouteEditDoesNotHoldOrNotifyNewEditor(t *testing.T) {
	f := newL3HoldFixture(t)
	f.declareModels(t, "test-model", "gpt-99")
	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Late refusal", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Meet acceptance"))(t)

	t.Run("replaced with another named model", func(t *testing.T) {
		d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: kr.ID, Owner: owner.ID,
			Intent:               domain.IntentDraft{Title: "Replaced route", Goal: "Run model"},
			RequiredCapabilities: []string{"test/gpt-99"},
		}))(t)
		check(t, f.svc.Sweep(f.ctx))
		lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run.Model == nil || *lease.Run.Model != "gpt-99" {
			t.Fatalf("initial lease = %+v, want test/gpt-99", lease.Run)
		}

		// The owner edits the route without --now, leaving the old lease in flight.
		cur := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
		replacement := []string{"test/test-model"}
		res := unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{RequiredCapabilities: &replacement},
		}))(t)
		equal(t, "steer applied", res.Outcome, steer.Applied)

		// The old lease reports unknown_model for gpt-99.
		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: string(plugin.ErrorUnknownModel), ErrorMessage: "model not found: gpt-99",
		}))(t)

		after := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
		equal(t, "not held on L3", after.WaitingOn, domain.WaitNone)
		view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
		if len(view.Asks) != 0 {
			t.Fatalf("asks = %+v, want none after route was already replaced", view.Asks)
		}

		// Replacement model leases right away.
		next := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !next.Leased || next.Run.Model == nil || *next.Run.Model != "test-model" {
			t.Fatalf("replacement lease = %+v, want test/test-model", next.Run)
		}
	})

	t.Run("cleared back to declared models", func(t *testing.T) {
		d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
			KRID: kr.ID, Owner: owner.ID,
			Intent:               domain.IntentDraft{Title: "Cleared route", Goal: "Run model"},
			RequiredCapabilities: []string{"test/gpt-99"},
		}))(t)
		check(t, f.svc.Sweep(f.ctx))
		lease := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !lease.Leased || lease.Run.Model == nil || *lease.Run.Model != "gpt-99" {
			t.Fatalf("initial lease = %+v, want test/gpt-99", lease.Run)
		}

		cur := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
		var empty []string
		res := unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &cur.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{RequiredCapabilities: &empty},
		}))(t)
		equal(t, "clear steer applied", res.Outcome, steer.Applied)
		f.declareModels(t, "test-model")

		unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, RunReceipt{
			RunID: lease.Run.ID, LeaseEpoch: lease.Run.LeaseEpoch, Outcome: domain.RunFailed,
			ErrorClass: string(plugin.ErrorUnknownModel), ErrorMessage: "model not found: gpt-99",
		}))(t)

		after := unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
		equal(t, "not held on L3", after.WaitingOn, domain.WaitNone)
		if asks := unwrap(f.svc.DossierView(f.ctx, d.ID))(t).Asks; len(asks) != 0 {
			t.Fatalf("asks = %+v, want none after route was cleared", asks)
		}
		next := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID}))(t)
		if !next.Leased || next.Run.Model == nil || *next.Run.Model != "test-model" {
			t.Fatalf("replacement lease after clear = %+v, want test-model", next.Run)
		}
	})
}

func TestCustomRuntimeEffortInModelPersistsThroughProbe(t *testing.T) {
	f := newL3HoldFixture(t)
	node := unwrap(f.svc.RegisterNode(f.ctx, owner, RegisterNodeRequest{
		ID: "node-custom", Owner: owner.ID, TokenHash: domain.SHA256Hex([]byte("node-custom-token")),
		Runtimes: []string{"alice-runtime"},
	}))(t)
	nodeActor := domain.Principal{ID: node.ID, Kind: domain.PrincipalNode}
	lowCost := 0.25
	unwrap(f.svc.ReportProbe(f.ctx, nodeActor, ReportProbeRequest{
		PoolID: "pool-custom", NodeID: node.ID, Runtime: "alice-runtime", Vendor: "google",
		Models: []string{"gemini-2.5-pro"},
		ModelCapabilities: []domain.ModelCapability{{
			Name: "gemini-2.5-pro", Tier: domain.TierHigh, Cost: &lowCost,
			Efforts: []domain.EffortProfile{{Name: "high", Tier: domain.TierHigh, Cost: &lowCost}},
		}},
		EffortInModel: true,
		OK:            true,
	}))(t)

	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Custom runtime", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Meet acceptance"))(t)
	unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{
		KRID: kr.ID, Owner: owner.ID,
		Intent:               domain.IntentDraft{Title: "Custom agy", Goal: "Run named model"},
		RequiredCapabilities: []string{"alice-runtime/gemini-2.5-pro"},
	}))(t)
	check(t, f.svc.Sweep(f.ctx))

	lease := unwrap(f.svc.PullLease(f.ctx, nodeActor, PullLeaseRequest{NodeID: node.ID}))(t)
	if !lease.Leased || !lease.NamedModel || lease.Run.Model == nil || *lease.Run.Model != "gemini-2.5-pro" || lease.Run.Effort != "" {
		t.Fatalf("custom runtime lease = named:%v run:%+v, want named gemini-2.5-pro with empty effort", lease.NamedModel, lease.Run)
	}
}
