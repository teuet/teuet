package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/steer"
)

// A routing-only steer keeps the intent revision, the delivery and its evidence, and moves a
// queued review off the excluded runtime.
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
	before, _ := reviewer()
	if len(before) != 1 || before[0].Runtime != "fake" {
		t.Fatalf("queued reviewers = %+v, want one on fake", before)
	}

	caps := []string{"not:fake"}
	result := ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{RequiredCapabilities: &caps})
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := ff.dossier(d.ID)
	equal(t, "intent revision kept", after.Intent.Rev, d.Intent.Rev)
	equal(t, "delivery kept", after.Delivery.ArtifactSHA256, commit.SHA256)
	equal(t, "state kept", after.State, d.State)
	equal(t, "routing stored", after.RequiredCapabilities[0], "not:fake")
	queued, ended := reviewer()
	if len(queued) != 1 || queued[0].Runtime != "other" || queued[0].IntentRev != d.Intent.Rev {
		t.Fatalf("queued reviewers = %+v, want one on other", queued)
	}
	if len(ended) != 1 || ended[0].ID != before[0].ID {
		t.Fatalf("cancelled reviewers = %+v, want the first", ended)
	}

	// The same steer again changes nothing and is refused; a contradiction is refused up front.
	bad := []string{"fake", "not:fake"}
	if _, err := ff.svc.ApplySteer(t.Context(), owner, steer.Request{
		DossierID: d.ID, BaseRev: &after.Rev, Kind: domain.SteerStateMutating, Scope: domain.SteerGoalAcceptance,
		Payload: domain.SteerPayload{RequiredCapabilities: &bad},
	}); err == nil {
		t.Fatal("contradicting routing accepted")
	}
}

// Raising the minimum tier alone replaces a queued run below it, keeps its lowest-effort
// request, and leaves the intent revision and the delivery alone.
func TestRoutingSteerReplacesRunsBelowMinTier(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	unwrap(ff.svc.ReportProbe(t.Context(), ff.nodeAct, ReportProbeRequest{
		PoolID: "strong-pool", NodeID: ff.node.ID, Runtime: "fake", Models: []string{"fake-strong"}, AllowedRepos: []domain.ID{"repo-1"},
		ModelCapabilities: []domain.ModelCapability{{Name: "fake-strong", Tier: domain.TierStrong}},
		OK:                true, RemainingUnits: ptr(8), CapacityUnits: ptr(10),
	}))(t)
	queued := func() (out []domain.Run) {
		for _, run := range unwrap(ff.db.tx.Runs(t.Context(), &d.ID))(t) {
			if run.Role == domain.RunReviewer && run.EndedAt == nil {
				out = append(out, run)
			}
		}
		return out
	}
	before := queued()
	if len(before) != 1 || before[0].ModelTier == nil || *before[0].ModelTier != string(domain.TierMid) {
		t.Fatalf("queued reviewers = %+v, want one mid run", before)
	}
	row := before[0]
	row.LowestEffort = true
	put(&ff.db.tx.runs, row.ID, row)

	result := ff.steer(d, domain.SteerGoalAcceptance, domain.SteerPayload{MinModelTier: ptr(domain.TierStrong)})
	equal(t, "outcome", result.Outcome, steer.Applied)

	after := ff.dossier(d.ID)
	equal(t, "intent revision kept", after.Intent.Rev, d.Intent.Rev)
	equal(t, "delivery kept", after.Delivery.ArtifactSHA256, commit.SHA256)
	now := queued()
	if len(now) != 1 || now[0].ID == row.ID || now[0].ModelTier == nil || *now[0].ModelTier != string(domain.TierStrong) {
		t.Fatalf("queued reviewers = %+v, want one strong replacement", now)
	}
	if !now[0].LowestEffort {
		t.Fatal("replacement lost the lowest-effort request")
	}
}
