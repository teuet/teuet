package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// ArtifactFetcher reads the stored bytes of an artifact linked to an item this node holds a
// lease on. A node that shares its CAS with the watcher needs none.
type ArtifactFetcher interface {
	NodeArtifact(ctx context.Context, sha256 domain.Hash) ([]byte, error)
}

const (
	outputPrompt    = "Write every result of this item as a file below %s. Only that directory is delivered. No commit is needed.\n\n"
	noResultMessage = "worker run produced no new result"
)

// workspace creates the empty directory of a run whose item names no repository or several. It lies where
// a worktree of the run would, so it is reclaimed with the worktrees of the item.
func (a *agent) workspace(run domain.Run) (string, error) {
	m, ok := a.worktrees.(*gitWorktreeManager)
	if !ok || m.baseDir == "" {
		return "", errors.New("the node has no base directory for workspaces")
	}
	base, err := filepath.Abs(m.baseDir)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, domain.FleetPathSegment(string(worktreeOwner(run))), domain.FleetPathSegment(string(run.ID)), "workspace")
	if err := removeTree(dir); err != nil {
		return "", err
	}
	return dir, os.MkdirAll(dir, 0o700)
}

// takeOperation takes the permission for the operation of run on place, right before the runtime
// starts. An operation that already happened needs none: the run only corrects its evidence.
func (a *agent) takeOperation(ctx context.Context, run domain.Run, place string) error {
	if run.DossierID == nil {
		return errors.New("an operation needs an item")
	}
	res, err := NewFence(a.client).Check(ctx, merge.FenceCheckRequest{
		OpID:      domain.SideEffectOpID(*run.DossierID, run.IntentRev, domain.ActionDeploy, place),
		DossierID: *run.DossierID, RunID: run.ID, LeaseEpoch: run.LeaseEpoch, IntentRev: run.IntentRev,
		Action: domain.ActionDeploy, Target: place,
	})
	if err != nil {
		return fmt.Errorf("ask for the operation on %s: %w", place, err)
	}
	if !res.Allowed && res.State != domain.SideEffectCommitted {
		return fmt.Errorf("the operation on %s was refused: %s", place, res.Reason)
	}
	return nil
}

// unpackBundle writes the files of a bundle below dir and returns their paths. Content this
// node lacks is fetched from the ledger first.
func (a *agent) unpackBundle(ctx context.Context, hash domain.Hash, dir string) ([]string, error) {
	if err := a.fetchArtifact(ctx, hash); err != nil {
		return nil, err
	}
	files, err := plugin.ReadBundle(a.cfg.CASRoot, hash)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(files))
	for i, f := range files {
		if err := a.fetchArtifact(ctx, f.ArtifactSHA256); err != nil {
			return nil, err
		}
		paths[i] = f.Path
	}
	return paths, plugin.UnpackBundle(a.cfg.CASRoot, hash, dir)
}

func (a *agent) fetchArtifact(ctx context.Context, hash domain.Hash) error {
	if a.cfg.CASRoot == "" || !domain.ValidDigest(hash) {
		return fmt.Errorf("invalid artifact location %q", hash)
	}
	if _, err := os.Lstat(filepath.Join(a.cfg.CASRoot, string(hash))); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	client, ok := a.client.(ArtifactFetcher)
	if !ok {
		return fmt.Errorf("artifact %s is not on this node", hash)
	}
	content, err := client.NodeArtifact(ctx, hash)
	if err != nil {
		return fmt.Errorf("fetch artifact %s: %w", hash, err)
	}
	if domain.SHA256Hex(content) != hash {
		return fmt.Errorf("fetched artifact %s does not match its hash", hash)
	}
	return stageCASBytes(a.cfg.CASRoot, hash, content)
}

// deliverBundle packs the output directory of a successful worker run into its receipt.
func (a *agent) deliverBundle(dir string, previous domain.Hash, answer string, receipt *kernel.RunReceipt) {
	if a.cfg.CASRoot == "" {
		failReceipt(receipt, plugin.ErrorEnvironment, "CASRoot is required to stage worker artifacts")
		return
	}
	manifest, files, list, err := plugin.PutBundle(a.cfg.CASRoot, dir)
	switch {
	case errors.Is(err, domain.ErrEmptyBundle), err == nil && manifest.SHA256 == previous:
		failReceipt(receipt, plugin.ErrorFailure, "%s", withAnswer(noResultMessage, answer))
	case err != nil:
		failReceipt(receipt, plugin.ErrorFailure, "%v", err)
	default:
		receipt.Artifacts = append([]domain.Artifact{manifest}, files...)
		receipt.DeliverySHA256 = &manifest.SHA256
		receipt.BundleFiles = list
		for _, f := range list {
			receipt.ChangedPaths = append(receipt.ChangedPaths, f.Path)
		}
	}
}

// observeBundle adds the files in dir to out when they are not the delivery. Files that cannot be
// a bundle turn out into a mismatch that says why.
func (a *agent) observeBundle(dir string, delivery domain.Hash, out *kernel.ResolveSideEffectRequest) error {
	if held, _, err := plugin.HashDir(dir); err == nil && held == delivery {
		return nil
	}
	manifest, files, list, err := plugin.PutBundle(a.cfg.CASRoot, dir)
	if errors.Is(err, domain.ErrEmptyBundle) || errors.Is(err, plugin.ErrBundleLimits) || errors.Is(err, cas.ErrSecretBlocked) {
		out.State, out.Reason = domain.SideEffectFenceRejected, merge.ReasonContentMismatch+": "+err.Error()
		return nil
	}
	if err != nil {
		return err
	}
	out.ObservedArtifact, out.ObservedFiles, out.BundleFiles = &manifest, files, list
	return nil
}

// exposurePrompt asks the reviewer to judge every hit in files that leave for place.
func exposurePrompt(place string, hits []domain.Hit) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\nAfter approval these files leave for %s. Approve only when each of these may be public there. "+
		"Name each place in your review exactly as written here, with one reason. An approval that leaves one out does not count.\n", place)
	for _, h := range hits {
		fmt.Fprintf(&b, "- %s %s\n", h.Place, h.What)
	}
	return b.String()
}

// tooManyExposed is the review of files with more hits than one review can judge.
func tooManyExposed(place string, hits []domain.Hit) string {
	return fmt.Sprintf("These files leave for %s and hold %d places that may not be public, more than the %d one review can judge. "+
		"Remove what is not needed there: %s\nReview-Disposition: request_changes", place, len(hits), domain.MaxHits, domain.HitList(hits))
}

// unnamed returns the hits whose place answer does not name as a whole word.
func unnamed(answer string, hits []domain.Hit) []domain.Hit {
	return slices.DeleteFunc(slices.Clone(hits), func(h domain.Hit) bool {
		return regexp.MustCompile(`(^|[^\p{L}\p{N}._/-])` + regexp.QuoteMeta(h.Place) + `($|\D)`).MatchString(answer)
	})
}

// makeReadOnly removes the write permission from everything below dir and from dir.
func makeReadOnly(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		mode := fs.FileMode(0o400)
		if d.IsDir() {
			mode = 0o500
		}
		return os.Chmod(path, mode)
	})
}

// stageReference unpacks the files of upstream items read-only below dir, the run's own temporary
// directory, and returns the reference with the place of each. The run goes on without files that
// cannot be fetched.
func (a *agent) stageReference(ctx context.Context, ref dispatch.Reference, dir string) string {
	text := ref.Text
	for _, id := range slices.Sorted(maps.Keys(ref.Files)) {
		dst := filepath.Join(dir, "upstream", domain.FleetPathSegment(string(id)))
		err := os.MkdirAll(dst, 0o700)
		if err == nil {
			_, err = a.unpackBundle(ctx, ref.Files[id], dst)
		}
		if err == nil {
			err = makeReadOnly(dst)
		}
		place := "read-only in " + dst
		if err != nil {
			log.Printf("nodeagent: files of upstream item %s: %v", id, err)
			_ = removeTree(dst)
			place = "that could not be fetched for this run"
		}
		text = strings.Replace(text, dispatch.FilesMark(id), place, 1)
	}
	return text
}

// removeTree removes dir even when it holds directories without write permission.
func removeTree(dir string) error {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, _ error) error {
		if d != nil && d.IsDir() {
			if info, err := d.Info(); err == nil && info.Mode().Perm()&0o200 == 0 {
				_ = os.Chmod(path, info.Mode().Perm()|0o200)
			}
		}
		return nil
	})
	return os.RemoveAll(dir)
}
