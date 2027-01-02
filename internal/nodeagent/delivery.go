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
	"unicode/utf8"

	"github.com/teuet/teuet/internal/cas"
	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) executeWorkerRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) kernel.RunReceipt {
	receipt := a.executeWorkerCommits(ctx, run, pull)
	if len(pull.PathClaims) > 0 && pull.Place == "" {
		a.deliverFiles(ctx, run, pull, &receipt)
	}
	return receipt
}

func (a *agent) executeWorkerCommits(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult) kernel.RunReceipt {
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
	changed, withdrawn := false, false
	allMatching := len(claims) > 0
	var answers, comparisons []string
	replayOnly := len(pull.DeliverySHA256s) > 0
	receipt.DeliveryBases = make(map[domain.ID]string, len(pull.RepoIDs))
	for i, claim := range claims {
		earlier := cmp.Or(pull.EarlierCommits[claim.RepoID], pull.DeliverySHA256s[claim.RepoID])
		partRun := run
		if i > 0 {
			// Only the first part continues the session; every part keeps its worktree (SPEC §8.7).
			partRun.SessionID = ""
		}
		scopeNote := "\n\nFor this run, implement only the changes for repository " + string(claim.RepoID) + "."
		one := pull
		one.ReviewArtifact = pull.DeliverySHA256s[claim.RepoID]
		one.Brief += scopeNote
		if partRun.ResumeBriefDelta != "" {
			partRun.ResumeBriefDelta += scopeNote
		}
		one.PathClaims = []domain.PathClaim{claim}
		part := a.executeRuntimeRun(ctx, partRun, one, roots)
		if i == 0 {
			tokenParts, shortcuts = part.TokenParts, part.Shortcuts
			receipt.UsageScope = part.UsageScope
			// Also of a part that failed or repeats its commit: the next round goes on in it.
			receipt.SessionID, receipt.WorktreePath, receipt.ContextTokens = part.SessionID, part.WorktreePath, part.ContextTokens
		} else if part.Outcome != domain.RunCancelled || part.Tokens != nil || part.TokenParts != (domain.TokenParts{}) {
			tokenParts = tokenParts.Add(part.TokenParts)
			receipt.UsageScope = domain.UsageScopeRun
		}
		repeated := earlier != "" && strings.HasPrefix(part.ErrorMessage, domain.NoCommitMessage)
		if part.Tokens == nil {
			tokensKnown = false
		} else {
			tokens += *part.Tokens
			receipt.Tokens = &tokens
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
			if answer, ok := strings.CutPrefix(message, domain.NoCommitMessage+": "); ok {
				answers = append(answers, answer)
			}
			allMatching = allMatching && part.UnchangedDelivery == earlier
			withdrawn = withdrawn || part.Outcome == domain.RunSucceeded
			// The rework is about another repository: this one keeps its commit.
			kept, err := a.keptCommit(ctx, earlier)
			if err != nil {
				failReceipt(&receipt, plugin.ErrorEnvironment, "read earlier delivery of repository %s: %v", claim.RepoID, err)
				break
			}
			keptPatch := pull.DeliveryPatchIdentities[claim.RepoID]
			if !domain.ValidDigest(keptPatch) {
				keptPatch = a.commitPatchIdentity(ctx, roots[claim.RepoID], kept.SHA256)
			}
			part = kernel.RunReceipt{
				Outcome: domain.RunSucceeded, Artifacts: []domain.Artifact{kept}, DeliverySHA256: &kept.SHA256,
				PatchIdentity: keptPatch, DeliveryBases: pull.DeliveryBases,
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
			receipt.Commits = append(receipt.Commits, part.Commits...)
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
		if part.PatchIdentity != "" {
			patches[claim.RepoID] = part.PatchIdentity
		} else {
			patchesKnown = false
		}
		if base := part.DeliveryBases[claim.RepoID]; base != "" {
			receipt.DeliveryBases[claim.RepoID] = base
		}
		receipt.Artifacts = append(receipt.Artifacts, part.Artifacts...)
		receipt.Commits = append(receipt.Commits, part.Commits...)
		pathsKnown = pathsKnown && len(part.ChangedPaths) > 0
		for _, p := range part.ChangedPaths {
			receipt.ChangedPaths = append(receipt.ChangedPaths, path.Join(pull.RepoDirs[claim.RepoID], p))
		}
		statsKnown = statsKnown && (repeated || len(part.FileStats) > 0)
		for _, stat := range part.FileStats {
			stat.Path = path.Join(pull.RepoDirs[claim.RepoID], stat.Path)
			receipt.FileStats = append(receipt.FileStats, stat)
		}
		if part.PatchWithheld != "" && receipt.PatchWithheld == "" {
			receipt.PatchWithheld = part.PatchWithheld
		}
	}
	// A delivery covers every repository, so withdrawing the commit of one withdraws it.
	withdrawn = withdrawn && receipt.Outcome == domain.RunSucceeded
	if (withdrawn || !changed) && receipt.Outcome == domain.RunSucceeded {
		if allMatching && len(receipt.RepoDeliveries) == len(pull.RepoIDs) {
			receipt.UnchangedDelivery = domain.SHA256Hex(plugin.DeliveryManifest(receipt.RepoDeliveries, pull.DeliveryFiles))
		}
		message := withAnswer(domain.NoCommitMessage, strings.Join(answers, "\n"))
		failReceipt(&receipt, plugin.ErrorFailure, "%s\nCompared tip %s", message, strings.Join(comparisons, "\nCompared tip "))
	}
	if withdrawn {
		// The receipt carries nothing of the delivery.
		receipt.Outcome, receipt.ErrorClass = domain.RunSucceeded, ""
		receipt.Artifacts, receipt.RepoDeliveries, receipt.DeliveryBases = nil, nil, nil
		receipt.PatchWithheld, pathsKnown, statsKnown = "", false, false
	}
	receipt.TokenParts, receipt.Shortcuts = tokenParts, shortcuts
	// An interrupted part may have no reading of its own. Keep the usage
	// already reported by the earlier repositories in this lease.
	if !tokensKnown && receipt.Outcome != domain.RunCancelled && ctx.Err() == nil {
		receipt.Tokens = nil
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
	if withdrawn {
		return receipt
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
	artifact, err := a.putDelivery(receipt.RepoDeliveries, "")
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
			receipt.UnchangedDelivery = domain.SHA256Hex(plugin.DeliveryManifest(previous, pull.DeliveryFiles))
			receipt.ErrorMessage = withAnswer(replayAnswer, strings.Join(answers, "\n"))
		}
	}
	return receipt
}

// commitPatchIdentity computes the patch identity of a single-parent kept commit.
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

// matchesDeliveryReplay compares trees and non-empty commit messages on the base
// shared by the retained tip and current target.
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
	if err != nil || got != want {
		return false
	}
	wantMessages, err := nonEmptyCommitMessages(ctx, root, fork, expected)
	if err != nil {
		return false
	}
	gotMessages, err := nonEmptyCommitMessages(ctx, worktree, fork, tip)
	return err == nil && slices.Equal(gotMessages, wantMessages)
}

// nonEmptyCommitMessages returns trimmed commit messages of non-merge commits in base..tip
// that change the tree, so an empty commit adds no work while a rewritten message does.
func nonEmptyCommitMessages(ctx context.Context, root, base, tip string) ([]string, error) {
	out, err := merge.RunGit(ctx, root, "log", "--no-merges", "--no-show-signature", "-z", "--format=%B", base+".."+tip, "--", ":/")
	if err != nil || out == "" {
		return nil, err
	}
	parts := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for i, msg := range parts {
		parts[i] = strings.TrimSpace(msg)
	}
	return parts, nil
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

const writerStartFile = "teuet-writer"

// A clean checkout alone cannot tell whether the lost run committed anything or
// just inherited a previous round's work. Keep the starting tip with the clone.
func (a *agent) prepareWorker(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, w *runtimeWorkspace) (kernel.RunReceipt, bool) {
	if w.preHEAD == "" {
		w.preHEAD, _ = resolveLocalRef(ctx, w.wt.Path, "HEAD")
	}
	w.patchBase = w.preHEAD
	if w.resumed {
		// Measure the full delivery against the target, including work from earlier rounds.
		w.patchBase = ""
		if ref := pull.BaseRefs[w.repoID]; ref != "" {
			w.patchBase, _ = resolveLocalRef(ctx, w.repoRoot, ref+"^{commit}")
		}
	}
	if _, ok := a.worktrees.(*gitWorktreeManager); !ok || pull.DesignRun || w.wt.CommonGitDir == "" {
		return kernel.RunReceipt{}, false
	}
	start := cmp.Or(w.replayedOID, w.preHEAD)
	var receipt kernel.RunReceipt
	if w.lostStart != "" && w.patchBase != "" {
		receipt = kernel.RunReceipt{Outcome: domain.RunSucceeded, WorktreePath: w.wt.Path}
		a.finishWorkerDelivery(ctx, run, pull, *w, "", &receipt)
		if receipt.DeliverySHA256 != nil || receipt.Outcome != domain.RunSucceeded {
			setZeroCost(&receipt)
			start = w.lostStart // the receipt can be lost again
		} else {
			receipt = kernel.RunReceipt{}
		}
	}
	w.lostStart = ""
	path := filepath.Join(w.wt.CommonGitDir, writerStartFile)
	if err := writePrivateFile(path, []byte(string(run.ID)+"\n"+start)); err != nil {
		return environmentFailure("record starting commit: %v", err), true
	}
	return receipt, receipt.Outcome != ""
}

func lostWriterStart(ctx context.Context, wt Worktree, priorRun domain.ID) string {
	id, start, _ := strings.Cut(readGitFile(wt.CommonGitDir, writerStartFile), "\n")
	if id != string(priorRun) || !domain.ValidOID(start) {
		return ""
	}
	head, err := resolveLocalRef(ctx, wt.Path, "HEAD")
	if err != nil || head == start || sameTree(ctx, wt.Path, head, start) {
		return ""
	}
	for _, name := range []string{"rebase-merge", "rebase-apply", "sequencer", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "BISECT_LOG"} {
		if _, err := os.Lstat(filepath.Join(wt.CommonGitDir, name)); !errors.Is(err, os.ErrNotExist) {
			return ""
		}
	}
	status, err := merge.RunGit(ctx, wt.Path, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil || status != "" {
		return ""
	}
	return start
}

// finishWorkerDelivery classifies the checkout once and records a delivery or stopped work.
func (a *agent) finishWorkerDelivery(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, w runtimeWorkspace, output string, receipt *kernel.RunReceipt) {
	wt, bundled, resumed, repoRoot, outputDir := w.wt, w.bundled, w.resumed, w.repoRoot, w.outputDir
	base, preHEAD, prior, replayed, superseded := w.patchBase, w.preHEAD, w.priorDeliveryOID, w.replayedOID, w.supersededHEAD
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
			a.deliverBundle(outputDir, pull.ReviewArtifact, output, receipt)
		}
		return
	}

	tip, err := merge.RunGit(ctx, wt.Path, "rev-parse", "--verify", "HEAD^{commit}")
	tip = strings.TrimSpace(tip)
	earlier := pull.ReviewArtifact
	for _, claim := range pull.PathClaims {
		if hash := pull.EarlierCommits[claim.RepoID]; hash != "" {
			if oid, readErr := a.readCommit(ctx, hash); readErr == nil {
				earlier, prior = hash, oid
				_ = ensureCommit(ctx, wt.Path, repoRoot, oid) // without it no comparison matches
			}
		}
	}
	newCommit := err == nil && tip != cmp.Or(base, preHEAD) && tip != prior && tip != replayed &&
		(superseded == "" || !matchesDeliveryCommit(ctx, wt.Path, tip, superseded))
	fork := base
	var replayPatch domain.Hash
	if (resumed || prior != "") && base != "" && err == nil {
		if shared, forkErr := gitLine(ctx, wt.Path, "merge-base", base, tip); forkErr == nil {
			fork = shared
			// The protected ref may have advanced past an untouched checkout.
			newCommit = newCommit && tip != fork
			if prior != "" && tip != prior &&
				(tip == replayed || a.matchesDeliveryReplay(ctx, pull, repoRoot, wt.Path, fork, tip, prior)) {
				replayed, newCommit = tip, false
				if succeeded && tip != fork && run.Cause == domain.RunCauseFailedCheck {
					replayPatch = newerReplayPatch(ctx, wt.Path, fork, tip, prior)
					newCommit = replayPatch != ""
				}
			}
		}
	}
	designOnly := pull.DesignRun || (design && err == nil && !newCommit)
	manager, realWorktree := a.worktrees.(*gitWorktreeManager)
	if realWorktree && succeeded && err == nil && !designOnly && w.lostStart == "" {
		var captured string
		captured, err = snapshotWorker(ctx, wt, repoRoot, tip, w.priorDraft, prior, replayed, pull.Title, output)
		if captured != tip {
			replayPatch = ""
		}
		newCommit, tip = newCommit || captured != tip, captured
	}
	matching := false
	if succeeded && err == nil && !designOnly {
		matching = prior != "" && (tip == replayed && replayPatch == "" || matchesDeliveryCommit(ctx, wt.Path, tip, prior))
		if newCommit && realWorktree {
			// A snapshot can restore the superseded files with the repair as its parent.
			newCommit = !sameTree(ctx, wt.Path, tip, cmp.Or(fork, preHEAD)) &&
				!sameTree(ctx, wt.Path, tip, superseded)
		}
	}
	if w.lostStart != "" && (!newCommit || matching) {
		return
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
		wt.Branch = domain.FleetBranch(worktreeOwner(run), run.ID)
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

	if succeeded && err == nil && (matching || !newCommit) {
		withdrawn := !matching && prior != "" && sameTree(ctx, root, tip, fork) &&
			holdsWork(ctx, wt.Path, fork, cmp.Or(replayed, preHEAD))
		if matching || withdrawn {
			status, statusErr := merge.RunGit(ctx, wt.Path, "status", "--porcelain", "--untracked-files=all")
			clean := statusErr == nil && status == ""
			withdrawn = withdrawn && clean
			if matching && clean {
				receipt.UnchangedDelivery = earlier
			}
		}
		comparison := fmt.Sprintf("Compared tip %s with earlier delivery %s on base %s",
			tip, cmp.Or(prior, "unavailable"), cmp.Or(fork, preHEAD, "unavailable"))
		if matching {
			comparison += " (delivery unchanged)"
		}
		failReceipt(receipt, plugin.ErrorFailure, "%s\n%s",
			withAnswer(domain.NoCommitMessage, output), comparison)
		if withdrawn {
			receipt.Outcome, receipt.ErrorClass = domain.RunSucceeded, ""
		}
		return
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
		if replayPatch != "" {
			receipt.UnchangedDelivery = earlier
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
	a.describeChange(ctx, root, tip, base, art.SHA256, receipt)
	if fork, err := gitLine(ctx, root, "merge-base", base, tip); err == nil && len(pull.PathClaims) > 0 {
		receipt.DeliveryBases = map[domain.ID]string{pull.PathClaims[0].RepoID: fork}
	}
}

// holdsWork reports whether tip has commits of its own beyond fork.
func holdsWork(ctx context.Context, root, fork, tip string) bool {
	shared, err := gitLine(ctx, root, "merge-base", fork, tip)
	return err == nil && shared != tip
}

func sameTree(ctx context.Context, root, left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	out, err := merge.RunGit(ctx, root, "diff", "--quiet", left, right, "--")
	return err == nil && out == ""
}

func matchesDeliveryCommit(ctx context.Context, root, tip, prior string) bool {
	if prior == "" {
		return false
	}
	if tip == prior {
		return true
	}
	out, err := merge.RunGit(ctx, root, "log", "--no-walk=unsorted", "--no-show-signature", "-z", "--format=%T %P%n%B", tip, prior, "--")
	first, second, ok := strings.Cut(strings.TrimSuffix(out, "\x00"), "\x00")
	return err == nil && ok && !strings.ContainsRune(second, 0) && strings.TrimSpace(first) == strings.TrimSpace(second)
}

// snapshotWorker keeps an existing commit when it already represents the files.
// Plumbing commands also work when Git has a rebase or cherry-pick in progress.
func snapshotWorker(ctx context.Context, wt Worktree, repoRoot, head, priorDraft, prior, replayed, title, answer string) (string, error) {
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
	messages := []string{
		cleanCommitDraft(ctx, worktree, draft),
		cleanCommitDraft(ctx, worktree, readGitFile(wt.CommonGitDir, "MERGE_MSG")),
	}
	messages = append(messages, workerGitMessages(ctx, worktree, "REBASE_HEAD", "CHERRY_PICK_HEAD", prior)...)
	messages = append(messages, workerGitMessages(ctx, repoRoot, prior)...)
	messages = append(messages, workerGitMessages(ctx, worktree, replayed)...)
	oid, err := writeWorkerCommit(ctx, worktree, strings.TrimSpace(tree), head, identity, title, answer, messages)
	if err != nil {
		return head, err
	}
	_, err = merge.RunGit(ctx, worktree, "-c", hooks, "update-ref", "HEAD", oid, head)
	return oid, err
}

func commitDraft(gitDir string) string {
	return readGitFile(gitDir, "COMMIT_EDITMSG")
}

func readGitFile(gitDir, filename string) string {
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

// describeChange adds the patch, the file stats and the message of a worker's commit to its receipt.
func (a *agent) describeChange(ctx context.Context, root, tip, base string, commit domain.Hash, receipt *kernel.RunReceipt) {
	patch, stats, withheld, err := a.collectWorkerChange(ctx, root, tip, base)
	receipt.FileStats = stats
	if err != nil {
		return
	}
	described := domain.DeliveryCommit{CommitSHA256: commit, Message: a.commitMessage(ctx, root, tip)}
	if patch != nil {
		receipt.Artifacts = append(receipt.Artifacts, *patch)
		described.PatchSHA256 = patch.SHA256
	}
	receipt.Commits = []domain.DeliveryCommit{described}
	receipt.PatchWithheld = withheld
}

// commitMessage is the message of a commit after the secret scan a patch passes, or nothing
// when the scan blocks it or it is too long to hand over.
func (a *agent) commitMessage(ctx context.Context, root, tip string) string {
	out, err := merge.RunGit(ctx, root, "log", "-1", "--format=%B", tip)
	if err != nil {
		return ""
	}
	message, status := a.scan(domain.ArtifactPatch, []byte(strings.ToValidUTF8(strings.TrimSpace(out), "")))
	if status == domain.ScanBlocked || len(message) > domain.MaxCommitMessageBytes {
		return ""
	}
	return string(message)
}

// scan runs the secret scan of the agent on content of the given kind.
func (a *agent) scan(kind domain.ArtifactType, body []byte) ([]byte, domain.SecretScan) {
	if a.scanContent == nil {
		return cas.ScanContent(kind, body)
	}
	return a.scanContent(kind, body)
}

// replayEarlierDelivery replays the item's unmerged delivery commit onto the prepared base
// when its Git object exists on this node (or can be applied from a scanned CAS patch) and
// replays cleanly. Missing commits or conflicts leave the fresh worktree at its prepared base (SPEC §8.7).
func (a *agent) replayEarlierDelivery(ctx context.Context, repoRoot, wtPath, baseOID, commitOID, title string, bundles []domain.Hash) (string, error) {
	if commitOID == "" || repoRoot == "" || wtPath == "" || baseOID == "" {
		return "", nil
	}
	if _, err := merge.RunGit(ctx, repoRoot, "cat-file", "-e", commitOID+"^{commit}"); err != nil {
		return a.applyCommitFromBundles(ctx, repoRoot, wtPath, baseOID, commitOID, title, bundles)
	}
	replayedOID, err := replay(ctx, repoRoot, baseOID, commitOID)
	if err != nil || replayedOID == "" || replayedOID == baseOID {
		return "", nil
	}
	if err := fetchCommit(ctx, wtPath, repoRoot, replayedOID); err != nil {
		return "", nil
	}
	if _, err := merge.RunGit(ctx, wtPath, "reset", "--hard", replayedOID); err != nil {
		return "", nil
	}
	return replayedOID, nil
}

// withAnswer appends the end of the worker's answer, which often says why it stopped.
func withAnswer(message, output string) string {
	tail := tailUTF8(strings.TrimSpace(output), domain.MaxErrorDetailBytes)
	if tail == "" {
		return message
	}
	return message + ": " + tail
}

func tailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// maxPatchBytes caps the delivery diff uploaded to CAS so oversized generated files
// cannot inflate storage or viewer payloads.
const maxPatchBytes = 256 << 10

// docDiffContextLines is the unified-diff context width for markdown doc paths (SPEC detail
// polish, owner decision): wider than code's default so "Read the design" shows more of the
// document around each change, while code hunks keep git's normal 3-line context.
const docDiffContextLines = 10

func (a *agent) collectWorkerChange(ctx context.Context, root, tip, base string) (*domain.Artifact, []domain.FileStat, string, error) {
	if (a.cfg.CASRoot == "" && a.cfg.CASPresigner == nil) || base == "" {
		return nil, nil, "", nil
	}
	rangeSpec := base + ".." + tip
	numstatOut, err := merge.RunGit(ctx, root, "diff", "--numstat", "-z", "--no-renames", rangeSpec, "--")
	if err != nil {
		return nil, nil, "", err
	}
	stats := domain.ParseGitNumstat(numstatOut)
	diffOut, err := diffWithWideDocContext(ctx, root, rangeSpec, stats)
	if err != nil {
		return nil, stats, "", err
	}
	if diffOut == "" {
		return nil, stats, "", nil
	}
	if testsByFile := domain.ExtractDiffTests([]byte(diffOut)); len(testsByFile) > 0 {
		for i := range stats {
			if names := testsByFile[stats[i].Path]; len(names) > 0 {
				stats[i].Tests = names
			}
		}
	}
	sanitized, status := a.scan(domain.ArtifactPatch, capPatchBytes([]byte(diffOut), maxPatchBytes))
	if status == domain.ScanBlocked {
		return nil, stats, domain.PatchWithheldSecretScan, nil
	}
	framed, digest := cas.Envelope(domain.ArtifactPatch, 1, sanitized)
	art, err := a.putArtifact(domain.ArtifactPatch, framed, digest, "evidence", status)
	if err != nil {
		return nil, stats, "", err
	}
	return &art, stats, "", nil
}

// diffWithWideDocContext renders rangeSpec's unified diff, widening the context lines around
// markdown doc paths (domain.IsDocFile) to docDiffContextLines while leaving every other path at
// git's normal context, by splitting into two diff calls over disjoint pathspecs and
// concatenating their output (SPEC detail polish, owner decision). With no doc paths changed,
// this is exactly the one call collectWorkerChange made before.
func diffWithWideDocContext(ctx context.Context, root, rangeSpec string, stats []domain.FileStat) (string, error) {
	var docPaths []string
	for _, st := range stats {
		if domain.IsDocFile(st.Path) {
			docPaths = append(docPaths, st.Path)
		}
	}
	if len(docPaths) == 0 {
		return merge.RunGit(ctx, root, "diff", "--no-color", "--no-ext-diff", rangeSpec, "--")
	}

	codeArgs := []string{"diff", "--no-color", "--no-ext-diff", rangeSpec, "--", "."}
	for _, p := range docPaths {
		codeArgs = append(codeArgs, ":(exclude)"+p)
	}
	codeDiff, err := merge.RunGit(ctx, root, codeArgs...)
	if err != nil {
		return "", err
	}

	docArgs := append([]string{"diff", "--no-color", "--no-ext-diff", fmt.Sprintf("-U%d", docDiffContextLines), rangeSpec, "--"}, docPaths...)
	docDiff, err := merge.RunGit(ctx, root, docArgs...)
	if err != nil {
		return "", err
	}

	switch {
	case codeDiff == "":
		return docDiff, nil
	case docDiff == "":
		return codeDiff, nil
	default:
		return codeDiff + docDiff, nil
	}
}

func capPatchBytes(data []byte, limit int) []byte {
	if limit <= 0 || len(data) <= limit {
		return data
	}
	const marker = "\n... [diff truncated]\n"
	if limit <= len(marker) {
		return data[:limit]
	}
	cut := limit - len(marker)
	for cut > 0 && !utf8.Valid(data[:cut]) {
		cut--
	}
	out := make([]byte, 0, cut+len(marker))
	out = append(out, data[:cut]...)
	out = append(out, marker...)
	return out
}

// designRequest returns the design text when a worker ends its output with the
// standalone Design-Review: request line.
func designRequest(output string) (string, bool) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[len(lines)-1]) != dispatch.DesignReviewRequestLine {
		return "", false
	}
	text := strings.TrimSpace(strings.Join(lines[:len(lines)-1], "\n"))
	if text == "" {
		return "", false
	}
	return text, true
}

func dirEmpty(dir string) bool {
	if dir == "" {
		return true
	}
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) == 0
}

func (a *agent) attachDesignArtifact(text string, receipt *kernel.RunReceipt) {
	if a.cfg.CASRoot == "" {
		failReceipt(receipt, plugin.ErrorEnvironment, "CASRoot is required to stage design artifacts")
		return
	}
	sanitized, status := a.scan(domain.ArtifactDesign, []byte(text))
	if status == domain.ScanBlocked {
		failReceipt(receipt, plugin.ErrorFailure, "design artifact blocked by secret scan")
		return
	}
	framed, digest := cas.Envelope(domain.ArtifactDesign, 1, sanitized)
	if err := stageCASBytes(a.cfg.CASRoot, digest, framed); err != nil {
		failReceipt(receipt, plugin.ErrorEnvironment, "stage design artifact: %v", err)
		return
	}
	receipt.Artifacts = append(receipt.Artifacts, domain.Artifact{
		SHA256:         digest,
		Type:           domain.ArtifactDesign,
		SchemaVer:      1,
		CASRef:         "cas:sha256:" + string(digest),
		Size:           int64(len(framed)),
		RetentionClass: "evidence",
		SecretScan:     status,
	})
}
