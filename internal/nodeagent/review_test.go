package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestReviewWorkspaceOfSeveralRepositories(t *testing.T) {
	casRoot := t.TempDir()
	roots, heads, bases := map[domain.ID]string{}, map[string]string{}, map[string]string{}
	dirs := map[domain.ID]string{"repo-2": "1-app", "repo-1": "2-app"}
	commits := map[domain.ID]domain.Hash{}
	for id, dir := range dirs {
		repo := testRepository(t)
		bases[dir] = testGit(t, repo, "rev-parse", "HEAD")
		testGit(t, repo, "checkout", "-q", "-b", "fleet/delivery")
		if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package "+dir[2:]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, repo, "add", "main.go")
		testGit(t, repo, "commit", "-m", "delivery for "+dir)
		heads[dir] = testGit(t, repo, "rev-parse", "HEAD")
		testGit(t, repo, "checkout", "-q", "main")
		art, err := plugin.PutCommit(casRoot, heads[dir])
		if err != nil {
			t.Fatal(err)
		}
		roots[id], commits[id] = repo, art.SHA256
	}
	manifest := domain.SHA256Hex([]byte("manifest"))
	const approve = "\nReview-Disposition: approve"

	for _, tc := range []struct {
		name, output string
		roots        map[domain.ID]string
		class        plugin.ErrorClass
		message      string
	}{
		{"approval", "No defect in 2-app/main.go:1." + approve, roots, "", ""},
		{"a path without its directory", "No defect in main.go:1." + approve, roots, plugin.ErrorFailure, "cites no file:line"},
		{"a node that serves one", "", map[domain.ID]string{"repo-1": roots["repo-1"]}, plugin.ErrorEnvironment, "repository repo-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := false
			rt := &fakeRuntime{probeResp: plugin.ProbeResponse{OK: true},
				startHandler: func(_ context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
					started = true
					entries, err := os.ReadDir(req.CWD)
					if err != nil {
						return err
					}
					var names []string
					for _, e := range entries {
						names = append(names, e.Name())
					}
					if !slices.Equal(names, []string{"1-app", "2-app"}) {
						t.Errorf("workspace holds %v", names)
					}
					for dir, head := range heads {
						clone := filepath.Join(req.CWD, dir)
						if got := testGit(t, clone, "rev-parse", "--abbrev-ref", "HEAD") + " " + testGit(t, clone, "rev-parse", "HEAD"); got != "HEAD "+head {
							t.Errorf("%s is at %q, want detached at %s", dir, got, head)
						}
						if got := testGit(t, clone, "rev-parse", "refs/heads/main"); got != bases[dir] {
							t.Errorf("merge target of %s = %s, want %s", dir, got, bases[dir])
						}
						if got := testGit(t, clone, "remote"); got != "" {
							t.Errorf("%s has remote %q", dir, got)
						}
						if line := "- " + dir + ": " + bases[dir] + "\n"; !strings.Contains(req.Prompt, line) {
							t.Errorf("prompt lacks %q:\n%s", line, req.Prompt)
						}
					}
					if err := emit(plugin.Event{Output: tc.output}); err != nil {
						return err
					}
					return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
				}}
			host := &fakeHost{runtimes: map[string]*fakeRuntime{"cmd": rt}, qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}}}
			run := domain.Run{ID: "review-1", DossierID: ptr(domain.ID("item")), Role: domain.RunReviewer, Runtime: "fake", LeaseEpoch: 1}
			client := &fakeKernelClient{pulls: []kernel.PullLeaseResult{{
				Leased: true, Run: &run, Brief: "review", RepoIDs: []domain.ID{"repo-1", "repo-2"}, RepoDirs: dirs,
				BaseRefs:        map[domain.ID]string{"repo-1": "refs/heads/main", "repo-2": "refs/heads/main"},
				DeliverySHA256s: commits, ReviewArtifact: manifest, ChangedPaths: []string{"1-app/main.go", "2-app/main.go"},
			}}}
			ag := New(Config{NodeID: "node", CASRoot: casRoot, RepoRoots: tc.roots, Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd"}}},
				client, host, NewGitWorktreeManager(t.TempDir()), nil, nil, fixedClock{baseTime})
			if err := ag.Qualify(t.Context()); err != nil {
				t.Fatal(err)
			}
			if worked, err := ag.RunOnce(t.Context()); !worked || err != nil {
				t.Fatalf("RunOnce = (%v, %v)", worked, err)
			}
			receipt := client.receipts[0]
			if receipt.ErrorClass != string(tc.class) || !strings.Contains(receipt.ErrorMessage, tc.message) || started != (tc.output != "") {
				t.Fatalf("started = %t, receipt = %+v, want class %q naming %q", started, receipt, tc.class, tc.message)
			}
			if tc.class == "" && (receipt.Review == nil || receipt.Review.ArtifactSHA256 != manifest || receipt.Review.Decision != domain.DecisionApprove) {
				t.Fatalf("review = %+v, want an approval of the manifest", receipt.Review)
			}
		})
	}
}

// TestReviewOfALandedRepository: a merge target that contains the delivery is no base to compare with.
func TestReviewOfALandedRepository(t *testing.T) {
	landed, open := testRepository(t), testRepository(t)
	base := testGit(t, open, "rev-parse", "main")
	var reviews []reviewCheckout
	for dir, root := range map[string]string{"1-app": landed, "2-app": open} {
		oid := commitFiles(t, root, "main", "main.go=package app")
		if root == landed {
			testGit(t, root, "merge", "--ff-only", oid)
		}
		reviews = append(reviews, reviewCheckout{root: root, dir: dir, oid: oid, targetRef: "refs/heads/main", targetOID: testGit(t, root, "rev-parse", "main")})
	}
	a := &agent{worktrees: NewGitWorktreeManager(t.TempDir())}
	_, bases, err := a.prepareReview(t.Context(), domain.Run{ID: "review-1"}, reviews)
	if err != nil || !strings.Contains(bases, "- 1-app: landed: ") || !strings.Contains(bases, "- 2-app: "+base+"\n") {
		t.Fatalf("bases = %q, %v", bases, err)
	}
}

// TestConflictReviewDiffsPatchesNotTrees verifies that a conflict-only review compares the
// approved patch against the new patch so unrelated changes and line shifts from main are excluded.
func TestConflictReviewDiffsPatchesNotTrees(t *testing.T) {
	root := testRepository(t)
	casRoot := t.TempDir()
	baseOID := commitFiles(t, root, "main",
		"a.txt=1\n2\n3\n4\n5\n",
		"b.txt=h1\nh2\nh3\nh4\nh5\nx\ny\nz\n",
	)
	testGit(t, root, "merge", "--ff-only", baseOID)

	// Approved delivery changes a.txt and b.txt.
	oldOID := commitFiles(t, root, "main",
		"a.txt=1\n2\n3-ours\n4\n5\n",
		"b.txt=h1\nh2\nh3\nh4\nh5\nx\ny-ours\nz\n",
	)
	// Main conflicts in a.txt, shifts lines and edits a neighbor of our change in b.txt, and adds c.txt.
	mainOID := commitFiles(t, root, "main",
		"a.txt=1\n2\n3-main\n4\n5\n",
		"b.txt=m0\nm1\nh1\nh2\nh3\nh4\nh5\nx-main\ny\nz\n",
		"c.txt=unrelated change from main\n",
	)
	testGit(t, root, "merge", "--ff-only", mainOID)

	// New delivery on main resolves the conflict in a.txt and keeps the b.txt change intact.
	newOID := commitFiles(t, root, "main",
		"a.txt=1\n2\n3-both\n4\n5\n",
		"b.txt=m0\nm1\nh1\nh2\nh3\nh4\nh5\nx-main\ny-ours\nz\n",
	)

	oldCommit, err := plugin.PutCommit(casRoot, oldOID)
	if err != nil {
		t.Fatal(err)
	}
	a := &agent{cfg: Config{CASRoot: casRoot}, worktrees: NewGitWorktreeManager(t.TempDir())}
	_, note, err := a.prepareReview(t.Context(), domain.Run{ID: "review-conflict"}, []reviewCheckout{{
		root: root, oid: newOID, targetRef: "refs/heads/main", targetOID: mainOID,
		reviewed: oldCommit.SHA256, conflictReview: true,
	}})
	if err != nil {
		t.Fatalf("prepareReview: %v", err)
	}
	for _, want := range []string{
		"Difference between the approved patch and the new patch",
		"diff --git a/a.txt b/a.txt",
		"-+3-ours",
		"++3-both",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("conflict review note lacks %q:\n%s", want, note)
		}
	}
	for _, forbid := range []string{"c.txt", "unrelated change from main", "b.txt", "git diff " + oldOID} {
		if strings.Contains(note, forbid) {
			t.Errorf("conflict review note must not include %q:\n%s", forbid, note)
		}
	}
}
