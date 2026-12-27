package nodeagent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/cas"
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
	// On Unix exercise a node with no Git installation. Windows uses the shell bundled with Git.
	if runtime.GOOS == "windows" {
		return x
	}
	sh, err := exec.LookPath("sh")
	x.ok(err)
	tools := t.TempDir()
	x.ok(os.Symlink(sh, filepath.Join(tools, "sh")))
	t.Setenv("PATH", filepath.Dir(x.fake)+string(os.PathListSeparator)+tools)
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
	x.equal("the brief says what refuses a file", strings.Contains(lease.Brief, "No file or file name may contain a private key"), true)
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
	review := x.pull(domain.RunReviewer)
	x.checkBundle()
	x.approveBundle(review, bundle)
}

func (x *externalDrill) checkBundle() {
	x.t.Helper()
	verify := x.pull(domain.RunVerifier)
	receipt := x.node.executeRun(x.ctx, *verify.Run, verify)
	if len(receipt.Probes) != 1 || receipt.Probes[0].Result != domain.VerificationPass {
		x.t.Fatalf("probes = %+v, want one that passed", receipt.Probes)
	}
	x.finish(verify.Run, receipt)
	x.idle(domain.RunMerge)
}

func (x *externalDrill) approveBundle(review kernel.PullLeaseResult, bundle domain.Hash) {
	x.t.Helper()
	x.equal("reviewed bundle", review.ReviewArtifact, bundle)
	x.equal("place the files leave for", review.Place, "notes")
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
	t.Setenv(nodeTempDirEnv, scratch)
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
	board, err := x.l0.BoardView(x.ctx, "")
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

// landed is an item whose published bundle somebody changed before it landed.
func (x *externalDrill) landed(change func(dir string)) (d domain.Dossier, bundle domain.Hash) {
	x.t.Helper()
	d = x.createBundle()
	_, bundle = x.handIn("Dear bob\n")
	x.clear(bundle)
	x.publish(d)
	change(filepath.Join(os.Getenv("TEUET_FAKE_PUBLISHER_DIR"), "content", x.effect(d).ResultRef))
	x.outside(x.effect(d), "merge", "unchanged")
	x.pass(x.node, askDue)
	return d, bundle
}

// changedOutside is an item whose place holds the file bob wrote, reported once.
func (x *externalDrill) changedOutside() domain.Dossier {
	x.t.Helper()
	d, _ := x.landed(func(dir string) { writeOutput(x.t, dir, "notes.md", "Dear alice\n") })
	return d
}

func TestChangedFilesOutsideAreReviewed(t *testing.T) {
	x := newPlaceDrill(t)
	d := x.changedOutside()
	bundle := x.dossier(d).Delivery.ArtifactSHA256
	dir := filepath.Join(t.TempDir(), "delivery")
	x.ok(plugin.UnpackBundle(x.node.cfg.CASRoot, bundle, dir))
	content, err := os.ReadFile(filepath.Join(dir, "notes.md"))
	x.ok(err)
	x.equal("delivered file", string(content), "Dear alice\n")
	x.expect(d, domain.DossierDelivered, domain.WaitExternal, domain.SideEffectSubmitted)

	// The node compares the place with the new delivery. That does not replace the review.
	x.pass(x.node, askDue)
	x.equal("publication", x.effect(d).State, domain.SideEffectCommitted)
	x.equal("version at the place", x.effect(d).ResultRef, "version-1")
	x.equal("item before the review", x.dossier(d).State, domain.DossierDelivered)
	x.idle(domain.RunWorker)
	x.clear(bundle)
	x.idle(domain.RunMerge)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
	x.equal("confirmed delivery", x.dossier(d).Delivery.ArtifactSHA256, bundle)
	x.equal("operations", len(x.effects(d)), 1)
	view, err := x.l0.DossierView(x.ctx, d.ID)
	x.ok(err)
	x.equal("origin", view.Change.Closeout.Changed, "Changed on the external system")
	runs := map[domain.RunRole]int{}
	for _, run := range view.Runs {
		runs[run.Role]++
	}
	x.equal("worker runs", runs[domain.RunWorker], 1)
	x.equal("reviews", runs[domain.RunReviewer], 2)
	x.equal("publications", runs[domain.RunMerge], 1)
}

// TestChangedBundleOutsideIsNotConfirmed: neither the approval of the published bundle nor the
// passed checks of the changed one confirm it, and an edit during its review replaces it again.
func TestChangedBundleOutsideIsNotConfirmed(t *testing.T) {
	x := newPlaceDrill(t)
	d := x.changedOutside()
	first := x.dossier(d).Delivery.ArtifactSHA256
	x.outside(x.effect(d), "edit", "notes.md")
	x.pass(x.node, askDue)
	x.equal("another delivery", x.dossier(d).Delivery.ArtifactSHA256 != first, true)
	x.pass(x.node, askDue)
	x.pull(domain.RunReviewer) // Review is still in flight when the check passes.
	verify := x.pull(domain.RunVerifier)
	x.finish(verify.Run, x.node.executeRun(x.ctx, *verify.Run, verify))
	x.ok(x.l0.Sweep(x.ctx))
	x.equal("publication", x.effect(d).State, domain.SideEffectCommitted)
	x.equal("item before the review", x.dossier(d).State, domain.DossierDelivered)
}

// TestCorrectedBundleIsANewChange: a rejection of the changed files sends the item to a worker,
// whose bundle needs its own review and checks and is published under a new operation.
func TestCorrectedBundleIsANewChange(t *testing.T) {
	x := newPlaceDrill(t)
	d := x.changedOutside()
	outside := x.dossier(d).Delivery.ArtifactSHA256
	x.rework(d)
	x.pass(x.node, askDue)
	first := x.effect(d)
	x.equal("publication", first.State, domain.SideEffectCommitted)
	lease, second := x.handIn("Dear bob, again\n")
	x.equal("files the worker starts from", lease.ReviewArtifact, outside)
	if !strings.Contains(lease.Brief, "Cover the second case") {
		t.Fatalf("the worker is not told why: %s", lease.Brief)
	}
	// Past runs measured this same check as fast enough to gate the next review.
	x.checkBundle()
	x.approveBundle(x.pull(domain.RunReviewer), second)
	x.clock.at = x.clock.at.Add(time.Second)
	x.publish(d)
	x.equal("a new operation", x.effect(d).OpID != first.OpID, true)
	x.outside(x.effect(d), "merge", "unchanged")
	x.pass(x.node, askDue)
	x.expect(d, domain.DossierConfirmed, domain.WaitNone, domain.SideEffectCommitted)
}

// TestFilesThatCannotBeStoredGoToAWorker: such content is never a delivery, and the worker is
// told why.
func TestFilesThatCannotBeStoredGoToAWorker(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(t *testing.T, dir string)
		why    string
	}{
		"no file": {func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "notes.md")); err != nil {
				t.Fatal(err)
			}
		}, "at least one file"},
		"too many files": {func(t *testing.T, dir string) {
			for i := range domain.MaxBundleFiles {
				writeOutput(t, dir, strconv.Itoa(i), "bob")
			}
		}, "bundle exceeds"},
		"a secret": {func(t *testing.T, dir string) {
			writeOutput(t, dir, "notes.md", "Bearer sample-token")
		}, "blocked by secret scan"},
	} {
		t.Run(name, func(t *testing.T) {
			x := newPlaceDrill(t)
			d, bundle := x.landed(func(dir string) { tc.change(t, dir) })
			se := x.effect(d)
			x.equal("publication", se.State, domain.SideEffectFenceRejected)
			if !strings.HasPrefix(se.Reason, "external_content_mismatch: ") || !strings.Contains(se.Reason, tc.why) || strings.Contains(se.Reason, "sample-token") {
				t.Fatalf("reason = %q", se.Reason)
			}
			x.equal("item", x.dossier(d).State, domain.DossierRunning)
			x.equal("delivery", x.dossier(d).Delivery.ArtifactSHA256, bundle)
			lease := x.pull(domain.RunWorker)
			x.equal("files the worker starts from", lease.ReviewArtifact, bundle)
			if !strings.Contains(lease.Brief, "holds other files than the reviewed delivery "+string(bundle)) || !strings.Contains(lease.Brief, tc.why) {
				t.Fatalf("the worker is not told why: %s", lease.Brief)
			}
		})
	}
}

// TestObservedFilesAreUploadedFirst: a node with its own CAS uploads the files before it reports
// them, and reports nothing while it cannot.
func TestObservedFilesAreUploadedFirst(t *testing.T) {
	x := newPlaceDrill(t)
	var mu sync.Mutex
	code := http.StatusForbidden
	uploaded := make(map[domain.Hash][]byte)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Query().Get("sig") != "observed-files-test" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mu.Lock()
		status := code
		if status >= 200 && status < 300 {
			hash := domain.Hash(strings.TrimPrefix(r.URL.Path, "/"))
			uploaded[hash] = body
		}
		mu.Unlock()
		w.WriteHeader(status)
	}))
	defer server.Close()
	x.node.cfg.HTTPClient = server.Client()
	x.node.cfg.CASPresigner = presignFunc(func(_ context.Context, hash domain.Hash, _ int64) (cas.PresignedURL, error) {
		return cas.PresignedURL{Method: http.MethodPut, URL: server.URL + "/" + string(hash) + "?sig=observed-files-test"}, nil
	})
	d, bundle := x.landed(func(dir string) { writeOutput(t, dir, "notes.md", "Dear alice\n") })
	x.equal("delivery without the upload", x.dossier(d).Delivery.ArtifactSHA256, bundle)
	mu.Lock()
	code = http.StatusNoContent
	mu.Unlock()
	x.pass(x.node, askDue)
	newBundle := x.dossier(d).Delivery.ArtifactSHA256
	x.equal("a new delivery", newBundle != bundle, true)
	unpackDir := t.TempDir()
	files, err := plugin.UnpackBundleFrom(func(h domain.Hash) ([]byte, error) {
		mu.Lock()
		body, ok := uploaded[h]
		mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("missing uploaded object %s", h)
		}
		return body, nil
	}, newBundle, unpackDir)
	x.ok(err)
	if len(files) != 1 || files[0] != "notes.md" {
		t.Fatalf("unpacked files = %v, want [notes.md]", files)
	}
	got, err := os.ReadFile(filepath.Join(unpackDir, "notes.md"))
	x.ok(err)
	x.equal("uploaded notes.md", string(got), "Dear alice\n")
}
