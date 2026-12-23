package dispatch

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// severalFleet queues the review of a delivery to two repositories of the same name. Alice's
// node serves both, bob's only repo-1.
func severalFleet(t *testing.T) *choiceFleet {
	t.Helper()
	f := newChoiceFleet(t)
	f.tx.repos["repo-1"] = domain.Repository{ID: "repo-1", Root: "/srv/alice/app"}
	f.tx.repos["repo-2"] = domain.Repository{ID: "repo-2", Root: "/srv/bob/app"}
	f.review("run-1")
	d := f.tx.dossiers["item-run-1"]
	d.RepoTargets = []domain.RepoTarget{{RepoID: "repo-2"}, {RepoID: "repo-1"}}
	f.tx.dossiers[d.ID] = d
	repos, err := json.Marshal([]domain.RepositoryDelivery{
		{RepoID: "repo-2", CommitSHA256: hashHex("two")}, {RepoID: "repo-1", CommitSHA256: hashHex("one")},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.tx.audit = append(f.tx.audit, domain.AuditRow{Kind: domain.EventRunCompleted, DossierID: &d.ID, Detail: domain.EventDetail{
		ArtifactHashes: []domain.Hash{d.Delivery.ArtifactSHA256},
		Changes: []domain.FieldChange{{Field: "repo_deliveries", After: repos},
			{Field: ChangedPathsField, After: []byte(`["1-app/main.go","2-app/main.go"]`)}},
	}})
	f.serve("alice", "repo-1", "repo-2")
	return f
}

func (f *choiceFleet) serve(node domain.ID, repos ...domain.ID) {
	n := f.tx.nodes[node]
	n.Repos = repos
	f.tx.nodes[node] = n
	f.pool("pool-"+node, func(p *domain.PoolSnapshot) { p.AllowedRepos = repos })
}

func TestReviewLeaseOfSeveralRepositories(t *testing.T) {
	f := severalFleet(t)
	f.waits("bob", 0)
	res, err := f.s.Pull(t.Context(), f.tx, PullRequest{NodeID: "alice", Now: f.now})
	if err != nil || !res.Leased || res.Run.Role != domain.RunReviewer {
		t.Fatalf("alice's node got no review: %+v, %v", res, err)
	}
	if want := (map[domain.ID]string{"repo-2": "1-app", "repo-1": "2-app"}); !maps.Equal(res.RepoDirs, want) {
		t.Errorf("directories = %v, want %v", res.RepoDirs, want)
	}
	if want := (map[domain.ID]domain.Hash{"repo-2": hashHex("two"), "repo-1": hashHex("one")}); !maps.Equal(res.DeliverySHA256s, want) {
		t.Errorf("commits = %v, want %v", res.DeliverySHA256s, want)
	}
	if res.ReviewArtifact != hashHex("run-1") {
		t.Errorf("review is bound to %s, want the manifest", res.ReviewArtifact)
	}
	for _, want := range []string{
		"- 1-app: repository repo-2, merge target refs/heads/main\n- 2-app: repository repo-1, merge target refs/heads/main\n",
		"Start every reference to a file with its directory", "- 1-app/main.go\n- 2-app/main.go\n",
	} {
		if !strings.Contains(res.Brief, want) {
			t.Errorf("brief lacks %q:\n%s", want, res.Brief)
		}
	}
	if strings.Contains(res.Brief, "Your worktree is checked out at") {
		t.Errorf("brief describes a single checkout:\n%s", res.Brief)
	}
}

func TestReviewNamesTheMissingRepository(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(*choiceFleet)
		want  string
	}{
		{"each node lacks one", func(f *choiceFleet) { f.serve("alice", "repo-2") },
			RepoWaitPrefix + "alice lacks app (repo-1), bob lacks app (repo-2)"},
		{"only the declaration lacks it", func(f *choiceFleet) {
			f.serve("alice", "repo-1")
			f.pool("pool-alice", func(p *domain.PoolSnapshot) { p.AllowedRepos = []domain.ID{"*"} })
			f.online("bob", false)
		}, RepoWaitPrefix + "alice lacks app (repo-2)"},
		{"another reason", func(f *choiceFleet) {
			n := f.tx.nodes["alice"]
			n.AcceptFrom = []domain.ID{"bob"}
			f.tx.nodes["alice"] = n
		}, string(RejectDeclaration)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := severalFleet(t)
			delete(f.tx.runs, "run-1")
			tc.serve(f)
			res, err := f.s.Enqueue(t.Context(), f.tx, EnqueueRequest{DossierID: "item-run-1", Role: domain.RunReviewer, Now: f.now})
			if err != nil || res.Queued || res.WaitReason != domain.WaitNode || res.Cause != tc.want {
				t.Fatalf("enqueue = %+v, %v, want cause %q", res, err, tc.want)
			}
		})
	}
}
