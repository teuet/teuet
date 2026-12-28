package nodeagent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) executeWorkerRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) kernel.RunReceipt {
	claims, roots := pull.PathClaims, a.repoRoots()
	for _, claim := range claims {
		if roots[claim.RepoID] == "" {
			return environmentFailure("repository %q is not configured on node %s", claim.RepoID, a.cfg.NodeID)
		}
	}
	if pull.DesignRun || (len(claims) <= 1 && len(pull.DeliverySHA256s) == 0) {
		return a.executeRuntimeRun(ctx, run, pull, roots)
	}
	receipt := kernel.RunReceipt{Outcome: domain.RunSucceeded}
	var tokens int64
	var tokenParts domain.TokenParts
	var shortcuts map[domain.Shortcut]string // of the first part, the only one that continues a session
	var cost float64
	basis := domain.BasisMeasured
	tokensKnown, costKnown := true, true
	// Paths that leave out a repository are no list of the delivery. Stats cover what this run
	// changed: L0 adds those of the deliveries whose entries are repeated (SPEC §4.9).
	pathsKnown, statsKnown := true, true
	patches := make(map[domain.ID]domain.Hash, len(pull.RepoIDs))
	patchesKnown := true
	changed := len(pull.DeliverySHA256s) == 0
	allMatching := len(claims) > 0
	var answers, comparisons []string
	replayOnly := len(pull.DeliverySHA256s) > 0
	// Repositories land in order, so the landed ones, which no claim names, come first. Their
	// entries are repeated.
	for _, id := range pull.RepoIDs {
		entry := domain.RepositoryDelivery{RepoID: id, CommitSHA256: pull.DeliverySHA256s[id]}
		if entry.CommitSHA256 != "" && !slices.ContainsFunc(claims, func(claim domain.PathClaim) bool { return claim.RepoID == id }) {
			receipt.RepoDeliveries = append(receipt.RepoDeliveries, entry)
			pathsKnown = false
			patch := pull.DeliveryPatchIdentities[id]
			if !domain.ValidDigest(patch) {
				patch = a.commitPatchIdentity(ctx, roots[id], entry.CommitSHA256)
			}
			if patch != "" {
				patches[id] = patch
			} else {
				patchesKnown = false
			}
		}
	}
	for i, claim := range claims {
		earlier := pull.DeliverySHA256s[claim.RepoID]
		partRun := run
		if i > 0 {
			// Only the first part continues the session; every part keeps its worktree (SPEC §8.7).
			partRun.SessionID = ""
		}
		scopeNote := "\n\nFor this run, implement only the changes for repository " + string(claim.RepoID) + "."
		one := pull
		one.ReviewArtifact = earlier
		one.Brief += scopeNote
		if partRun.ResumeBriefDelta != "" {
			partRun.ResumeBriefDelta += scopeNote
		}
		one.PathClaims = []domain.PathClaim{claim}
		part := a.executeRuntimeRun(ctx, partRun, one, roots)
		if i == 0 {
			tokenParts, shortcuts = part.TokenParts, part.Shortcuts
			// Also of a part that failed or repeats its commit: the next round goes on in it.
			receipt.SessionID, receipt.WorktreePath, receipt.ContextTokens = part.SessionID, part.WorktreePath, part.ContextTokens
		} else {
			tokenParts = tokenParts.Add(part.TokenParts)
		}
		repeated := earlier != "" && strings.HasPrefix(part.ErrorMessage, domain.NoCommitMessage) && !pull.CanRedeliver
		unchanged := pull.CanRedeliver && part.DeliverySHA256 != nil && *part.DeliverySHA256 == earlier
		if part.Tokens == nil {
			tokensKnown = false
		} else {
			tokens += *part.Tokens
		}
		if part.Cost == nil || part.CostBasis == nil {
			costKnown = false
		} else {
			cost += *part.Cost
			if *part.CostBasis == domain.BasisEstimated {
				basis = domain.BasisEstimated
			}
		}
		if repeated {
			message, comparison, _ := strings.Cut(part.ErrorMessage, "\nCompared tip ")
			comparisons = append(comparisons, comparison+" in repository "+string(claim.RepoID))
			if part.UnchangedDelivery == earlier {
				if answer, ok := strings.CutPrefix(message, domain.NoCommitMessage+": "); ok {
					answers = append(answers, answer)
				}
			} else {
				allMatching = false
			}
			// The rework is about another repository: this one keeps its commit.
			kept, err := a.keptCommit(ctx, earlier)
			if err != nil {
				return environmentFailure("read earlier delivery of repository %s: %v", claim.RepoID, err)
			}
			keptPatch := pull.DeliveryPatchIdentities[claim.RepoID]
			if !domain.ValidDigest(keptPatch) {
				keptPatch = a.commitPatchIdentity(ctx, roots[claim.RepoID], kept.SHA256)
			}
			part = kernel.RunReceipt{
				Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{kept}, DeliverySHA256: &kept.SHA256,
				PatchIdentity: keptPatch,
			}
		} else {
			changed = true
			replayed := earlier != "" && part.UnchangedDelivery == earlier
			replayOnly = replayOnly && replayed
			if answer, ok := strings.CutPrefix(part.ErrorMessage, replayAnswer+": "); replayed && ok {
				answers = append(answers, answer)
			}
		}
		if part.Outcome != domain.RunSucceeded {
			receipt.Outcome, receipt.ErrorClass = part.Outcome, part.ErrorClass
			receipt.ErrorMessage, receipt.RetryAt = part.ErrorMessage, part.RetryAt
			receipt.Artifacts = append(receipt.Artifacts, part.Artifacts...)
			for _, art := range part.Artifacts {
				if art.Type == domain.ArtifactCommit {
					receipt.RepoDeliveries = append(receipt.RepoDeliveries, domain.RepositoryDelivery{
						RepoID: claim.RepoID, CommitSHA256: art.SHA256,
					})
					break
				}
			}
			break
		}
		if part.DeliverySHA256 == nil {
			if i == 0 && len(pull.DeliverySHA256s) == 0 && hasDesignArtifact(part.Artifacts) {
				return part
			}
			receipt = environmentFailure("worker did not pin a commit for repository %s", claim.RepoID)
			break
		}
		receipt.RepoDeliveries = append(receipt.RepoDeliveries, domain.RepositoryDelivery{
			RepoID: claim.RepoID, CommitSHA256: *part.DeliverySHA256,
		})
		if unchanged {
			part.PatchIdentity = pull.DeliveryPatchIdentities[claim.RepoID]
		}
		if part.PatchIdentity != "" {
			patches[claim.RepoID] = part.PatchIdentity
		} else {
			patchesKnown = false
		}
		receipt.Artifacts = append(receipt.Artifacts, part.Artifacts...)
		pathsKnown = pathsKnown && len(part.ChangedPaths) > 0
		for _, p := range part.ChangedPaths {
			receipt.ChangedPaths = append(receipt.ChangedPaths, path.Join(pull.RepoDirs[claim.RepoID], p))
		}
		statsKnown = statsKnown && (repeated || unchanged || len(part.FileStats) > 0)
		for _, stat := range part.FileStats {
			stat.Path = path.Join(pull.RepoDirs[claim.RepoID], stat.Path)
			receipt.FileStats = append(receipt.FileStats, stat)
		}
		if part.PatchWithheld != "" && receipt.PatchWithheld == "" {
			receipt.PatchWithheld = part.PatchWithheld
		}
	}
	if !changed && receipt.Outcome == domain.RunSucceeded {
		message := domain.NoCommitMessage
		if allMatching && len(receipt.RepoDeliveries) == len(pull.RepoIDs) {
			receipt.UnchangedDelivery = domain.SHA256Hex(plugin.DeliveryManifest(receipt.RepoDeliveries))
			message = withAnswer(message, strings.Join(answers, "\n"))
		}
		failReceipt(&receipt, plugin.ErrorFailure, "%s\nCompared tip %s", message, strings.Join(comparisons, "\nCompared tip "))
	}
	receipt.TokenParts, receipt.Shortcuts = tokenParts, shortcuts
	if tokensKnown {
		receipt.Tokens = &tokens
	}
	if costKnown {
		receipt.Cost, receipt.CostBasis = &cost, &basis
	}
	if !pathsKnown {
		receipt.ChangedPaths = nil
	}
	if !statsKnown {
		receipt.FileStats = nil
	}
	if receipt.Outcome != domain.RunSucceeded {
		receipt.ChangedPaths, receipt.FileStats = nil, nil
		receipt.RepoDeliveries = slices.DeleteFunc(receipt.RepoDeliveries, func(rd domain.RepositoryDelivery) bool {
			return !slices.ContainsFunc(receipt.Artifacts, func(a domain.Artifact) bool {
				return a.SHA256 == rd.CommitSHA256 && a.Type == domain.ArtifactCommit
			})
		})
		return receipt
	}
	artifact, err := a.putDelivery(receipt.RepoDeliveries)
	if err != nil {
		failReceipt(&receipt, plugin.ErrorEnvironment, "store delivery manifest: %v", err)
		receipt.RepoDeliveries = nil
		return receipt
	}
	receipt.Artifacts = append(receipt.Artifacts, artifact)
	receipt.DeliverySHA256 = &artifact.SHA256
	if patchesKnown && len(patches) == len(receipt.RepoDeliveries) && len(patches) > 0 {
		receipt.PatchIdentity = merge.ManifestPatchIdentity(patches)
		receipt.RepoPatchIdentities = patches
		if replayOnly {
			var previous []domain.RepositoryDelivery
			for _, id := range pull.RepoIDs {
				previous = append(previous, domain.RepositoryDelivery{RepoID: id, CommitSHA256: pull.DeliverySHA256s[id]})
			}
			receipt.UnchangedDelivery = domain.SHA256Hex(plugin.DeliveryManifest(previous))
			receipt.ErrorMessage = withAnswer(replayAnswer, strings.Join(answers, "\n"))
		}
	}
	return receipt
}

// commitPatchIdentity computes the patch identity of a single-parent kept or landed commit.
func (a *agent) commitPatchIdentity(ctx context.Context, root string, artifact domain.Hash) domain.Hash {
	if root == "" || artifact == "" || a.cfg.CASRoot == "" {
		return ""
	}
	oid, err := plugin.ReadCommit(a.cfg.CASRoot, artifact)
	if err != nil || !domain.ValidOID(oid) {
		return ""
	}
	line, err := merge.RunGit(ctx, root, "rev-list", "--parents", "-n", "1", oid)
	if err != nil {
		return ""
	}
	fields := strings.Fields(line)
	if len(fields) != 2 {
		return ""
	}
	return merge.PatchIdentity(ctx, root, fields[1], oid)
}

// keptCommit is the stored commit artifact of an earlier delivery.
func (a *agent) keptCommit(ctx context.Context, earlier domain.Hash) (domain.Artifact, error) {
	oid, err := a.readCommit(ctx, earlier)
	if err != nil {
		return domain.Artifact{}, err
	}
	return a.putCommit(oid)
}

func hasDesignArtifact(arts []domain.Artifact) bool {
	return slices.ContainsFunc(arts, func(art domain.Artifact) bool { return art.Type == domain.ArtifactDesign })
}

const replayAnswer = "The worker replayed the same patch on a newer base"

// matchesDeliveryReplay compares trees on the base shared by the retained tip and current target.
func (a *agent) matchesDeliveryReplay(ctx context.Context, pull kernel.PullLeaseResult, repo, worktree, fork, tip, prior string) bool {
	root := repo
	expected, err := replay(ctx, repo, fork, prior)
	if err != nil && len(pull.CommitBundles) != 0 {
		if _, missing := resolveLocalRef(ctx, repo, prior+"^{commit}"); missing == nil {
			return false
		}
		var remove func()
		root, remove, err = scratchWorktree(ctx, repo, fork)
		if err != nil {
			return false
		}
		defer remove()
		expected, err = a.applyCommitFromBundles(ctx, repo, root, fork, prior, pull.Title, pull.CommitBundles)
	}
	if err != nil || expected == "" {
		return false
	}
	want, err := resolveLocalRef(ctx, root, expected+"^{tree}")
	if err != nil {
		return false
	}
	got, err := resolveLocalRef(ctx, worktree, tip+"^{tree}")
	return err == nil && got == want
}

// newerReplayPatch proves that replaying added target history without changing the patch.
func newerReplayPatch(ctx context.Context, worktree, fork, tip, prior string) domain.Hash {
	oldBase, err := gitLine(ctx, worktree, "merge-base", fork, prior)
	if err != nil || oldBase == fork {
		return ""
	}
	patch := merge.PatchIdentity(ctx, worktree, fork, tip)
	if patch != merge.PatchIdentity(ctx, worktree, oldBase, prior) {
		return ""
	}
	return patch
}

// finishWorkerDelivery classifies the checkout once and records a delivery or stopped work.
func (a *agent) finishWorkerDelivery(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, wt Worktree,
	bundled, resumed bool, repoRoot, outputDir, output, base, preHEAD, prior, replayed, priorDraft string, receipt *kernel.RunReceipt) {
	succeeded := receipt.Outcome == domain.RunSucceeded
	canRecord := a.cfg.CASRoot != "" || a.cfg.CASPresigner != nil
	designText, design := designRequest(output)
	if bundled {
		if !succeeded || !canRecord || run.DossierID == nil {
			return
		}
		switch {
		case design && dirEmpty(outputDir):
			a.attachDesignArtifact(designText, receipt)
		case pull.DesignRun && !dirEmpty(outputDir):
			failReceipt(receipt, plugin.ErrorFailure, "worker touched the repository during a design run")
		case pull.DesignRun:
			failReceipt(receipt, plugin.ErrorFailure, "design run did not end with %s", dispatch.DesignReviewRequestLine)
		default:
			previous := pull.ReviewArtifact
			if pull.CanRedeliver {
				previous = ""
			}
			a.deliverBundle(outputDir, previous, output, receipt)
		}
		return
	}

	tip, err := merge.RunGit(ctx, wt.Path, "rev-parse", "--verify", "HEAD^{commit}")
	tip = strings.TrimSpace(tip)
	if resumed && prior == "" && run.Cause == domain.RunCauseGoalChanged && tip != preHEAD {
		// An untouched commit answers the new goal; only a replay of a recorded one does not.
		_, digest := cas.CommitEnvelope(preHEAD)
		if recorded, readErr := a.readCommit(ctx, digest); readErr == nil {
			prior = recorded
		}
	}
	newCommit := err == nil && tip != cmp.Or(base, preHEAD) && tip != prior && tip != replayed
	fork := base
	var replayPatch domain.Hash
	if (resumed || replayed != "" && run.Cause == domain.RunCauseFailedCheck) && base != "" && err == nil {
		if shared, forkErr := gitLine(ctx, wt.Path, "merge-base", base, tip); forkErr == nil {
			fork = shared
			// The protected ref may have advanced past an untouched checkout.
			newCommit = newCommit && tip != fork
			if prior != "" && (tip == replayed || newCommit && a.matchesDeliveryReplay(ctx, pull, repoRoot, wt.Path, fork, tip, prior)) {
				replayed, newCommit = tip, false
				if succeeded && !pull.CanRedeliver && run.Cause == domain.RunCauseFailedCheck {
					replayPatch = newerReplayPatch(ctx, wt.Path, fork, tip, prior)
					newCommit = replayPatch != ""
				}
			}
		}
	}
	designOnly := pull.DesignRun || (design && err == nil && !newCommit)
	manager, realWorktree := a.worktrees.(*gitWorktreeManager)
	if realWorktree && succeeded && err == nil && !designOnly {
		var captured string
		captured, err = snapshotWorker(ctx, wt, repoRoot, tip, priorDraft, prior, replayed, pull.Title)
		if captured != tip {
			replayPatch = ""
		}
		newCommit, tip = newCommit || captured != tip, captured
	}
	if replayPatch != "" {
		base = fork
	}
	if a.worktrees != nil {
		changedPaths := a.worktrees.ChangedPaths
		if realWorktree && base != "" {
			changedPaths = func(ctx context.Context, path string) ([]string, error) {
				return changedPathsFrom(ctx, path, base)
			}
		}
		receipt.ChangedPaths, _ = changedPaths(ctx, wt.Path)
	}
	if errors.Is(err, errWorkerCommitMetadata) {
		failReceipt(receipt, plugin.ErrorFailure, "record worker delivery: %v", err)
		return
	}
	root := wt.Path
	if realWorktree && repoRoot != "" && err == nil && !designOnly {
		wt.Branch = fleetBranch(worktreeOwner(run), run.ID)
		if publishErr := manager.publishWorker(ctx, repoRoot, wt); publishErr != nil {
			err = fmt.Errorf("publish worker branch: %w", publishErr)
		} else {
			root = repoRoot
		}
	}
	if !canRecord {
		return
	}
	stopped := receipt.Outcome == domain.RunFailed && receipt.ErrorClass == string(plugin.ErrorFailure)
	switch {
	case succeeded && run.DossierID == nil:
		return
	case succeeded && designOnly:
		status, statusErr := merge.RunGit(ctx, wt.Path, "status", "--porcelain", "--untracked-files=all")
		switch {
		case err != nil || newCommit || statusErr != nil || status != "":
			failReceipt(receipt, plugin.ErrorFailure, "worker touched the repository during a design run")
		case design:
			a.attachDesignArtifact(designText, receipt)
		default:
			failReceipt(receipt, plugin.ErrorFailure, "design run did not end with %s", dispatch.DesignReviewRequestLine)
		}
		return
	case stopped && !pull.DesignRun:
		receipt.ErrorMessage = withAnswer(receipt.ErrorMessage, output)
		if err != nil || !newCommit {
			return
		}
		base = cmp.Or(base, preHEAD)
	case !succeeded:
		return
	}

	matching := succeeded && err == nil && matchesDeliveryCommit(ctx, root, tip, prior)
	if matching {
		status, statusErr := merge.RunGit(ctx, wt.Path, "status", "--porcelain", "--untracked-files=all")
		matching = statusErr == nil && status == ""
		newCommit = newCommit && !matching
	}
	repeated := !newCommit && pull.CanRedeliver && prior != "" && (matching || tip == prior || tip == replayed)
	if err == nil && !newCommit && !repeated {
		if matching {
			receipt.UnchangedDelivery = pull.ReviewArtifact
		}
		failReceipt(receipt, plugin.ErrorFailure, "%s\nCompared tip %s with earlier delivery %s on base %s",
			withAnswer(domain.NoCommitMessage, output), tip, cmp.Or(prior, "unavailable"), cmp.Or(fork, preHEAD, "unavailable"))
		return
	}
	if repeated {
		tip = prior
	}
	var art domain.Artifact
	if err == nil {
		art, err = a.putCommit(tip)
	}
	if err != nil {
		if succeeded {
			failReceipt(receipt, plugin.ErrorEnvironment, "record worker delivery: %v", err)
		}
		return
	}
	receipt.Artifacts = []domain.Artifact{art}
	if succeeded {
		receipt.DeliverySHA256 = &art.SHA256
		if repeated {
			receipt.ChangedPaths = nil
			return
		}
		if replayPatch != "" {
			receipt.UnchangedDelivery = pull.ReviewArtifact
			receipt.ErrorMessage = withAnswer(replayAnswer, output)
			receipt.PatchIdentity = replayPatch
		} else {
			receipt.PatchIdentity = merge.PatchIdentity(ctx, root, base, tip)
		}
	}
	if stopped || len(pull.RepoIDs) > 1 {
		if bundle, err := a.putCommitBundle(ctx, root, base, tip); err == nil {
			receipt.Artifacts = append(receipt.Artifacts, bundle)
		}
	}
	a.describeChange(ctx, root, tip, base, receipt)
}

func matchesDeliveryCommit(ctx context.Context, root, tip, prior string) bool {
	if prior == "" {
		return false
	}
	if tip == prior {
		return true
	}
	out, err := merge.RunGit(ctx, root, "show", "--no-patch", "--no-show-signature", "--format=%T %P", tip, prior)
	first, second, ok := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	return err == nil && ok && first == second
}

// snapshotWorker keeps an existing commit when it already represents the files.
// Plumbing commands also work when Git has a rebase or cherry-pick in progress.
func snapshotWorker(ctx context.Context, wt Worktree, repoRoot, head, priorDraft, prior, replayed, title string) (string, error) {
	worktree := wt.Path
	hooks := "core.hooksPath=" + os.DevNull
	if _, err := merge.RunGit(ctx, worktree, "-c", hooks, "add", "--all"); err != nil {
		return head, err
	}
	tree, err := merge.RunGit(ctx, worktree, "-c", hooks, "write-tree")
	if err != nil {
		return head, err
	}
	headTree, err := merge.RunGit(ctx, worktree, "rev-parse", head+"^{tree}")
	if err != nil || tree == headTree {
		return head, err
	}
	draft := commitDraft(wt.CommonGitDir)
	if draft == priorDraft {
		draft = ""
	}
	identity, err := workerCommitIdentity(ctx, repoRoot)
	if err != nil {
		return head, err
	}
	oid, err := writeWorkerCommit(ctx, worktree, strings.TrimSpace(tree), head, identity,
		cleanCommitDraft(ctx, worktree, draft),
		cleanCommitDraft(ctx, worktree, readCommitDraft(wt.CommonGitDir, "MERGE_MSG")),
		workerCommitMessage(ctx, worktree, "REBASE_HEAD", "CHERRY_PICK_HEAD", prior),
		workerCommitMessage(ctx, repoRoot, prior),
		workerCommitMessage(ctx, worktree, replayed),
		title)
	if err != nil {
		return head, err
	}
	_, err = merge.RunGit(ctx, worktree, "-c", hooks, "update-ref", "HEAD", oid, head)
	return oid, err
}

func commitDraft(gitDir string) string {
	return readCommitDraft(gitDir, "COMMIT_EDITMSG")
}

func readCommitDraft(gitDir, filename string) string {
	if gitDir == "" {
		return ""
	}
	draft := filepath.Join(gitDir, filename)
	if info, err := os.Lstat(draft); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	raw, _ := os.ReadFile(draft)
	return strings.TrimSpace(string(raw))
}
