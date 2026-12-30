package integration

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/nodeagent"
	"github.com/teuet/teuet/internal/plugin"
)

func TestMutationAndProbeRunBeforeRebase(t *testing.T) {
	t.Setenv("PATH", filepath.Join(runtime.GOROOT(), "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOWORK", "off")
	// Force a short alias for the run directory even with a short ambient TMPDIR.
	t.Setenv("TMPDIR", t.TempDir())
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
	d := f.openDossier("Verify the delivery commit", []domain.Check{
		{ID: "probe", Kind: domain.CheckProbe, Spec: "test ! -f incompatible.txt", Required: true},
		{ID: "mutation", Kind: domain.CheckMutation, Spec: `{"command":"go test ./...","assertion":"incorrect answer"}`, Required: true},
	}, []domain.RepoTarget{{RepoID: repo.ID}}, nil)
	f.sweep()
	worker := f.pullRole(node.ID, domain.RunWorker)
	cas := t.TempDir()
	art, err := plugin.PutCommit(cas, tip)
	check(t, err)
	f.receipt(node.ID, worker, kernel.RunReceipt{Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{art}, DeliverySHA256: &art.SHA256,
		DeliveryBases: map[domain.ID]string{repo.ID: g.run("rev-parse", "main")}})
	d = f.dossier(d.ID)
	agent := nodeagent.New(nodeagent.Config{NodeID: node.ID, CASRoot: cas, RepoRoots: map[domain.ID]string{repo.ID: g.root}},
		kernelClient{f: f, node: nodePrincipal(node.ID)}, nil, nodeagent.NewGitWorktreeManager(t.TempDir()),
		f.runner(node.ID), plugin.NewCommandVerifier(cas), f.clock)
	merge := f.pullOnlyRole(node.ID, domain.RunMerge)
	reviewer := f.pullRole(node.ID, domain.RunReviewer)
	worked, err := agent.RunOnce(f.ctx())
	check(t, err)
	equal(t, "worker commit verified", worked, true)

	f.approveReview(node.ID, reviewer, art.SHA256, nil)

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
	_, err = f.runner(node.ID).Execute(f.leaseContext(*merge.Run), g.root, merge.Run.ID, merge.Run.LeaseEpoch, "", mergeCandidate(d, *merge.Run, tip))
	check(t, err)
	f.succeed(node.ID, *merge.Run, nil, nil, nil, 0)
	equal(t, "rebased delivery preserves the branch move", g.run("rev-parse", "HEAD^"), concurrent)
	equal(t, "passes on the delivery confirm the item", f.dossier(d.ID).State, domain.DossierConfirmed)
}
