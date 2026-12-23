package kernel

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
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
		IntentRev: d.Intent.Rev, StartedAt: ff.clock.at, EndedAt: ptr(ff.clock.at), LeaseEpoch: 1, Outcome: ptr(domain.RunSucceeded)}
	put(&ff.db.tx.runs, work.ID, work)
	link := domain.ArtifactLink{ID: ff.ids.NewID(), ArtifactSHA256: sha, DossierID: d.ID, IntentRev: d.Intent.Rev, RunID: &work.ID, LinkedAt: ff.clock.at}
	ff.db.tx.links = append(ff.db.tx.links, link)
	review := domain.Run{ID: ff.ids.NewID(), DossierID: &d.ID, Role: domain.RunReviewer, IntentRev: d.Intent.Rev, StartedAt: ff.clock.at.Add(-time.Hour)}
	put(&ff.db.tx.runs, review.ID, review)

	waits := func() map[string]*domain.DossierWait {
		out := map[string]*domain.DossierWait{"item": unwrap(ff.svc.DossierView(ctx, d.ID))(t).Wait}
		for _, w := range *unwrap(ff.svc.Now(ctx))(t).Waiting.Value {
			if w.DossierID == d.ID {
				out["now"] = &w
			}
		}
		return out
	}
	got := waits()
	for _, view := range []string{"item", "now"} {
		w := got[view]
		if w == nil || w.WaitingOn != domain.WaitNode || w.Detail == nil || w.Detail.Token != "waiting for a reviewer of another vendor than alice" {
			t.Fatalf("%s wait = %+v", view, w)
		}
	}

	review.EndedAt = ptr(ff.clock.at)
	put(&ff.db.tx.runs, review.ID, review)
	for view, w := range waits() {
		if w == nil || w.Detail == nil || w.Detail.Token != acceptanceReview {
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

	const want = CapabilityWaitPrefix + "gpu"
	if w := unwrap(ff.svc.DossierView(ctx, d.ID))(t).Wait; w == nil || w.WaitingOn != domain.WaitNode || w.Detail == nil || w.Detail.Token != want {
		t.Errorf("item wait = %+v", w)
	}
	waits := *unwrap(ff.svc.Now(ctx))(t).Waiting.Value
	if len(waits) != 1 || waits[0].Detail == nil || waits[0].Detail.Token != want {
		t.Errorf("now waits = %+v", waits)
	}
}

func TestVendorWaitFollowsAutonomy(t *testing.T) {
	f := newL3HoldFixture(t)
	unwrap(f.svc.ReportProbe(f.ctx, f.nodeActor, ReportProbeRequest{
		NodeID: f.node.ID, PoolID: "pool", Runtime: "test", Vendor: "alice", OK: true, Models: []string{"test-model"},
	}))(t)
	d := f.createDossier(t)
	pull := func(role domain.RunRole) *domain.Run {
		t.Helper()
		check(t, f.svc.Sweep(f.ctx))
		return unwrap(f.svc.PullLease(f.ctx, f.nodeActor, PullLeaseRequest{NodeID: f.node.ID, OnlyRoles: []domain.RunRole{role}}))(t).Run
	}
	unwrap(f.svc.RecordReceipt(f.ctx, f.nodeActor, bundleReceipt(t, *pull(domain.RunWorker), "result")))(t)

	const reason = dispatch.VendorWaitPrefix + "alice"
	held := func() bool {
		t.Helper()
		wait := unwrap(f.svc.DossierView(f.ctx, d.ID))(t).Wait
		return wait != nil && wait.Detail != nil && wait.Detail.Token == reason
	}
	set := func(minutes int) {
		t.Helper()
		unwrap(f.svc.SetAutonomy(f.ctx, owner, domain.AutonomyPolicy{OtherVendorWaitMinutes: minutes}))(t)
	}
	equal(t, "held by default", held(), false)
	set(-1)
	equal(t, "held without end", held(), true)
	if run := pull(domain.RunReviewer); run != nil {
		t.Fatalf("the author's vendor was offered the review: %+v", run)
	}
	set(0)
	equal(t, "held after the reset", held(), false)
	if pull(domain.RunReviewer) == nil {
		t.Fatal("the queued review was not offered after the reset")
	}
}
