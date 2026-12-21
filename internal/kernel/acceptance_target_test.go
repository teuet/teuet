package kernel

import (
	"errors"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

func TestPullAcceptanceTarget(t *testing.T) {
	ff, d, first := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	target := dispatch.AcceptanceTarget{Role: domain.RunVerifier, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: first.SHA256}
	miss := func(want dispatch.AcceptanceTarget, invalid bool) {
		t.Helper()
		before := len(ff.db.tx.events)
		res, err := ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID, Target: &want})
		if (err != nil && !errors.Is(err, ErrInvalid)) || (err != nil) != invalid || res.Leased || res.Run != nil || before != len(ff.db.tx.events) {
			t.Fatalf("unexpected lease, error or mutation: target=%+v granted=%v err=%v", want, res.Leased, err)
		}
	}
	bad := target
	bad.Role = domain.RunMerge
	miss(bad, true)
	bad = target
	bad.ArtifactSHA256 = ""
	miss(bad, true)
	bad = target
	bad.IntentRev++
	miss(bad, false)
	bad = target
	bad.DossierID = "other"
	miss(bad, false)
	next := artifact(domain.ArtifactCommit, "new delivery for same intent")
	ff.claimObservedCommit(d, next)
	equal(t, "same intent", ff.dossier(d.ID).Intent.Rev, target.IntentRev)
	miss(target, false)
	target.Role = domain.RunReviewer
	miss(target, false)
	target.ArtifactSHA256 = next.SHA256
	res := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID, Target: &target}))(t)
	if !res.Leased || res.Run.Role != target.Role || res.ReviewArtifact != next.SHA256 {
		t.Fatal("fresh review not pinned to replacement")
	}
	miss(target, false)
	pullReviewFixtureRole(t, ff, domain.RunVerifier)
}

func TestMultiRepoReviewRefused(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	ctx := t.Context()
	target := dispatch.AcceptanceTarget{
		Role: domain.RunReviewer, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: commit.SHA256,
	}
	req := PullLeaseRequest{NodeID: ff.node.ID, OnlyRoles: []domain.RunRole{domain.RunReviewer}}

	// The delivery already has a queued reviewer. Simulate a same-intent scope
	// correction made before a node pulls the queued work.
	d.RepoTargets = append(d.RepoTargets, domain.RepoTarget{RepoID: "repo-2"})
	put(&ff.db.tx.dossiers, d.ID, d)
	node := ff.node
	node.Repos = append(node.Repos, "repo-2")
	put(&ff.db.tx.nodes, node.ID, node)
	for id, pool := range ff.db.tx.pools {
		pool.AllowedRepos = node.Repos
		ff.db.tx.pools[id] = pool
	}

	ordinary := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, req))(t)
	equal(t, "ordinary reviewer refused", ordinary.Leased, false)
	req.Target = &target
	targeted, err := ff.svc.PullLease(ctx, ff.nodeAct, req)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), dispatch.MultiRepoReviewUnsupported) || targeted.Leased {
		t.Fatalf("targeted reviewer should expose unsupported scope, got leased=%t err=%v", targeted.Leased, err)
	}

	for _, run := range unwrap(ff.db.tx.Runs(ctx, &d.ID))(t) {
		if run.Role == domain.RunReviewer {
			equal(t, "old review never leased", run.LeaseEpoch, int64(0))
		}
	}
	check(t, ff.svc.Sweep(ctx))
	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Token != dispatch.MultiRepoReviewUnsupported {
		t.Fatalf("missing visible unsupported reason: %+v", view.Wait)
	}
	runs := unwrap(ff.db.tx.Runs(ctx, &d.ID))(t)
	reviews := 0
	for _, run := range runs {
		if run.Role == domain.RunReviewer {
			reviews++
			equal(t, "old review settled", run.EndedAt != nil, true)
		}
	}
	equal(t, "only the original reviewer", reviews, 1)

	target.Role = domain.RunVerifier
	req.OnlyRoles = nil
	verifier := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, req))(t)
	if !verifier.Leased || verifier.Run.Role != domain.RunVerifier || len(verifier.RepoIDs) != 2 {
		t.Fatalf("multi-repository verifier should remain available, got %+v", verifier)
	}
	check(t, ff.svc.Sweep(ctx))
	for _, run := range unwrap(ff.db.tx.Runs(ctx, &d.ID))(t) {
		if run.Role == domain.RunReviewer && run.EndedAt == nil {
			t.Fatal("unsupported review retried")
		}
	}

	single, sd, artifact := reviewFixture(t, domain.ComplexityM, domain.WeightStandard, 250)
	control := dispatch.AcceptanceTarget{
		Role: domain.RunReviewer, DossierID: sd.ID, IntentRev: sd.Intent.Rev, ArtifactSHA256: artifact.SHA256,
	}
	positive := unwrap(single.svc.PullLease(ctx, single.nodeAct, PullLeaseRequest{NodeID: single.node.ID, Target: &control}))(t)
	if !positive.Leased || positive.Run.Role != domain.RunReviewer || positive.ReviewArtifact != artifact.SHA256 {
		t.Fatalf("single-repository reviewer should receive the exact delivery, got %+v", positive)
	}
}
