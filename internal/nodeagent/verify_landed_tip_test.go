package nodeagent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// A repeated check runs on the branch tip only if that is a later commit with the landing in it.
// The scoped check still covers the packages of the delivery alone.
func TestLandedCheckRunsOnLaterTip(t *testing.T) {
	for _, name := range []string{"later tip", "tip is the landing", "tip without the landing"} {
		t.Run(name, func(t *testing.T) {
			root := testRepository(t)
			base := commitFiles(t, root, testGit(t, root, "rev-parse", "HEAD"), "go.mod=module example.invalid/m\n\ngo 1.24\n",
				"a/a.go=package a\n", "b/b.go=package b\n")
			delivered := commitFiles(t, root, base, "a/a.go=package a\n\nvar A = 1\n")
			tip, want := commitFiles(t, root, delivered, "b/b.go=package b\n\nvar B = 1\n"), delivered
			switch name {
			case "later tip":
				want = tip
			case "tip is the landing":
				tip = delivered
			case "tip without the landing":
				tip = commitFiles(t, root, base, "b/b.go=package b\n\nvar B = 1\n")
			}
			testGit(t, root, "reset", "--hard", tip)
			casRoot := t.TempDir()
			delivery, err := plugin.PutCommit(casRoot, delivered)
			if err != nil {
				t.Fatal(err)
			}
			brief, err := json.Marshal(verifyBriefPayload{
				RepoID: "repo", DeliverySHA256: delivery.SHA256, CommitSHA256: delivery.SHA256, BaseRef: "refs/heads/main",
				Bases: map[domain.ID]string{"repo": base}, Landed: map[domain.ID]string{"repo": delivered},
				Checks: []domain.Check{{ID: domain.ScopedCheckID, Kind: domain.CheckProbe, Spec: domain.ScopedCheckSpec, Required: true}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var specs []string
			node := New(Config{CASRoot: casRoot, RepoRoots: map[domain.ID]string{"repo": root}}, nil, nil, NewGitWorktreeManager(t.TempDir()), nil,
				verifyFunc(func(_ context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
					specs = append(specs, req.Check.Spec)
					if head := testGit(t, req.Worktree, "rev-parse", "HEAD"); head != want || req.Commit != want || req.BaseOID != base {
						t.Errorf("checked %s as %s against %s, want %s against %s", head, req.Commit, req.BaseOID, want, base)
					}
					if req.Fresh != (want != delivered) {
						t.Errorf("fresh = %t on %s", req.Fresh, name)
					}
					return plugin.VerifyResult{Result: domain.VerificationPass}, nil
				}), fixedClock{baseTime}).(*agent)
			item := domain.ID("item")
			got := node.verifyDelivery(merge.WithTempDir(t.Context(), t.TempDir()),
				domain.Run{ID: "run", Role: domain.RunVerifier, DossierID: &item}, string(brief), nil, nil)
			if len(got.Probes) != 1 || got.Probes[0].TestedCommit != want {
				t.Fatalf("receipt = %+v, want one check on %s", got, want)
			}
			if strings.Join(specs, "; ") != "go test example.invalid/m/a" {
				t.Fatalf("commands = %q, want the package of the delivery", specs)
			}
		})
	}
}

// Over several repositories each one is read at its own later tip.
func TestLandedChecksOfSeveralRepositories(t *testing.T) {
	casRoot := t.TempDir()
	payload := verifyBriefPayload{Deliveries: map[domain.ID]domain.Hash{}, BaseRefs: map[domain.ID]string{}, Landed: map[domain.ID]string{},
		Checks: []domain.Check{{ID: "probe", Kind: domain.CheckProbe, Spec: "true", Required: true}}}
	roots, want := map[domain.ID]string{}, map[domain.ID]string{}
	for _, id := range []domain.ID{"moved", "still"} {
		root := testRepository(t)
		delivered := commitFiles(t, root, testGit(t, root, "rev-parse", "HEAD"), "a.txt=delivered\n")
		roots[id], want[id], payload.BaseRefs[id], payload.Landed[id] = root, delivered, "refs/heads/main", delivered
		if id == "moved" {
			want[id] = commitFiles(t, root, delivered, "b.txt=later\n")
		}
		testGit(t, root, "reset", "--hard", want[id])
		commit, err := plugin.PutCommit(casRoot, delivered)
		if err != nil {
			t.Fatal(err)
		}
		payload.Deliveries[id] = commit.SHA256
	}
	payload.DeliverySHA256 = payload.Deliveries["moved"]
	brief, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	node := New(Config{CASRoot: casRoot, RepoRoots: roots}, nil, nil, NewGitWorktreeManager(t.TempDir()), nil,
		verifyFunc(func(_ context.Context, req plugin.VerifyRequest) (plugin.VerifyResult, error) {
			if named := want["moved"] + " in moved " + want["still"] + " in still"; req.Commit != named {
				t.Errorf("evidence names %q, want %q", req.Commit, named)
			}
			return plugin.VerifyResult{Result: domain.VerificationPass}, nil
		}), fixedClock{baseTime}).(*agent)
	item := domain.ID("item")
	got := node.verifyDelivery(merge.WithTempDir(t.Context(), t.TempDir()),
		domain.Run{ID: "run", Role: domain.RunVerifier, DossierID: &item}, string(brief), nil, nil)
	if len(got.Probes) != 1 || got.Probes[0].Result != domain.VerificationPass {
		t.Fatalf("receipt = %+v, want one pass", got)
	}
}
