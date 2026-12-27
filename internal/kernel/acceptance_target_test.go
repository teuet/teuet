package kernel

import (
	"errors"
	"testing"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
)

func acceptancePull(node domain.ID, d domain.Dossier, role domain.RunRole) PullLeaseRequest {
	req := PullLeaseRequest{NodeID: node}
	if role == domain.RunReviewer || role == domain.RunVerifier {
		req.Target = &dispatch.AcceptanceTarget{Role: role, DossierID: d.ID, IntentRev: d.Intent.Rev, ArtifactSHA256: d.Delivery.ArtifactSHA256}
	}
	return req
}

func TestPullAcceptanceTarget(t *testing.T) {
	ff, d, first := reviewFixture(t, domain.ComplexityM, 250)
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
	ff.observeCommit(d, next)
	equal(t, "same intent", ff.dossier(d.ID).Intent.Rev, target.IntentRev)
	miss(target, false)
	target.Role = domain.RunReviewer
	miss(target, false)
	passReviewProbe(t, ff, next.SHA256)
	target.ArtifactSHA256 = next.SHA256
	res := unwrap(ff.svc.PullLease(t.Context(), ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID, Target: &target}))(t)
	if !res.Leased || res.Run.Role != target.Role || res.ReviewArtifact != next.SHA256 {
		t.Fatal("fresh review not pinned to replacement")
	}
	miss(target, false)
}

func TestReviewWaitNamesMissingRepository(t *testing.T) {
	ff, d, commit := reviewFixture(t, domain.ComplexityM, 250)
	ctx := t.Context()
	ff.db.tx.repositories = append(ff.db.tx.repositories, domain.Repository{ID: "repo-2", Root: "/srv/bob/web"})
	d.RepoTargets = append(d.RepoTargets, domain.RepoTarget{RepoID: "repo-2"})
	put(&ff.db.tx.dossiers, d.ID, d)

	pull := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, PullLeaseRequest{NodeID: ff.node.ID}))(t)
	equal(t, "a node that serves one repository gets no run", pull.Leased, false)
	check(t, ff.svc.Sweep(ctx))
	view := unwrap(ff.svc.DossierView(ctx, d.ID))(t)
	want := dispatch.RepoWaitPrefix + string(ff.node.ID) + " lacks web (repo-2)"
	if view.Wait == nil || view.Wait.Detail == nil || view.Wait.Detail.Token != want {
		t.Fatalf("wait = %+v, want %q", view.Wait, want)
	}

	node := ff.node
	node.Repos = append(node.Repos, "repo-2")
	put(&ff.db.tx.nodes, node.ID, node)
	for id, pool := range ff.db.tx.pools {
		pool.AllowedRepos = node.Repos
		ff.db.tx.pools[id] = pool
	}
	check(t, ff.svc.Sweep(ctx))
	passReviewProbe(t, ff, commit.SHA256)
	res := unwrap(ff.svc.PullLease(ctx, ff.nodeAct, acceptancePull(ff.node.ID, d, domain.RunReviewer)))(t)
	equal(t, "a node that serves both gets the review", res.Leased, true)
	equal(t, "directories of the review", len(res.RepoDirs), 2)
	equal(t, "second directory", res.RepoDirs["repo-2"], "2-web")
}
