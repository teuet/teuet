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
	pack := domain.PolicyPackPayload{Thresholds: domain.PolicyThresholds{OtherVendorWaitMinutes: -1}}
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
