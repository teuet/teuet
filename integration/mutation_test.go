package integration

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

func TestMutationRequiresProbeOnPublishedCommit(t *testing.T) {
	t.Setenv("PATH", filepath.Join(runtime.GOROOT(), "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOWORK", "off")
	f := newFleet(t)
	f.setCap(1000)
	g := newGitRepo(t)
	write := func(path, content string) {
		t.Helper()
		check(t, os.WriteFile(filepath.Join(g.root, path), []byte(content), 0o600))
		g.run("add", path)
	}
	write("go.mod", "module example.invalid/fixture\n\ngo 1.24\n")
	write("answer.go", "package fixture\nfunc answer() int { return 1 }\n")
	g.run("commit", "-m", "base")
	g.run("checkout", "-b", "fleet/m1-delivery")
	write("answer.go", "package fixture\nfunc answer() int { return 2 }\n")
	write("answer_test.go", `package fixture
import "testing"
func TestAnswer(t *testing.T) {
	if answer() != 2 { t.Fatal("incorrect answer") }
}
`)
	g.run("commit", "-m", "delivery")
	tip := g.run("rev-parse", "HEAD")
	g.run("checkout", "main")
	repo := f.registerRepo(g)
	node := f.registerNode("node-mutation", []domain.ID{repo.ID})
	f.reportProbe(node.ID, "pool-mutation", 8, true, "", nil)
	f.heartbeat(node.ID, nil)
	d := f.openDossier("Verify the published commit", []domain.Check{
		{ID: "probe", Kind: domain.CheckProbe, Spec: "test ! -f incompatible.txt", Required: true},
		{ID: "mutation", Kind: domain.CheckMutation, Spec: `{"command":"go test ./...","assertion":"incorrect answer"}`, Required: true},
	}, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
	f.sweep()
	worker, _ := f.pullRole(node.ID, domain.RunWorker)
	cas := t.TempDir()
	art, err := plugin.PutCommit(cas, tip)
	check(t, err)
	f.succeed(node.ID, worker, []domain.Artifact{art}, &art.SHA256, nil, 0)
	d = f.dossier(d.ID)
	reviewer, _ := f.pullRole(node.ID, domain.RunReviewer)
	f.approveReview(node.ID, reviewer, art.SHA256, nil)
	agent := nodeagent.New(nodeagent.Config{NodeID: node.ID, CASRoot: cas, RepoRoots: map[domain.ID]string{repo.ID: g.root}},
		kernelClient{f: f, node: nodePrincipal(node.ID)}, nil, nil, nodeagent.NewGitWorktreeManager(t.TempDir()),
		f.runner(node.ID), plugin.NewCommandVerifier(cas), f.clock)
	worked, err := agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "worker commit verified", worked, true)

	write("incompatible.txt", "landed while delivery was being verified\n")
	g.run("-c", "core.hooksPath="+os.DevNull, "commit", "-m", "concurrent publication")
	concurrent := g.run("rev-parse", "HEAD")
	opID := domain.SideEffectOpID(d.ID, d.Intent.Rev, domain.ActionMerge, "refs/heads/main")
	ask, err := f.l0.OpenAsk(f.ctx(), owner, kernel.AskRequest{
		Kind: domain.AskAuthorization, DossierIDs: []domain.ID{d.ID},
		RootCauseKey: "side_effect_authorization:" + string(opID),
		Question:     "Publish the delivery?", Options: []string{"approve", "deny"},
	})
	check(t, err)
	_, err = f.l0.AnswerAsk(f.ctx(), owner, kernel.AskAnswer{AskID: ask.ID, Option: "approve"})
	check(t, err)
	worked, err = agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "delivery published", worked, true)
	equal(t, "publication replayed the delivery onto the concurrent tip",
		g.run("log", "-1", "--format=%P %an %s", "HEAD"), concurrent+" Fixture Author delivery")
	equal(t, "worker probe cannot confirm the published tree", f.dossier(d.ID).State, domain.DossierDelivered)
	// The merge already landed, so the published probe's failure never reworks the dossier: it
	// earns one re-run, and the failed re-run asks the owner about a fix-forward instead.
	for range 2 {
		worked, err = agent.RunOnce(f.ctx())
		check(t, err)
		equal(t, "published commit verified", worked, true)
		equal(t, "published probe detects the incompatibility", f.dossier(d.ID).State, domain.DossierDelivered)
	}
	if !slices.ContainsFunc(f.asks(&d.ID), func(a domain.Ask) bool {
		return a.State == domain.AskOpen && strings.HasPrefix(a.RootCauseKey, "post_merge_regression:probe:")
	}) {
		t.Fatalf("no post-merge regression Ask for the published probe: %+v", f.asks(&d.ID))
	}
}
