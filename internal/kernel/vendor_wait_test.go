package kernel

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
	"github.com/teuet/teuet/internal/store"
)

func TestVendorWaitShowsOnItemAndNow(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	pack := domain.PolicyPackPayload{Autonomy: domain.AutonomyPolicy{OtherVendorWaitMinutes: -1}}
	policy := ff.db.tx.genomes[domain.TrackPolicyPack]
	policy.PayloadJSON = string(unwrap(json.Marshal(pack))(t))
	ff.db.tx.genomes[domain.TrackPolicyPack] = policy
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Vendor: "alice", Models: []string{"fake-model"}, OK: true,
		AllowedRepos: []domain.ID{"repo-1"},
	}))(t)

	d := ff.dossier(unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t).ID)
	sha := domain.SHA256Hex([]byte("delivery"))
	d.State, d.WaitingOn = domain.DossierDelivered, domain.WaitNone
	d.Delivery = &domain.Delivery{ArtifactSHA256: sha, IntentRev: d.Intent.Rev, DeliveredAt: ff.clock.at}
	put(&ff.db.tx.dossiers, d.ID, d)
	work := domain.Run{ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunWorker, Runtime: "fake", PoolID: "pool-1",
		IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at, EndedAt: ptr(ff.clock.at), LeaseEpoch: 1, Outcome: ptr(domain.RunSucceeded)}
	put(&ff.db.tx.runs, work.ID, work)
	link := domain.ArtifactLink{ID: ff.ids.NewID(), ArtifactSHA256: sha, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: &work.ID, LinkedAt: ff.clock.at}
	ff.db.tx.links = append(ff.db.tx.links, link)
	review := domain.Run{ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunReviewer, IntentRev: d.Intent.Rev, QueuedAt: ff.clock.at.Add(-time.Hour)}
	put(&ff.db.tx.runs, review.ID, review)

	waits := func() map[string]*domain.DossierWait {
		out := map[string]*domain.DossierWait{"item": unwrap(ff.svc.DossierView(ctx, d.ID))(t).Wait}
		for _, w := range *unwrap(ff.svc.Now(ctx, owner.ID))(t).Waiting.Value {
			if w.DossierID == d.ID {
				out["now"] = &w
			}
		}
		return out
	}
	const reason = dispatch.VendorBlockPrefix + "alice"
	got := waits()
	for _, view := range []string{"item", "now"} {
		w := got[view]
		if w == nil || w.WaitingOn != domain.WaitNode || w.Detail == nil || !strings.HasPrefix(w.Detail.Token, reason) {
			t.Fatalf("%s wait = %+v", view, w)
		}
	}

	review.EndedAt = ptr(ff.clock.at)
	put(&ff.db.tx.runs, review.ID, review)
	for view, w := range waits() {
		if w == nil || w.Detail == nil || !strings.HasPrefix(w.Detail.Token, reason) {
			t.Fatalf("%s wait after the review ended = %+v", view, w)
		}
	}
}

func TestCapabilityWaitNamesWhatNoNodeOffers(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
		PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-model"}, OK: true,
		AllowedRepos: []domain.ID{"repo-1"},
	}))(t)
	node := ff.db.tx.nodes[ff.node.ID]
	node.Capabilities = []string{"browser"}
	put(&ff.db.tx.nodes, node.ID, node)
	draft := ff.draft()
	draft.RequiredCapabilities = []string{"browser", "fake", "gpu", "not:other"}
	d := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	check(t, ff.svc.Sweep(ctx))

	const want = dispatch.RoutingBlockPrefix + "write because routing rules gpu exclude fake on "
	if w := unwrap(ff.svc.DossierView(ctx, d.ID))(t).Wait; w == nil || w.WaitingOn != domain.WaitNode || w.Detail == nil || !strings.HasPrefix(w.Detail.Token, want) {
		t.Errorf("item wait = %+v", w)
	}
	waits := *unwrap(ff.svc.Now(ctx, owner.ID))(t).Waiting.Value
	if len(waits) != 1 || waits[0].Detail == nil || !strings.HasPrefix(waits[0].Detail.Token, want) {
		t.Errorf("now waits = %+v", waits)
	}
}

// An item that waited before the node joined keeps its recorded reason, so both orders are read.
func TestWaitSaysThatNoNodeOffersAModel(t *testing.T) {
	ff := newFleetFixture(t)
	ff.svc.(*service).cfg.Dispatch = dispatch.New(ff.ids)
	ctx := t.Context()
	report := func(models ...string) {
		t.Helper()
		unwrap(ff.svc.ReportProbe(ctx, ff.nodeAct, ReportProbeRequest{
			PoolID: "pool-1", NodeID: ff.node.ID, Runtime: "fake", Models: models, OK: true, AllowedRepos: []domain.ID{"repo-1"},
		}))(t)
	}
	create := func() domain.ID {
		t.Helper()
		id := unwrap(ff.svc.CreateDossier(ctx, owner, ff.draft()))(t).ID
		check(t, ff.svc.Sweep(ctx))
		return id
	}
	before := create()
	report()
	after := create()
	for name, id := range map[string]domain.ID{"before": before, "after": after} {
		if w := unwrap(ff.svc.DossierView(ctx, id))(t).Wait; w == nil || w.Detail == nil || w.Detail.Token != NoModelWait {
			t.Errorf("wait of the item created %s the pool = %+v", name, w)
		}
	}
	report("fake-model")
	check(t, ff.svc.Sweep(ctx))
	if w := unwrap(ff.svc.DossierView(ctx, after))(t).Wait; w == nil || w.Until == nil || w.WaitingOn != domain.WaitNone {
		t.Errorf("model is offered but the item still needs a lease: %+v", w)
	}
}

func TestVendorWaitFollowsAutonomy(t *testing.T) {
	f := newL3HoldFixture(t)
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
		NodeID: f.node.ID, PoolID: "pool", Runtime: "test", Vendor: "alice", OK: true, Models: []string{"test-model"},
	}))(t)
	o := unwrap(f.svc.CreateObjective(f.ctx, owner, "Ship the fixture", 1))(t)
	kr := unwrap(f.svc.CreateKeyResult(f.ctx, owner, o.ID, "Meet acceptance"))(t)
	d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{KRID: kr.ID, Owner: owner.ID, Intent: domain.IntentDraft{
		Goal: "Ship the change", Acceptance: []domain.Check{{ID: "suite", Kind: domain.CheckProbe, Spec: "true", Required: true}},
	}}))(t)
	pull := func(role domain.RunRole) *domain.Run {
		t.Helper()
		check(t, f.svc.Sweep(f.ctx))
		return unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, unwrap(f.svc.Dossier(f.ctx, d.ID))(t), role)))(t).Run
	}
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, *pull(domain.RunWorker), "result")))(t)
	d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
	req := probeReceipt(*pull(domain.RunVerifier), d, domain.VerificationPass)
	req.Probes[0].CheckID = "suite"
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, req))(t)

	const reason = dispatch.VendorBlockPrefix + "alice"
	held := func() bool {
		t.Helper()
		wait := unwrap(f.svc.DossierView(f.ctx, d.ID))(t).Wait
		return wait != nil && wait.Detail != nil && strings.HasPrefix(wait.Detail.Token, reason)
	}
	row := func() domain.BoardCell {
		t.Helper()
		return unwrap(f.svc.BoardView(f.ctx, owner.ID))(t).Lanes[0].KeyResults[0].Rows[0]
	}
	step := func(stage domain.PipelineStage) domain.PipelineStep {
		t.Helper()
		steps := row().Pipeline
		return steps[slices.IndexFunc(steps, func(s domain.PipelineStep) bool { return s.Stage == stage })]
	}
	set := func(minutes int) {
		t.Helper()
		unwrap(f.svc.SetAutonomy(f.ctx, owner, domain.AutonomyPolicy{OtherVendorWaitMinutes: minutes}))(t)
	}
	equal(t, "held by default", held(), false)
	equal(t, "vendor on the review step by default", step(domain.StageReview).OtherVendorThan, "")
	set(-1)
	f.write(t, func(c command) error {
		audit := domain.Run{ID: "audit", DossierID: &d.ID, Role: domain.RunAuditor, IntentRev: d.Intent.Rev, QueuedAt: c.at}
		return c.tx.InsertRun(c.ctx, audit, c.event(domain.EventRunQueued, domain.EntityRun, audit.ID, &d.ID))
	})
	equal(t, "held without end", held(), true)
	for _, stage := range []domain.PipelineStage{domain.StageReview, domain.StageAudit} {
		got := step(stage)
		equal(t, string(stage)+" status", got.Status, domain.PipelinePending)
		equal(t, string(stage)+" vendor", got.OtherVendorThan, "alice")
	}
	equal(t, "verify status beside the held review", step(domain.StageVerify).Status, domain.PipelinePassed)
	equal(t, "headline while held", row().Headline.Stage, domain.StageReview)
	if run := pull(domain.RunReviewer); run != nil {
		t.Fatalf("the author's vendor was offered the review: %+v", run)
	}
	clock := f.svc.(*service).clock.(*manualClock)
	clock.at = clock.at.Add(20 * time.Minute)
	check(t, f.svc.Sweep(f.ctx))
	rows := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAlertOpened}}))(t)
	var routingAlerts int
	for _, row := range rows {
		switch row.Detail.ReasonCode {
		case "dispatch_stall:reviewer":
			t.Fatal("the held review also raised a dispatch stall")
		case "ready_unrunnable:routing:" + string(d.ID):
			routingAlerts++
		}
	}
	equal(t, "one alert for the held review", routingAlerts, 1)

	set(0)
	equal(t, "held after the reset", held(), false)
	equal(t, "headline after the reset", row().Headline.Stage, domain.StageReview)
	if pull(domain.RunReviewer) == nil {
		t.Fatal("the queued review was not offered after the reset")
	}
	equal(t, "vendor once the review runs", step(domain.StageReview).OtherVendorThan, "")
}

func TestHeadlinePrefersHeldStage(t *testing.T) {
	const passed, pending, running = domain.PipelinePassed, domain.PipelinePending, domain.PipelineRunning
	for name, tc := range map[string]struct {
		state                domain.DossierState
		work, verify, review domain.PipelineStatus
		reviewNot, auditNot  string
		want                 domain.PipelineStage
	}{
		"held review behind a queued check":  {domain.DossierDelivered, passed, pending, pending, "alice", "alice", domain.StageReview},
		"held audit behind a queued check":   {domain.DossierDelivered, passed, pending, passed, "", "alice", domain.StageAudit},
		"held audit behind a queued review":  {domain.DossierDelivered, passed, passed, pending, "", "alice", domain.StageReview},
		"held review beside a running check": {domain.DossierDelivered, passed, running, pending, "alice", "", domain.StageVerify},
		"nothing held":                       {domain.DossierDelivered, passed, pending, pending, "", "", domain.StageVerify},
		"held audit of an item to rework":    {domain.DossierOpen, pending, passed, passed, "", "alice", domain.StageWork},
	} {
		steps := []domain.PipelineStep{
			{Stage: domain.StageWork, Status: tc.work},
			{Stage: domain.StageVerify, Status: tc.verify},
			{Stage: domain.StageReview, Status: tc.review, OtherVendorThan: tc.reviewNot},
			{Stage: domain.StageAudit, Status: pending, OtherVendorThan: tc.auditNot},
			{Stage: domain.StageConfirm, Status: pending},
		}
		equal(t, name, headline(tc.state, steps, domain.WaitNone, nil, nil, nil).Stage, tc.want)
	}
}

func TestWindowsOnlyRepositoryWaitBeforeDispatch(t *testing.T) {
	ff := newFleetFixture(t)
	ctx := t.Context()
	node := ff.node
	node.Capabilities = []string{"git", "windows"}
	put(&ff.db.tx.nodes, node.ID, node)
	draft := ff.repoDraft()
	draft.RequiredCapabilities = []string{"git"}
	item := unwrap(ff.svc.CreateDossier(ctx, owner, draft))(t)
	wait := func() *domain.DossierWait { return unwrap(ff.svc.DossierView(ctx, item.ID))(t).Wait }
	want := "Only Windows nodes have this repository (repo-1) for the owner of this item, so add --capability windows with `teuet route " +
		string(item.ID) + " -- 'git' windows`."
	if got := wait(); got == nil || got.Detail == nil || got.Detail.Token != want {
		t.Fatalf("initial item wait = %+v, want %q", got, want)
	}
	other := unwrap(ff.svc.RegisterNode(ctx, owner, RegisterNodeRequest{
		ID: "node-other", TokenHash: domain.SHA256Hex([]byte("other-node-token")),
		Capabilities: []string{"git"}, Repos: []domain.ID{"repo-2"}, Runtimes: []string{"fake"},
	}))(t)
	if got := wait(); got == nil || got.Detail == nil || got.Detail.Token != want {
		t.Fatalf("item wait with another repository = %+v, want %q", got, want)
	}
	other.Repos = []domain.ID{"repo-1"}
	private := other
	private.Owner, private.AcceptFrom, private.QuotaSharing = "alice", []domain.ID{"alice"}, domain.QuotaOwnOnly
	put(&ff.db.tx.nodes, private.ID, private)
	if got := wait(); got == nil || got.Detail == nil || got.Detail.Token != want {
		t.Fatalf("item wait with a node that refuses its owner = %+v, want %q", got, want)
	}
	put(&ff.db.tx.nodes, other.ID, other)
	view := unwrap(ff.svc.DossierView(ctx, item.ID))(t)
	equal(t, "rounds before scheduling", len(view.Runs), 0)
	deadline := view.Dossier.LastEventAt.Add(time.Hour)
	if got := view.Wait; got == nil || got.WaitingOn != domain.WaitNone || got.Detail == nil ||
		got.Detail.Token != "waiting for the scheduler to start the next round" || got.Until == nil || !got.Until.Equal(deadline) {
		t.Fatalf("expected a scheduler wait until %s with another node serving the repository, got %+v", deadline, got)
	}
	check(t, ff.svc.RetireNode(ctx, owner, RetireNodeRequest{NodeID: other.ID, Reason: "Retire the other builder"}))
	if got := wait(); got == nil || got.Detail == nil || got.Detail.Token != want {
		t.Fatalf("item wait after the other builder retired = %+v, want %q", got, want)
	}
}

func TestRoutingBlockOnUnqueuedReviewClearsWhenRoutingChanges(t *testing.T) {
	f := newL3HoldFixture(t)
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
		NodeID: f.node.ID, PoolID: "pool", Runtime: "test", Vendor: "alice", OK: true, Models: []string{"test-model"},
	}))(t)
	d := unwrap(f.svc.CreateDossier(f.ctx, owner, domain.DossierDraft{Owner: owner.ID, Intent: domain.IntentDraft{Goal: "Ship a report"}}))(t)
	check(t, f.svc.Sweep(f.ctx))
	pull := unwrap(f.svc.PullLease(f.ctx, f.nodeActor, acceptancePull(f.node.ID, d, domain.RunWorker)))(t)
	if pull.Run == nil {
		t.Fatal("no worker leased")
	}
	revise := func(caps ...string) {
		t.Helper()
		d = unwrap(f.svc.Dossier(f.ctx, d.ID))(t)
		unwrap(f.svc.ApplySteer(f.ctx, owner, steer.Request{
			DossierID: d.ID, BaseRev: &d.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
			Payload: domain.SteerPayload{RequiredCapabilities: &caps},
		}))(t)
	}
	revise("not:test")
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, *pull.Run, "report")))(t)

	view := unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil || !strings.Contains(view.Wait.Detail.Token, "candidate to review because routing rules not:test exclude test on ") {
		t.Fatalf("review wait = %+v", view.Wait)
	}
	reason := view.Wait.Detail.Token
	equal(t, "review never queued", slices.ContainsFunc(view.Runs, func(run domain.Run) bool {
		return run.Role == domain.RunReviewer
	}), false)
	check(t, f.svc.Sweep(f.ctx))
	check(t, f.svc.Sweep(f.ctx))
	brief := unwrap(f.svc.L3Brief(f.ctx, owner, owner.ID))(t)
	var reasons []string
	for _, line := range brief.Waiting {
		if line.DossierID == d.ID {
			reasons = append(reasons, line.Reason)
		}
	}
	equal(t, "one brief line", len(reasons), 1)
	equal(t, "brief reason", reasons[0], reason)
	rows := unwrap(f.svc.Audit(f.ctx, store.AuditFilter{Kinds: []domain.EventKind{domain.EventAlertOpened}}))(t)
	count := 0
	for _, row := range rows {
		if strings.Contains(string(row.Detail.ReasonCode), "ready_unrunnable") {
			count++
		}
	}
	equal(t, "one ready-unrunnable alert", count, 1)
	revise()
	view = unwrap(f.svc.DossierView(f.ctx, d.ID))(t)
	equal(t, "routing warnings cleared", len(view.RoutingWarnings), 0)
}
