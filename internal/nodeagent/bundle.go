package nodeagent

import (
	"bytes"
	"cmp"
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
	"sync"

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
	filesPrompt     = "Files you write below %s reach the reviewer and never the branch.\n\n"
	noResultMessage = "worker run produced no new result"
)

func (a *agent) workspacePath(dossierID, runID domain.ID) (string, error) {
	m, ok := a.worktrees.(*gitWorktreeManager)
	if !ok || m.baseDir == "" {
		return "", errors.New("the node has no base directory for workspaces")
	}
	base, err := WorktreeRoot(m.baseDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(base, domain.FleetPathSegment(string(dossierID)), domain.FleetPathSegment(string(runID)), "workspace"), nil
}

// earlierDir returns the most recent of the runs that still has a directory named sub on this node, and
// that directory. An empty sub means all the run left.
func (a *agent) earlierDir(dossierID domain.ID, runs []domain.ID, sub string) (domain.ID, string) {
	for _, id := range runs {
		workspace, err := a.workspacePath(dossierID, id)
		if err != nil {
			break
		}
		dir := filepath.Join(filepath.Dir(workspace), sub)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return id, dir
		}
	}
	return "", ""
}

// workspace creates the empty directory of a run whose item names no repository or several. It lies where
// a worktree of the run would, so it is reclaimed with the worktrees of the item.
func (a *agent) workspace(run domain.Run) (string, error) {
	dir, err := a.workspacePath(worktreeOwner(run), run.ID)
	if err != nil {
		return "", err
	}
	if err := removeTree(dir); err != nil {
		return "", err
	}
	// dir is <root>/<item>/<run>/workspace.
	return dir, makeBelow(filepath.Join(dir, "..", "..", ".."), dir)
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

// nodeStore is the node's single artifact store: local CAS first, then the ledger artifact
// API on reads (hash-checked) and in-memory staging for presigned upload when the local
// store cannot be written.
type nodeStore struct {
	mu     sync.Mutex
	staged map[domain.Hash][]byte
}

func (s *nodeStore) get(ctx context.Context, root string, client any, hash domain.Hash) ([]byte, error) {
	if !domain.ValidDigest(hash) {
		return nil, fmt.Errorf("invalid artifact location %q", hash)
	}
	if root != "" {
		if local, err := cas.NewLocal(cas.LocalConfig{Root: root}); err == nil {
			if data, err := local.Get(ctx, hash); err == nil {
				return data, nil
			}
		}
	}
	s.mu.Lock()
	if b, ok := s.staged[hash]; ok {
		s.mu.Unlock()
		return bytes.Clone(b), nil
	}
	s.mu.Unlock()
	fetcher, ok := client.(ArtifactFetcher)
	if !ok {
		return nil, fmt.Errorf("artifact %s is not on this node", hash)
	}
	content, err := fetcher.NodeArtifact(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("fetch artifact %s: %w", hash, err)
	}
	if domain.SHA256Hex(content) != hash {
		return nil, fmt.Errorf("fetched artifact %s does not match its hash", hash)
	}
	if root != "" {
		_ = stageCASBytes(root, hash, content)
	}
	return content, nil
}

func (s *nodeStore) put(root string, presigner CASPresigner, digest domain.Hash, content []byte) error {
	var localErr error
	if root != "" {
		if localErr = stageCASBytes(root, digest, content); localErr == nil {
			return nil
		}
	}
	if presigner == nil {
		return cmp.Or(localErr, errors.New("CASRoot is required to stage artifacts"))
	}
	s.mu.Lock()
	if s.staged == nil {
		s.staged = make(map[domain.Hash][]byte)
	}
	s.staged[digest] = bytes.Clone(content)
	s.mu.Unlock()
	return nil
}

func (s *nodeStore) readStaged(root string, art domain.Artifact) ([]byte, error) {
	data, err := readStagedArtifact(root, art)
	if err == nil {
		return data, err
	}
	s.mu.Lock()
	b, ok := s.staged[art.SHA256]
	s.mu.Unlock()
	if !ok {
		return nil, err
	}
	if art.SecretScan != domain.ScanClean && art.SecretScan != domain.ScanRedacted {
		return nil, cas.ErrSecretBlocked
	}
	if int64(len(b)) != art.Size || domain.SHA256Hex(b) != art.SHA256 {
		return nil, cas.ErrDigestMismatch
	}
	return bytes.Clone(b), nil
}

func (s *nodeStore) forget(artifacts []domain.Artifact) {
	s.mu.Lock()
	for _, art := range artifacts {
		delete(s.staged, art.SHA256)
	}
	s.mu.Unlock()
}

func (a *agent) putArtifact(artType domain.ArtifactType, framed []byte, digest domain.Hash, retention string, scan domain.SecretScan) (domain.Artifact, error) {
	if err := a.store.put(a.cfg.CASRoot, a.cfg.CASPresigner, digest, framed); err != nil {
		return domain.Artifact{}, err
	}
	return domain.Artifact{
		SHA256: digest, Type: artType, SchemaVer: 1,
		CASRef: "cas:sha256:" + string(digest), Size: int64(len(framed)),
		RetentionClass: retention, SecretScan: scan,
	}, nil
}

func (a *agent) readCommit(ctx context.Context, hash domain.Hash) (string, error) {
	return plugin.CommitOf(func(h domain.Hash) ([]byte, error) {
		return a.store.get(ctx, a.cfg.CASRoot, a.client, h)
	}, hash)
}

func (a *agent) putCommit(oid string) (domain.Artifact, error) {
	if !domain.ValidOID(oid) {
		return domain.Artifact{}, errors.New("invalid commit ID for CAS envelope")
	}
	content, digest := cas.CommitEnvelope(oid)
	return a.putArtifact(domain.ArtifactCommit, content, digest, "evidence", domain.ScanClean)
}

func (a *agent) putDelivery(repos []domain.RepositoryDelivery, files domain.Hash) (domain.Artifact, error) {
	content := plugin.DeliveryManifest(repos, files)
	return a.putArtifact(domain.ArtifactCommit, content, domain.SHA256Hex(content), "evidence", domain.ScanClean)
}

func (a *agent) putBundle(dir string) (domain.Artifact, []domain.Artifact, []domain.BundleFile, error) {
	return plugin.PutBundleTo(func(artType domain.ArtifactType, body []byte) (domain.Artifact, error) {
		framed, digest := cas.Envelope(artType, 1, body)
		return a.putArtifact(artType, framed, digest, "evidence", domain.ScanClean)
	}, dir)
}

// unpackBundle writes the files of a bundle below dir and returns their paths.
func (a *agent) unpackBundle(ctx context.Context, hash domain.Hash, dir string) ([]string, error) {
	return plugin.UnpackBundleFrom(func(h domain.Hash) ([]byte, error) {
		return a.store.get(ctx, a.cfg.CASRoot, a.client, h)
	}, hash, dir)
}

// outputDir is where a worker run leaves the files of its delivery, outside every checkout, so no
// snapshot takes them in: below the empty workspace of an item without one, else beside the
// worktrees of the run. A run that goes on in an earlier one finds that run's directory, and a new
// directory starts with the files of the current delivery.
func (a *agent) outputDir(ctx context.Context, run domain.Run, workspace string, files domain.Hash) (string, error) {
	dir := filepath.Join(workspace, "output")
	if workspace == "" {
		own, err := a.workspacePath(worktreeOwner(run), run.ID)
		if err != nil {
			own = filepath.Join(merge.TempDir(ctx), "workspace") // the node has no place for worktrees
		}
		dir = filepath.Join(filepath.Dir(own), "output")
		if _, err := os.Stat(dir); err != nil && run.ResumeRunID != "" && run.ResumeNodeID == a.cfg.NodeID {
			if _, earlier := a.earlierDir(worktreeOwner(run), []domain.ID{run.ResumeRunID}, "output"); earlier != "" {
				dir = earlier
			}
		}
	}
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if files != "" {
		if _, err := a.unpackBundle(ctx, files, dir); err != nil {
			return "", errors.Join(err, removeTree(dir))
		}
	}
	return dir, nil
}

// deliverFiles adds the files of the output directory to the delivery of a worker on repositories,
// also to the commit a stopped worker leaves, which L0 may deliver (SPEC §4.5). Without files the delivery stays the commit, or the list of commits, it already is. When the
// commits stayed and only the files changed, the delivery is new and keeps those commits.
func (a *agent) deliverFiles(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, receipt *kernel.RunReceipt) {
	delivered := receipt.Outcome == domain.RunSucceeded && receipt.DeliverySHA256 != nil
	clean := receipt.DeliverySHA256 == nil && receipt.UnchangedDelivery != ""
	isCommit := func(a domain.Artifact) bool { return a.Type == domain.ArtifactCommit }
	stopped := !delivered && !clean && receipt.ErrorClass == string(plugin.ErrorFailure) && len(pull.PathClaims) == 1 &&
		slices.ContainsFunc(receipt.Artifacts, isCommit)
	if pull.DesignRun || run.Kind == domain.KindShadow || !delivered && !clean && !stopped {
		return
	}
	dir, err := a.outputDir(ctx, run, "", pull.DeliveryFiles)
	if err != nil {
		failReceipt(receipt, plugin.ErrorEnvironment, "read the output directory: %v", err)
		receipt.DeliverySHA256, receipt.UnchangedDelivery = nil, ""
		return
	}
	var files domain.Artifact
	var stored []domain.Artifact
	var list []domain.BundleFile
	if !dirEmpty(dir) {
		files, stored, list, err = a.putBundle(dir)
		if err != nil && !errors.Is(err, domain.ErrEmptyBundle) {
			reason := err.Error()
			if stopped {
				reason += "\n" + receipt.ErrorMessage
			}
			failReceipt(receipt, plugin.ErrorFailure, "%s", reason)
			// L0 would take a commit left in the receipt for a stopped worker's and deliver it without the files.
			receipt.Artifacts = slices.DeleteFunc(receipt.Artifacts, isCommit)
			receipt.DeliverySHA256, receipt.UnchangedDelivery, receipt.RepoDeliveries = nil, "", nil
			receipt.PatchIdentity, receipt.RepoPatchIdentities = "", nil
			return
		}
	}
	changed := files.SHA256 != pull.DeliveryFiles
	if clean && !changed || !clean && files.SHA256 == "" {
		return
	}
	repos := receipt.RepoDeliveries
	if clean && len(repos) == 0 {
		kept, err := a.keptCommit(ctx, receipt.UnchangedDelivery)
		if err != nil {
			failReceipt(receipt, plugin.ErrorEnvironment, "read earlier delivery: %v", err)
			receipt.UnchangedDelivery = ""
			return
		}
		receipt.Artifacts = []domain.Artifact{kept}
		repos = []domain.RepositoryDelivery{{RepoID: pull.PathClaims[0].RepoID, CommitSHA256: kept.SHA256}}
		receipt.DeliverySHA256, receipt.DeliveryBases = &kept.SHA256, pull.DeliveryBases
	} else if stopped {
		i := slices.IndexFunc(receipt.Artifacts, isCommit)
		repos = []domain.RepositoryDelivery{{RepoID: pull.PathClaims[0].RepoID, CommitSHA256: receipt.Artifacts[i].SHA256}}
	} else if delivered && len(repos) == 0 {
		repos = []domain.RepositoryDelivery{{RepoID: pull.PathClaims[0].RepoID, CommitSHA256: *receipt.DeliverySHA256}}
	} else if delivered {
		list := *receipt.DeliverySHA256 // the list without the files
		receipt.Artifacts = slices.DeleteFunc(receipt.Artifacts, func(a domain.Artifact) bool { return a.SHA256 == list })
	}
	delivery := domain.Artifact{}
	if files.SHA256 != "" || len(repos) > 1 {
		if delivery, err = a.putDelivery(repos, files.SHA256); err != nil {
			failReceipt(receipt, plugin.ErrorEnvironment, "store delivery manifest: %v", err)
			receipt.DeliverySHA256, receipt.UnchangedDelivery, receipt.RepoDeliveries = nil, "", nil
			return
		}
		receipt.Artifacts = append(receipt.Artifacts, delivery)
		receipt.RepoDeliveries = repos
		if !stopped { // a failed run names no delivery: L0 makes it from the list
			receipt.DeliverySHA256 = &delivery.SHA256
		}
	}
	if files.SHA256 != "" {
		receipt.Artifacts = append(append(receipt.Artifacts, files), stored...)
		receipt.BundleFiles = list
	}
	if clean {
		receipt.Outcome, receipt.ErrorClass, receipt.ErrorMessage = domain.RunSucceeded, "", ""
	}
	if changed {
		receipt.UnchangedDelivery = "" // other files are another delivery, also of a replayed patch
	}
}

// deliveredFiles unpacks the files of the delivery under review read-only below dir, and returns
// their paths and what to tell the reviewer.
func (a *agent) deliveredFiles(ctx context.Context, hash domain.Hash, dir string) ([]string, string, error) {
	dst := filepath.Join(dir, "delivered")
	paths, err := a.unpackBundle(ctx, hash, dst)
	if err == nil {
		err = makeReadOnly(dst)
	}
	if err != nil {
		return nil, "", fmt.Errorf("files of the delivery: %w", err)
	}
	return paths, "\nThe delivery also holds files, which are not in the branch. They are read-only in " + dst +
		": " + strings.Join(paths, ", ") + ". Judge them with the commit; you may cite their paths.\n", nil
}

// deliverBundle packs the output directory of a successful worker run into its receipt.
func (a *agent) deliverBundle(dir string, previous domain.Hash, answer string, receipt *kernel.RunReceipt) {
	if a.cfg.CASRoot == "" && a.cfg.CASPresigner == nil {
		failReceipt(receipt, plugin.ErrorEnvironment, "CASRoot is required to stage worker artifacts")
		return
	}
	manifest, files, list, err := a.putBundle(dir)
	switch {
	case err == nil && manifest.SHA256 == previous:
		receipt.UnchangedDelivery = previous
		failReceipt(receipt, plugin.ErrorFailure, "%s", withAnswer(domain.NoCommitMessage, answer))
	case errors.Is(err, domain.ErrEmptyBundle):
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
	manifest, files, list, err := a.putBundle(dir)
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
		"Name each place in your review exactly as written here, with one reason. An approval that leaves one out does not count. "+
		"One that may not be public is an ordinary finding with effect data_or_security.\n", place)
	for _, h := range hits {
		fmt.Fprintf(&b, "- %s %s\n", h.Place, h.What)
	}
	return b.String()
}

// tooManyExposed is the review of files with more hits than one review can judge.
func tooManyExposed(place string, hits []domain.Hit) string {
	return fmt.Sprintf("Finding: ordinary | data_or_security | %d | %s | These files leave for %s and hold %d places that may not be public, more than the %d one review can judge. "+
		"Remove what is not needed there: %s\nReview-Disposition: request_changes", len(hits), hits[0].Place, place, len(hits), domain.MaxHits, domain.HitList(hits))
}

// unnamed returns the hits whose place answer does not name as a whole word.
func unnamed(answer string, hits []domain.Hit) []domain.Hit {
	return slices.DeleteFunc(slices.Clone(hits), func(h domain.Hit) bool {
		return regexp.MustCompile(`(^|[^\p{L}\p{N}._/-])` + regexp.QuoteMeta(h.Place) + `($|\D)`).MatchString(answer)
	})
}

// earlierBundle unpacks the bundle that was reviewed before read-only below dir and tells the reviewer.
func (a *agent) earlierBundle(ctx context.Context, hash domain.Hash, dir string) string {
	dst := filepath.Join(dir, "reviewed")
	err := os.Mkdir(dst, 0o700)
	if err == nil {
		_, err = a.unpackBundle(ctx, hash, dst)
	}
	if err == nil {
		err = makeReadOnly(dst)
	}
	if err != nil {
		log.Printf("nodeagent: files of the earlier review: %v", err)
		return "\nThe files of the earlier review are not available here.\n"
	}
	return "\nWhat changed since the earlier review: compare with its files, read-only in " + dst + ".\n"
}

// makeReadOnly removes the write permission from everything below dir and from dir.
func makeReadOnly(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return makeDirectoryReadOnly(path)
		}
		return os.Chmod(path, 0o400)
	})
}

// stageReference unpacks the files of upstream items read-only below dir, the run's own temporary
// directory, and returns the reference with the place of each. The run goes on without files that
// cannot be fetched.
func (a *agent) stageReference(ctx context.Context, ref dispatch.Reference, dir string) string {
	text := ref.Text
	for _, hash := range ref.CheckOutputs {
		place := "output unavailable on this run"
		if domain.ValidDigest(hash) {
			content, err := a.store.get(ctx, a.cfg.CASRoot, a.client, hash)
			if err == nil {
				_, rest, _ := bytes.Cut(content, []byte{0})
				_, body, framed := bytes.Cut(rest, []byte{0})
				path := filepath.Join(dir, "check-"+string(hash)+".txt")
				if framed && os.WriteFile(path, body, 0o400) == nil {
					place = "output in " + path
				}
			}
		}
		text = strings.ReplaceAll(text, dispatch.CheckOutputMark(hash), place)
	}
	for _, id := range slices.Sorted(maps.Keys(ref.Files)) {
		dst := filepath.Join(dir, "upstream", domain.FleetPathSegment(string(id)))
		err := removeTree(dst) // of the run's part for another repository
		if err == nil {
			err = os.MkdirAll(dst, 0o700)
		}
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
	return cas.RetrySharing(func() error { return os.RemoveAll(dir) })
}

func (a *agent) putCommitBundle(ctx context.Context, root, base, tip string) (domain.Artifact, error) {
	args := []string{"format-patch", "--stdout", "--binary"}
	if base != "" {
		args = append(args, base+".."+tip)
	} else {
		args = append(args, "-1", tip)
	}
	patchOut, err := merge.RunGit(ctx, root, args...)
	if err != nil {
		return domain.Artifact{}, err
	}
	if strings.TrimSpace(patchOut) == "" {
		return domain.Artifact{}, errors.New("empty commit patch")
	}
	sanitized, status := a.scan(domain.ArtifactPatch, []byte(patchOut))
	if status == domain.ScanBlocked {
		return domain.Artifact{}, errors.New(domain.PatchWithheldSecretScan)
	}
	framed, digest := cas.Envelope(domain.ArtifactOther, 1, sanitized)
	return a.putArtifact(domain.ArtifactOther, framed, digest, "evidence", status)
}

func (a *agent) applyCommitFromBundles(ctx context.Context, repoRoot, wtPath, baseOID, commitOID, title string, bundles []domain.Hash) (string, error) {
	prefix := []byte("other\x001\x00")
	marker := []byte("From " + commitOID + " ")
	for _, hash := range bundles {
		content, err := a.store.get(ctx, a.cfg.CASRoot, a.client, hash)
		if err != nil {
			continue
		}
		raw, ok := bytes.CutPrefix(content, prefix)
		if !ok || !bytes.Contains(raw, marker) {
			continue
		}
		// Git am materializes the patch series, even if the repository has no
		// configured identity. Only the rewritten series is a worker replay.
		baseIdent, err := merge.RunGit(ctx, wtPath, "show", "-s", "--format=%cn%n%ce", baseOID)
		if err != nil {
			return "", err
		}
		name, email, _ := strings.Cut(strings.TrimSpace(baseIdent), "\n")
		hooks := "core.hooksPath=" + os.DevNull
		if _, err := merge.RunGitInput(ctx, wtPath, bytes.NewReader(raw), "-c", hooks,
			"-c", "committer.name="+name, "-c", "committer.email="+email,
			"-c", "commit.gpgsign=false", "am", "--3way"); err != nil {
			_, _ = merge.RunGit(ctx, wtPath, "am", "--abort")
			_, _ = merge.RunGit(ctx, wtPath, "reset", "--hard", baseOID)
			continue
		}
		head, err := rewriteBundleCommits(ctx, repoRoot, wtPath, baseOID, title)
		if err != nil {
			// Leave the applied files staged so the next worker can commit them.
			_, resetErr := merge.RunGit(ctx, wtPath, "-c", hooks, "reset", "--soft", baseOID)
			return "", errors.Join(err, resetErr)
		}
		return head, nil
	}
	return "", nil
}

func rewriteBundleCommits(ctx context.Context, repoRoot, worktree, base, title string) (string, error) {
	series, err := merge.RunGit(ctx, worktree, "rev-list", "--reverse", base+"..HEAD")
	if err != nil || series == "" {
		return "", err
	}
	identity, err := workerCommitIdentity(ctx, repoRoot)
	if err != nil {
		return "", err
	}
	parent := base
	commits := strings.Fields(series)
	for _, oid := range commits {
		parent, err = writeWorkerCommit(ctx, worktree, oid+"^{tree}", parent, identity, title, "",
			workerGitMessages(ctx, worktree, oid))
		if err != nil {
			return "", err
		}
	}
	_, err = merge.RunGit(ctx, worktree, "-c", "core.hooksPath="+os.DevNull,
		"update-ref", "HEAD", parent, commits[len(commits)-1])
	return parent, err
}

func stageCASBytes(casRoot string, digest domain.Hash, data []byte) error {
	if err := os.MkdirAll(casRoot, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(casRoot, string(digest))
	tmp, err := os.CreateTemp(casRoot, ".patch-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer cas.RetrySharing(func() error { return os.Remove(tmpName) })
	err = errors.Join(tmp.Chmod(0o600), cas.RestrictAccess(tmpName))
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return cas.RetrySharing(func() error { return os.Rename(tmpName, dst) })
}
