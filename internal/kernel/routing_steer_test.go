package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// A routing-only steer keeps the intent revision, the delivery and its evidence, and moves a
// leased review off the excluded runtime.
func TestRoutingSteerKeepsTheDelivery(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	node := ff.node
	node.Runtimes = append(node.Runtimes, "other")
	put(&ff.db.tx.nodes, node.ID, node)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "other-pool", NodeID: node.ID, Runtime: "other", Models: []string{"other-mid"}, AllowedRepos: []domain.ID{"repo-1"},
		OK: true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)

	reviewer := func() (queued, ended []domain.Run) {
		for _, run := range unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t) {
			if run.Role != domain.RunReviewer {
				continue
			}
			if run.EndedAt == nil {
				queued = append(queued, run)
			} else {
				ended = append(ended, run)
			}
		}
		return queued, ended
	}
	pull := func() domain.Run {
		t.Helper()
		lease := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: node.ID, OnlyRoles: []domain.RunRole{domain.RunReviewer}}))(t)
		if !lease.Leased {
			t.Fatal("no review was leased")
		}
		return *lease.Run
	}
	leased := pull()
	equal(t, "first review runtime", leased.Runtime, "other")
	before, _ := reviewer()

	caps := []string{"not:other"}
	result := ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{RequiredCapabilities: &caps})
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := ff.dossier(d.ID)
	equal(t, "intent revision kept", after.Intent.Rev, d.Intent.Rev)
	equal(t, "delivery kept", after.Delivery.ArtifactSHA256, commit.SHA256)
	equal(t, "state kept", after.State, d.State)
	equal(t, "routing stored", after.RequiredCapabilities[0], "not:other")
	queued, ended := reviewer()
	if len(queued) != 1 || queued[0].LeaseEpoch != 0 || queued[0].IntentRev != d.Intent.Rev {
		t.Fatalf("queued reviewers = %+v, want one replacement", queued)
	}
	if len(ended) != 1 || ended[0].ID != before[0].ID {
		t.Fatalf("cancelled reviewers = %+v, want the first", ended)
	}
	equal(t, "replacement runtime", pull().Runtime, "fake")

	// The same steer again changes nothing and is refused; a contradiction is refused up front.
	bad := []string{"fake", "not:fake"}
	if _, err := ff.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &after.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &bad},
	}); err == nil {
		t.Fatal("contradicting routing accepted")
	}
}

// Raising the minimum tier alone replaces a leased worker run below it, keeps its
// lowest-effort request, leaves queued runs alone, and keeps the intent revision and
// delivery.
func TestRoutingSteerReplacesRunsBelowMinTier(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "strong-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-strong"}, AllowedRepos: []domain.ID{"repo-1"},
		ModelCapabilities: []domain.ModelCapability{{Name: "fake-strong", Tier: domain.TierStrong}},
		OK:                true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	queued := func(role domain.RunRole) (out []domain.Run) {
		for _, run := range unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t) {
			if run.Role == role && run.EndedAt == nil {
				out = append(out, run)
			}
		}
		return out
	}
	beforeRev := queued(domain.RunReviewer)
	if len(beforeRev) != 1 {
		t.Fatalf("queued reviewers = %+v, want one", beforeRev)
	}

	// Raising min_model_tier must leave the queued reviewer untouched (worker-only floor).
	result := ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{MinModelTier: ptr(domain.TierHigh)})
	equal(t, "outcome", result.Outcome, steer.Applied)
	afterRev := queued(domain.RunReviewer)
	if len(afterRev) != 1 || afterRev[0].ID != beforeRev[0].ID {
		t.Fatalf("queued reviewers = %+v, want original run %s", afterRev, beforeRev[0].ID)
	}

	// Raising min_model_tier above a leased worker replaces it and preserves LowestEffort.
	d = ff.dossier(d.ID)
	d.State = domain.DossierRunning
	put(&ff.db.tx.dossiers, d.ID, d)
	worker := beforeRev[0]
	worker.Role = domain.RunWorker
	worker.LowestEffort = true
	worker.LeaseEpoch, worker.NodeID, worker.Runtime, worker.ModelTier = 1, ff.node.ID, "fake", ptr(string(domain.TierMid))
	put(&ff.db.tx.runs, worker.ID, worker)

	result = ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{MinModelTier: ptr(domain.TierStrong)})
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := ff.dossier(d.ID)
	equal(t, "intent revision kept", after.Intent.Rev, d.Intent.Rev)
	equal(t, "delivery kept", after.Delivery.ArtifactSHA256, commit.SHA256)
	now := queued(domain.RunWorker)
	if len(now) != 1 || now[0].ID == worker.ID || now[0].LeaseEpoch != 0 {
		t.Fatalf("queued workers = %+v, want one replacement", now)
	}
	if !now[0].LowestEffort {
		t.Fatal("replacement lost the lowest-effort request")
	}
}
