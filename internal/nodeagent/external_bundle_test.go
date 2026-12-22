package nodeagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/internal/work"
)

// newPlaceDrill is a drill whose only node serves an external place and has no Git repository.
func newPlaceDrill(t *testing.T) *externalDrill {
	t.Helper()
	x := newLedgerDrill(t)
	place, err := x.l0.RegisterRepositoryWithOptions(x.ctx, x.owner, work.RegisterRequest{
		Root: "external:notes", Targets: []domain.PublicationTarget{{PublishTo: "fake=example.invalid/alice/notes"}},
	})
	x.ok(err)
	x.repo = place
	x.node = x.join("node-1")
	x.node.verifier = plugin.NewCommandVerifier(x.node.cfg.CASRoot)
	// From here on the node finds its publisher and a shell, but no git.
	bin, err := fakePublisherBin()
	x.ok(err)
	sh, err := exec.LookPath("sh")
	x.ok(err)
	tools := t.TempDir()
	x.ok(os.Symlink(sh, filepath.Join(tools, "sh")))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+tools)
	if _, err := exec.LookPath("git"); err == nil {
		t.Fatal("git is still on the PATH of the node")
	}
	return x
}

func (x *externalDrill) createBundle() domain.Dossier {
	x.t.Helper()
	return x.create("Publish the notes", domain.Check{ID: "check", Kind: domain.CheckProbe, Spec: "read -r line < notes.md", Required: true})
}

// handIn delivers one file as the bundle of the next worker run and returns the bundle.
func (x *externalDrill) handIn(content string) (lease kernel.PullLeaseResult, bundle domain.Hash) {
	x.t.Helper()
	lease = x.pull(domain.RunWorker)
	x.equal("operation of the lease", lease.Place, "")
	x.equal("repositories and claims of the lease", len(lease.RepoIDs)+len(lease.BaseRefs)+len(lease.PathClaims), 0)
	dir := x.t.TempDir()
	writeOutput(x.t, dir, "notes.md", content)
	manifest, files, list, err := plugin.PutBundle(x.node.cfg.CASRoot, dir)
	x.ok(err)
	x.finish(lease.Run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: append([]domain.Artifact{manifest}, files...),
		DeliverySHA256: &manifest.SHA256, BundleFiles: list, ChangedPaths: []string{"notes.md"},
	})
	return lease, manifest.SHA256
}

// clear lets the node run the checks of bundle and approves it. Nothing is published before both.
func (x *externalDrill) clear(bundle domain.Hash) {
	x.t.Helper()
	verify := x.pull(domain.RunVerifier)
	receipt := x.node.executeVerifierRun(x.ctx, *verify.Run, verify.Brief, verify.PathClaims)
	if len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass {
		x.t.Fatalf("probes = %+v, want one that passed", receipt.Probes)
	}
	x.finish(verify.Run, receipt)
	x.idle(domain.RunMerge)
	review := x.pull(domain.RunReviewer)
	x.equal("reviewed bundle", review.ReviewArtifact, bundle)
	x.finish(review.Run, kernel.RunReceipt{
		Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{fixtureKernelArtifact(domain.ArtifactReview, "reviewed "+string(bundle))},
		Review: &kernel.ReviewDisposition{ArtifactSHA256: bundle, Decision: domain.DecisionApprove},
	})
}

func (x *externalDrill) publish(d domain.Dossier) {
	x.t.Helper()
	_, receipt := x.merge()
	x.equal("publication "+receipt.ErrorMessage, receipt.Outcome, domain.RunSucceeded)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)
}

func TestBundleIsPublishedAndCompared(t *testing.T) {
	x := newPlaceDrill(t)
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	d := x.createBundle()
	_, bundle := x.handIn("Dear bob\n")
	x.clear(bundle)
	x.publish(d)

	// Nobody holds a lease while the item waits, and an open change confirms nothing.
	view, err := x.l0.DossierView(x.ctx, d.ID)
	x.ok(err)
	for _, run := range view.Runs {
		x.equal("live lease of the "+string(run.Role), run.LeaseEpoch > 0 && run.EndedAt == nil, false)
	}
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)

	x.outside(x.effect(d), "merge", "unchanged")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.equal("version at the place", x.effect(d).ResultRef, "version-1")

	x.equal("outside target", view.Dossier.Place(), "notes")
	board, err := x.l0.BoardView(x.ctx)
	x.ok(err)
	for _, step := range board.Lanes[0].KeyResults[0].Rows[0].Pipeline {
		if step.Stage == domain.StageMerge {
			x.equal("name of the stage", step.Name, "publish")
			x.equal("status of the stage", step.Status, domain.PipelinePassed)
		}
	}
	left, err := os.ReadDir(scratch)
	x.ok(err)
	x.equal("directories left behind", len(left), 0)
}

// changedOutside is an item whose published bundle somebody edited before it landed.
func (x *externalDrill) changedOutside() (d domain.Dossier, bundle domain.Hash) {
	x.t.Helper()
	d = x.createBundle()
	_, bundle = x.handIn("Dear bob\n")
	x.clear(bundle)
	x.publish(d)
	x.outside(x.effect(d), "edit", "notes.md")
	x.outside(x.effect(d), "merge", "unchanged")
	x.pass(x.node, askDue)
	return d, bundle
}

func TestChangedBundleOutsideIsNotConfirmed(t *testing.T) {
	x := newPlaceDrill(t)
	d, bundle := x.changedOutside()
	se := x.effect(d)
	x.equal("publication", se.State, domain.SideEffectFenceRejected)
	x.equal("reason", se.Reason, "external_content_mismatch")
	x.equal("item", x.dossier(d).State, domain.DossierRunning)
	lease := x.pull(domain.RunWorker)
	x.equal("files the worker starts from", lease.ReviewArtifact, bundle)
	if !strings.Contains(lease.Brief, "holds other files than the reviewed delivery "+string(bundle)) {
		t.Fatalf("the worker is not told why: %s", lease.Brief)
	}
}

// TestCorrectedBundleIsANewChange: after other content was found, the next bundle needs its own
// review and checks and is published under a new operation.
func TestCorrectedBundleIsANewChange(t *testing.T) {
	x := newPlaceDrill(t)
	d, _ := x.changedOutside()
	first := x.effect(d)
	_, second := x.handIn("Dear bob, again\n")
	x.clear(second)
	x.clock.at = x.clock.at.Add(time.Second)
	x.publish(d)
	x.equal("a new operation", x.effect(d).OpID != first.OpID, true)
	x.outside(x.effect(d), "merge", "unchanged")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
}
