package nodeagent

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
)

func TestCheckKeepsFirstDeliveryBase(t *testing.T) {
	x := newExternalDrill(t, "")
	x.bind("")
	prepareNode := func() {
		x.node.worktrees = NewGitWorktreeManager(t.TempDir())
		x.node.verifier = plugin.NewCommandVerifier(x.node.cfg.CASRoot)
	}
	prepareNode()
	start := x.main()
	d := x.create("Complete the guide", domain.Check{
		ID: "guide", Kind: domain.CheckProbe, Required: true,
		Spec: `test "$TEUET_ITEM_BASE" = ` + start + ` && git diff --name-only "$TEUET_ITEM_BASE" | grep -qx guide.txt`,
	}, domain.Check{
		ID: "example", Kind: domain.CheckProbe, Required: true, Final: true, Spec: "test -f example.txt",
	})
	deliver := func(file, comparison string, want domain.VerificationResult) {
		t.Helper()
		x.clock.at = x.clock.at.Add(time.Second)
		base := x.main()
		commit := x.commit(base, file)
		artifact, err := plugin.PutCommit(x.node.cfg.CASRoot, commit)
		x.ok(err)
		x.finish(x.pull(domain.RunWorker).Run, kernel.RunReceipt{
			Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{artifact}, DeliverySHA256: &artifact.SHA256,
			DeliveryBases: map[domain.ID]string{x.repo.ID: base},
		})
		_, landed := x.merge()
		x.equal("landing", landed.Outcome, domain.RunSucceeded)
		x.reviewed(commit)
		lease := x.pull(domain.RunVerifier)
		brief, err := decodeVerifyBrief(lease.Brief)
		x.ok(err)
		x.equal("round comparison", brief.Bases[x.repo.ID], comparison)
		receipt := x.node.executeRun(x.ctx, *lease.Run, lease)
		if len(receipt.Probes) != 2 || receipt.Probes[0].Result != domain.VerificationPass || receipt.Probes[1].Result != want {
			t.Fatalf("checks after %s returned %+v", file, receipt.Probes)
		}
		x.finish(lease.Run, receipt)
	}
	deliver("guide.txt=first", start, domain.VerificationFail)
	deliver("example.txt=example", start, domain.VerificationPass)
	x.equal("confirmed", x.dossier(d).State, domain.DossierConfirmed)
	clone := t.TempDir()
	testGit(t, x.root, "clone", "--no-local", x.root, clone)
	x.root = clone
	x.node = x.join("node-2")
	prepareNode()
	x.advanceWithSweeps(dispatch.LeaseTTL + time.Second)
	x.pass(x.node, 0)
	_, err := x.l0.ReopenDossier(x.ctx, x.owner, kernel.ReopenRequest{
		DossierID: d.ID, Reason: "Add an example", Evidence: []string{"guide.txt"},
	})
	x.ok(err)
	deliver("example.txt=corrected", x.main(), domain.VerificationPass)
	x.equal("confirmed again", x.dossier(d).State, domain.DossierConfirmed)
}
