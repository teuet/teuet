package nodeagent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/teuet/teuet/internal/dispatch"
	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

// runtimeCause is why the runtime did not do what it was asked: what it reported, else err.
func runtimeCause(reported *plugin.RuntimeError, err error) error {
	if reported != nil {
		return errors.New(cmp.Or(reported.Message, string(reported.Class)))
	}
	return err
}

// resumePrompt decides the prompt for a worker run carrying a resume delta: a real resume
// (non-empty sessionID) gets the current space context (when changed), any marked item
// history from brief, the delta and the current acceptance checks; any fresh start gets
// the full brief followed by the delta (SPEC §4.1, §8.7).
func resumePrompt(brief, delta, sessionID, spaceContext string) string {
	if delta == "" {
		return brief
	}
	if sessionID != "" {
		var parts []string
		if spaceContext != "" {
			parts = append(parts, spaceContext)
		}
		if hist := dispatch.ExtractWorkerHistory(brief); hist != "" {
			parts = append(parts, hist)
		}
		parts = append(parts, delta)
		if checks := dispatch.ExtractWorkerChecks(brief); checks != "" {
			parts = append(parts, checks)
		}
		return strings.Join(parts, "\n")
	}
	return brief + "\n\n" + delta
}

// predecessorPoll is how often a run looks whether another process of the node still holds its predecessor.
const predecessorPoll = 200 * time.Millisecond

// stopPredecessor returns once no process of the node holds priorRunID. A process that drains
// hears from L0 that the run ended and stops it itself.
func (a *agent) stopPredecessor(ctx context.Context, priorRunID domain.ID) error {
	a.mu.Lock()
	prior, active := a.activeRuntimes[priorRunID]
	if active {
		prior.stop(errRunEnded)
	}
	a.mu.Unlock()
	if active {
		select {
		case <-prior.done:
		case <-ctx.Done():
			return fmt.Errorf("wait for predecessor cleanup: %w", ctx.Err())
		}
	}
	for {
		runs, err := ListActiveRuns(a.cfg.StateDir)
		if err != nil {
			return fmt.Errorf("read which runs the node holds: %w", err)
		}
		if !slices.ContainsFunc(runs, func(r ActiveRun) bool { return r.RunID == priorRunID && r.NodePID != os.Getpid() }) {
			return nil
		}
		select {
		case <-time.After(predecessorPoll):
		case <-ctx.Done():
			return fmt.Errorf("wait for predecessor cleanup: %w", ctx.Err())
		}
	}
}

func (a *agent) executeRuntimeRun(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, roots map[domain.ID]string) kernel.RunReceipt {
	a.mu.Lock()
	rt := a.runtimes[run.Runtime]
	spec := a.specs[run.Runtime]
	a.mu.Unlock()
	if rt == nil {
		return refusedRuntime(run.Runtime, a.cfg.NodeID)
	}
	ctx = workspaceContext(ctx, spec)
	workspace, err := a.prepareRuntimeWorkspace(ctx, run, &pull, roots)
	if err != nil {
		receipt := environmentFailure("%v", err)
		if errors.Is(err, errWorkerCommitMetadata) {
			receipt.ErrorClass = string(plugin.ErrorFailure)
		}
		if workspace.preHEAD != "" {
			// A failed replay can leave changes in the prepared checkout.
			receipt.WorktreePath = workspace.wt.Path
		}
		return receipt
	}
	return a.runPreparedRuntime(ctx, run, pull, workspace, rt, spec)
}

type runtimeWorkspace struct {
	wt                                                                            Worktree
	repoID                                                                        domain.ID
	repoRoot, outputDir                                                           string
	preHEAD, patchBase, priorDraft, priorDeliveryOID, replayedOID, supersededHEAD string
	prompt                                                                        string
	resumed, bundled                                                              bool
	reviews                                                                       []reviewCheckout
	exposed                                                                       []domain.Hit
	shadowChecks                                                                  []domain.Check
}

// executeRun owns the temporary directory. Worktrees and bundle workspaces are retained for resume.
func (a *agent) prepareRuntimeWorkspace(ctx context.Context, run domain.Run, pull *kernel.PullLeaseResult, roots map[domain.ID]string) (w runtimeWorkspace, err error) {
	isShadow := run.Kind == domain.KindShadow
	liveReview := run.Role == domain.RunReviewer && !isShadow
	readOnly := run.Role != domain.RunWorker || isShadow
	w.prompt = pull.Brief
	if run.Role == domain.RunCoordinator {
		w.prompt = coordinatorPrompt + w.prompt
		if pull.SpaceContext != "" {
			w.prompt = coordinatorPrompt + pull.SpaceContext + "\n" + pull.Brief
		}
	}
	if isShadow {
		w.prompt, w.shadowChecks = parseShadowBrief(pull.Brief)
	}

	// The directory of the round before is on its node only: a worker goes on in it as it is, a
	// reviewer gets the same path clean. Without it the session does not go on (SPEC §8.7).
	resumeEligible := run.ResumeRunID != "" && run.ResumeNodeID == a.cfg.NodeID
	var scopedCheckLine string
	home := run // whose directory a run gets that prepares one
	candidates := append([]domain.ID{run.ResumeRunID}, pull.Transfer.WorktreeRunIDs...)
	if resumeEligible {
		if err := a.stopPredecessor(ctx, run.ResumeRunID); err != nil {
			return w, err
		}
		if liveReview {
			id, dir := a.earlierDir(worktreeOwner(run), candidates, "")
			if err := removeTree(dir); err != nil {
				return w, fmt.Errorf("clear the directory of the earlier review: %v", err)
			}
			resumeEligible, w.resumed, home.ID = false, id != "", cmp.Or(id, run.ID)
		}
	}

	// An operation, or a lease that names no repository to check out, delivers a bundle instead of a commit.
	w.bundled = pull.Place != "" || len(pull.PathClaims) == 0 && len(pull.RepoIDs) == 0 && len(pull.DeliverySHA256s) == 0
	reviewsCommit := liveReview && !w.bundled && !pull.DesignReview
	w.repoID, w.repoRoot = resolveRepo(roots, pull.PathClaims, pull.RepoIDs)
	if reviewsCommit {
		if w.reviews, err = a.reviewCheckouts(ctx, *pull, roots); err != nil {
			return w, err
		}
		w.repoID, w.repoRoot = w.reviews[0].repoID, w.reviews[0].root
	}
	if run.SelfContained() {
		// Coordinator, auditor, proposer and rule reviews get only their brief (SPEC §1.4).
		dir, err := os.MkdirTemp(merge.TempDir(ctx), "teuet-meta-*")
		if err != nil {
			return w, fmt.Errorf("prepare %s workspace: %v", run.Role, err)
		}
		w.wt.Path = dir
	} else if w.bundled {
		if resumeEligible {
			if _, prevDir := a.earlierDir(worktreeOwner(run), candidates, "workspace"); prevDir != "" {
				w.wt.Path, w.resumed = prevDir, true
			}
		}
		if w.wt.Path == "" {
			dir, workspaceErr := a.workspace(home)
			if workspaceErr != nil {
				return w, fmt.Errorf("prepare workspace: %v", workspaceErr)
			}
			w.wt.Path = dir
			if liveReview {
				if !pull.DesignReview {
					// The review must cite one of the files in front of the reviewer.
					if pull.ChangedPaths, err = a.unpackBundle(ctx, pull.ReviewArtifact, dir); err == nil {
						err = makeReadOnly(dir)
					}
					if err == nil && pull.Place != "" {
						w.exposed, err = plugin.ExposureHits(dir)
						w.prompt += exposurePrompt(pull.Place, w.exposed)
					}
				}
			}
		}
		if err != nil {
			return w, fmt.Errorf("prepare workspace: %v", err)
		}
	} else if reviewsCommit {
		prepared, bases, err := a.prepareReview(ctx, home, w.reviews)
		if err != nil {
			return w, err
		}
		w.wt = prepared
		w.prompt += bases
		if pull.DeliveryFiles != "" {
			paths, note, err := a.deliveredFiles(ctx, pull.DeliveryFiles, merge.TempDir(ctx))
			if err != nil {
				return w, err
			}
			w.prompt += note
			if len(pull.ChangedPaths) > 0 { // an empty list means the paths are unknown
				pull.ChangedPaths = append(pull.ChangedPaths, paths...)
			}
		}
	} else if a.worktrees != nil && w.repoRoot != "" {
		dossierID, baseRef := worktreeOwner(run), pull.BaseRefs[w.repoID]
		resumeRef := baseRef
		if url, branch, ok := domain.ParseSharedGit(pull.SharedTargets[w.repoID]); ok {
			fetchedOID, trackingRef, err := merge.FetchSharedBranch(ctx, w.repoRoot, url, branch, baseRef)
			if err != nil {
				return w, fmt.Errorf("fetch shared branch: %v", err)
			}
			baseRef, resumeRef = fetchedOID, trackingRef
		}
		if resumeEligible {
			if prepared, ok := a.resumeWorktree(ctx, w.repoRoot, dossierID, candidates, resumeRef); ok {
				w.wt, w.resumed = prepared, true
			}
		}
		if !readOnly && pull.ReviewArtifact != "" {
			oid, err := a.readCommit(ctx, pull.ReviewArtifact)
			if err != nil {
				return w, fmt.Errorf("read earlier delivery commit: %v", err)
			}
			w.priorDeliveryOID = oid
		}
		landed := !readOnly && slices.Contains(pull.LandedRepoIDs, w.repoID)
		if w.wt.Path == "" {
			prepared, err := a.worktrees.Prepare(ctx, w.repoRoot, dossierID, home.ID, readOnly, baseRef)
			if err != nil {
				return w, fmt.Errorf("prepare worktree: %v", err)
			}
			if !readOnly && prepared.Branch != "" && !merge.IsFleetBranch(prepared.Branch) {
				return w, fmt.Errorf("worker branch %q is not under fleet/*", prepared.Branch)
			}
			w.wt = prepared
			if !readOnly && w.wt.Path != "" {
				if h, err := merge.RunGit(ctx, w.wt.Path, "rev-parse", "HEAD"); err == nil {
					w.preHEAD = strings.TrimSpace(h)
				}
				if w.priorDeliveryOID != "" {
					// The worker may look at it. Without it the round starts from the target.
					_ = ensureCommit(ctx, w.wt.Path, w.repoRoot, w.priorDeliveryOID)
				}
				if w.priorDeliveryOID != "" && w.preHEAD != "" && !landed {
					w.replayedOID, err = a.replayEarlierDelivery(ctx, w.repoRoot, w.wt.Path, w.preHEAD, w.priorDeliveryOID, pull.Title, pull.CommitBundles)
					if err != nil {
						return w, fmt.Errorf("replay earlier delivery: %w", err)
					}
				}
			}
		} else if !readOnly {
			// A clone that already holds the tip has nothing to go back to the delivery for.
			if w.priorDeliveryOID != "" && !(landed && holdsTip(ctx, w.repoRoot, w.wt.Path, resumeRef)) {
				w.supersededHEAD, err = syncResumedDelivery(ctx, w.repoRoot, w.wt.Path, baseRef, w.priorDeliveryOID)
				if err != nil {
					return w, err
				}
			}
			if landed {
				// The delivery is on the target, maybe rebased: go on from there.
				// One repository that a review sent back is named by the delivery itself.
				hash := cmp.Or(pull.DeliverySHA256s[w.repoID], pull.EarlierCommits[w.repoID], pull.ReviewArtifact)
				if landed, err = a.moveToTip(ctx, w.repoRoot, w.wt.Path, hash, resumeRef); err != nil {
					return w, fmt.Errorf("move the worktree to the target: %w", err)
				}
			}
		}
		if landed {
			if w.replayedOID, err = resolveLocalRef(ctx, w.wt.Path, "HEAD"); err != nil {
				return w, fmt.Errorf("read the worktree: %w", err)
			}
		}
		if !readOnly && strings.Contains(w.prompt, dispatch.WorkerScopedCheckLine) {
			scopedCheckLine = workerScopedCheckLine(ctx, w.wt.Path, w.repoRoot, baseRef)
		}
	} else {
		w.wt.Path = run.WorktreePath
	}
	if _, ok := a.worktrees.(*gitWorktreeManager); ok && !run.SelfContained() && !w.bundled && !reviewsCommit {
		if err := checkCheckout(ctx, w.wt.Path); err != nil {
			return w, err
		}
	}
	if run.Role == domain.RunWorker {
		// An item without a checkout delivers only these files, so its earlier bundle is the delivery.
		workspace, files := "", pull.DeliveryFiles
		if w.bundled {
			workspace, files = w.wt.Path, pull.ReviewArtifact
		}
		if w.outputDir, err = a.outputDir(ctx, run, workspace, files); err != nil {
			return w, fmt.Errorf("prepare workspace: %v", err)
		}
	}
	if !readOnly {
		if scopedCheckLine == "" {
			w.prompt = strings.Replace(w.prompt, "Acceptance checks:\n"+dispatch.WorkerScopedCheckLine, "Acceptance checks:\nNone.\n", 1)
		}
		w.prompt = strings.Replace(w.prompt, dispatch.WorkerScopedCheckLine, scopedCheckLine, 1)
	}
	return w, nil
}

func (a *agent) runPreparedRuntime(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, w runtimeWorkspace, rt plugin.Runtime, spec RuntimeSpec) (receipt kernel.RunReceipt) {
	rt, release, err := a.acquireAdapter(ctx, run.Runtime, rt, spec)
	if err != nil {
		return environmentFailure("start another %q adapter: %v", run.Runtime, err)
	}
	defer release()
	handshake := rt.Handshake()
	digest := handshake.InstructionSurfaceDigest
	defer func() {
		if receipt.InstructionSurfaceDigest == "" {
			receipt.InstructionSurfaceDigest = digest
		}
	}()
	_, hadProcess := rt.Pgid()
	a.mu.Lock()
	if a.activeAdapter == nil {
		a.activeAdapter = make(map[domain.ID]plugin.Runtime)
	}
	a.activeAdapter[run.ID] = rt
	if a.hadProcess == nil {
		a.hadProcess = make(map[domain.ID]bool)
	}
	a.hadProcess[run.ID] = hadProcess
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.activeAdapter, run.ID)
		delete(a.hadProcess, run.ID)
		a.mu.Unlock()
	}()
	defer a.recordAdapterRun(rt, run)()
	stream, _ := openRunStream(a.cfg.StateDir, run.ID)
	defer stream.Close()

	isShadow := run.Kind == domain.KindShadow
	liveReview := run.Role == domain.RunReviewer && !isShadow
	// Only the review of a delivery is judged by the facts of its findings.
	judged := liveReview && run.Kind == domain.KindItem && !pull.DesignReview && !run.CommentReview()
	startReq, reference, basePrompt := a.prepareRuntimeStart(ctx, run, pull, &w, rt, judged)
	initialPrompt := startReq.Prompt
	poolID := cmp.Or(run.PoolID, spec.PoolID)
	receipt = kernel.RunReceipt{
		Outcome: domain.RunSucceeded, SessionID: startReq.SessionID, WorktreePath: w.wt.Path,
		UsageScope: rt.Handshake().UsageScope, Shortcuts: map[domain.Shortcut]string{},
	}
	var exitCode int
	var rtErr *plugin.RuntimeError
	var sawWork atomic.Bool // Output, Progress or Usage seen: the session was known
	var outputChunks []string
	var structuredOutput json.RawMessage
	// Usage events are cumulative within an invocation. Follow-up invocations add to those totals.
	var baseTokens int64
	var baseCost float64
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	// A run past its wall budget is stopped and stops being heartbeated, so its lease
	// lapses even if the adapter never returns.
	wall := runWall(pull.WallCap)
	var wallExceeded atomic.Bool
	wallTimer := time.AfterFunc(wall, func() {
		wallExceeded.Store(true)
		a.untrackLease(run.ID)
		stopRun()
	})
	defer wallTimer.Stop()
	var silent atomic.Bool
	watchSilence, stopWatching := a.watchRunSilence(runCtx, run, rt, runSilentLimit, func() {
		silent.Store(true)
		a.untrackLease(run.ID)
		stopRun()
	})
	defer stopWatching()
	// Keep a bounded transcript for the receipt (SPEC §9.1, §11.3).
	tee := &transcriptTee{}
	logLine := func(line string) {
		tee.writeLine(line)
		stream.writeLine(line)
	}
	var retryParts *domain.TokenParts
	var retrySteps *domain.StepUsage
	var retryTurns *int64
	onEvent := func(ev plugin.Event) error {
		a.touchLastEvent(run.ID, run.LeaseEpoch, a.now())
		watchSilence(ev)
		// Approach can accompany an Output event.
		if ev.Approach != "" {
			receipt.Approach = boundApproachText(ev.Approach)
		}
		if ev.Output != "" || len(ev.StructuredOutput) > 0 || ev.Progress != "" || ev.Usage != nil {
			sawWork.Store(true)
			a.settleRun(run.ID)
		}
		switch {
		case ev.SessionID != "":
			receipt.SessionID = ev.SessionID
			a.touchSessionID(run.ID, ev.SessionID)
		case ev.Output != "" || len(ev.StructuredOutput) > 0:
			if ev.Output != "" {
				outputChunks = append(outputChunks, ev.Output)
				logLine(ev.Output)
			}
			if len(ev.StructuredOutput) > 0 {
				structuredOutput = slices.Clone(ev.StructuredOutput)
				if strings.TrimSpace(string(ev.StructuredOutput)) != strings.TrimSpace(ev.Output) {
					logLine(string(ev.StructuredOutput))
				}
			}
		case ev.Progress != "":
			logLine(ev.Progress)
		case ev.Usage != nil:
			if ev.Usage.BeforeFirstWrite != nil && receipt.TokensBeforeFirstWrite == nil &&
				(retrySteps == nil || retryParts != nil) {
				receipt.TokensBeforeFirstWrite = new(baseTokens + *ev.Usage.BeforeFirstWrite)
			}
			receipt.ContextTokens = ev.Usage.Context
			receipt.StepUsage = ev.Usage.StepUsage
			if retrySteps != nil {
				// A median of all calls cannot be recovered from two medians.
				receipt.MedianStepTokens = nil
				if retrySteps.PeakStepTokens == nil || receipt.PeakStepTokens == nil {
					receipt.PeakStepTokens = nil
				} else {
					receipt.PeakStepTokens = new(max(*retrySteps.PeakStepTokens, *receipt.PeakStepTokens))
				}
				if retrySteps.WaitingTokens == nil || receipt.WaitingTokens == nil {
					receipt.WaitingTokens = nil
				} else {
					receipt.WaitingTokens = new(*retrySteps.WaitingTokens + *receipt.WaitingTokens)
				}
			}
			if ev.Usage.Tokens != nil || ev.Usage.TokenParts != (domain.TokenParts{}) {
				receipt.TokenParts = ev.Usage.TokenParts
				if retryParts != nil {
					receipt.TokenParts = retryParts.Add(receipt.TokenParts)
				} else if retrySteps != nil && (retrySteps.PeakStepTokens != nil || ev.Usage.PeakStepTokens != nil) {
					// Session spend is already cumulative, but measured calls are per invocation.
					if receipt.PeakStepTokens != nil && retryTurns != nil && receipt.Turns != nil {
						receipt.Turns = new(*retryTurns + *receipt.Turns)
					} else {
						receipt.Turns = nil
					}
				}
			}
			if ev.Usage.Tokens != nil {
				receipt.Tokens = new(baseTokens + *ev.Usage.Tokens)
			}
			if ev.Usage.Cost != nil && ev.Usage.Basis != nil {
				receipt.Cost = new(baseCost + *ev.Usage.Cost)
				receipt.CostBasis = new(*ev.Usage.Basis)
			}
		case ev.Exit != nil:
			exitCode = ev.Exit.Code
		case ev.Error != nil:
			rtErr = new(*ev.Error)
			logLine("error: " + ev.Error.Message)
		}
		return nil
	}

	execute := func(req plugin.StartRequest) error {
		if err := runCtx.Err(); err != nil {
			return err
		}
		receipt.ContextTokens = nil
		if req.SessionID != "" {
			return rt.Resume(runCtx, req, onEvent)
		}
		return rt.Start(runCtx, req, onEvent)
	}
	if pull.Place != "" && run.Role == domain.RunWorker {
		if err := a.takeOperation(WithLeaseNonce(ctx, pull.LeaseNonce), run, pull.Place); err != nil {
			return environmentFailure("the runtime was not started: %v", err)
		}
	}
	var execErr error
	if len(w.exposed) > domain.MaxHits {
		// Too many places to judge one by one: the node itself answers for the reviewer.
		setZeroCost(&receipt)
		execErr = onEvent(plugin.Event{Output: tooManyExposed(pull.Place, w.exposed)})
	} else {
		if run.Role == domain.RunWorker && run.Kind == domain.KindItem && run.DossierID != nil && a.client != nil {
			res, err := a.client.LiveMessages(runCtx, kernel.LiveMessagesRequest{
				NodeID: a.cfg.NodeID, Start: &kernel.WorkerStart{
					RunID: run.ID, LeaseEpoch: run.LeaseEpoch,
					CanInject: slices.Contains(handshake.Capabilities, plugin.CapabilityInject),
				},
			})
			if err != nil && !wallExceeded.Load() {
				return environmentFailure("report worker start: %v", err)
			}
			if res.Brief != "" {
				prefix := res.Brief + "\n\n"
				startReq.Prompt = prefix + startReq.Prompt
				initialPrompt = startReq.Prompt
				basePrompt = prefix + basePrompt
			}
		}
		execErr = execute(startReq)
	}
	// A lost session gets one fresh start in the same worktree. Refusals and unknown
	// models keep their reported class (SPEC §8.5, §8.7).
	keepError := func() bool {
		return rtErr != nil && (rtErr.Class == plugin.ErrorRefused || rtErr.Class == plugin.ErrorUnknownModel)
	}
	// noteResume records whether the runtime continued the session, and reports whether it lost it.
	// A run counts once, as failed when any of its sessions was lost.
	noteResume := func(sessionID string, err error) bool {
		if sessionID == "" {
			return false
		}
		lost := (err != nil || rtErr != nil) && !sawWork.Load() && runCtx.Err() == nil && context.Cause(ctx) != errRunEnded
		if lost {
			receipt.Shortcuts[domain.ShortcutResume] = runtimeCause(rtErr, err).Error()
		} else if _, noted := receipt.Shortcuts[domain.ShortcutResume]; !noted {
			receipt.Shortcuts[domain.ShortcutResume] = ""
		}
		return lost
	}
	if noteResume(startReq.SessionID, execErr) && !keepError() {
		fallbackNote := ""
		if w.resumed && !liveReview {
			fallbackNote = a.transferNote(ctx, w.wt.Path, w.patchBase, w.bundled, run.ResumeRunID, pull.Transfer, "previous session could not be continued")
		}
		startReq.SessionID, startReq.Prompt = "", reference+fallbackNote+resumePrompt(basePrompt, run.ResumeBriefDelta, "", "")
		receipt.SessionID, rtErr, exitCode = "", nil, 0
		logLine("teuet: resume failed; starting a new session")
		execErr = execute(startReq)
		if !keepError() {
			if rtErr != nil && execErr == nil {
				execErr = fmt.Errorf("new session after failed resume: %s", rtErr.Message)
			}
			if execErr != nil {
				rtErr = nil
			}
		}
	}
	if cause := context.Cause(ctx); cause == errRunEnded || cause == ErrInterrupted {
		receipt.Outcome = domain.RunCancelled
		if cause == ErrInterrupted {
			tee.writeLine(ErrInterrupted.Error())
			a.reportRuntimeTranscript(run, tee, &receipt)
		}
		return receipt
	}

	settle := func(execErr error) {
		switch {
		case wallExceeded.Load():
			failReceipt(&receipt, plugin.ErrorFailure, "run_wall_exceeded: run exceeded its %s wall budget and was terminated", wall)
		case silent.Load():
			failReceipt(&receipt, plugin.ErrorEnvironment, "%s: no activity for %s; run ended", domain.RunSilentPrefix, runSilentLimit)
		case rtErr != nil:
			receipt.Outcome = domain.RunFailed
			receipt.ErrorClass = string(rtErr.Class)
			receipt.ErrorMessage = rtErr.Message
			receipt.RetryAt = rtErr.RetryAt
			if rtErr.Class == plugin.ErrorQuota && rtErr.RetryAt != nil {
				a.noteQuotaReset(poolID, *rtErr.RetryAt)
			}
			// Recover the pool for its next run (SPEC §8.1).
			if rtErr.Class == plugin.ErrorAuth {
				a.recoverAuthFailure(ctx, rt, startReq.Env, poolID)
			}
			if rtErr.Class == plugin.ErrorUnknownModel && startReq.Model != "" {
				a.dropUnusableModel(ctx, run.Runtime, modelProfile{model: startReq.Model, effort: startReq.Effort}, rt)
			}
		case execErr != nil:
			failReceipt(&receipt, plugin.ErrorEnvironment, "%s", execErr.Error())
		case exitCode != 0:
			failReceipt(&receipt, plugin.ErrorFailure, "runtime exited with code %d", exitCode)
		}
	}
	settle(execErr)

	output := strings.Join(outputChunks, "\n")

	parseReview := func() *kernel.ReviewDisposition {
		return ParseReview(strings.ReplaceAll(output, w.wt.Path+"/", ""),
			json.RawMessage(strings.ReplaceAll(string(structuredOutput), w.wt.Path+"/", "")), pull.DesignReview)
	}
	followUp, firstReview := "", ""
	var firstParsed *kernel.ReviewDisposition
	reviewText := func() string {
		return strings.TrimSpace(firstReview + output + "\n" + string(structuredOutput))
	}
	needsCitation := run.Role == domain.RunReviewer && !pull.DesignReview && !run.CommentReview()
	lacksCitation := func() bool {
		return needsCitation && !reviewCitesChangedFile(strings.ReplaceAll(reviewText(), w.wt.Path+"/", ""), pull.ChangedPaths, slices.Collect(maps.Values(pull.RepoDirs))...)
	}
	// A review without a disposition states nothing to complete; fields that cannot be read do.
	lacksFacts := func() bool {
		review := parseReview()
		if review == nil {
			return len(structuredOutput) > 0 || followUp == reviewFactsFollowUp
		}
		_, _, ok := domain.JudgeReview(review.Decision, review.Findings)
		return !ok
	}
	if receipt.Outcome == domain.RunSucceeded && !isShadow {
		if errors.Is(checkMetaOutput(run.Role, pull.Brief, output), errOutputFormat) {
			followUp = outputFormatFollowUp
		} else if judged && lacksFacts() {
			followUp, firstReview = reviewFactsFollowUp, output+"\n"+string(structuredOutput)+"\n"
		} else if lacksCitation() && !reviewerReportsNoDelivery(reviewText()) {
			if review := parseReview(); review != nil {
				followUp, firstReview, firstParsed = reviewCitationFollowUp, output+"\n"+string(structuredOutput)+"\n", review
			}
		}
	}
	// Ask once for missing output within the same lease, continuing the session when available.
	again := func(retry plugin.StartRequest, note string) error {
		retrySteps = new(receipt.StepUsage)
		retryTurns = receipt.Turns
		receipt.StepUsage = domain.StepUsage{}
		if receipt.UsageScope != domain.UsageScopeSession || retry.SessionID == "" {
			retryParts = new(receipt.TokenParts)
			if receipt.Tokens != nil {
				baseTokens = *receipt.Tokens
			}
			if receipt.Cost != nil {
				baseCost = *receipt.Cost
			}
		}
		outputChunks, structuredOutput, exitCode, rtErr = nil, nil, 0, nil
		sawWork.Store(false)
		logLine(note)
		err := execute(retry)
		noteResume(retry.SessionID, err)
		return err
	}
	if followUp != "" {
		retry := startReq
		retry.SessionID, retry.Prompt = receipt.SessionID, followUp
		if retry.SessionID == "" {
			retry.Prompt = initialPrompt + "\n\n" + followUp
		}
		execErr = again(retry, "teuet: the answer is incomplete; asking once for what is missing")
		if context.Cause(ctx) == errRunEnded {
			receipt.Outcome = domain.RunCancelled
			return receipt
		}
		settle(execErr)
		output = strings.Join(outputChunks, "\n")
	}
	if receipt.ErrorMessage != "" {
		logLine("error: " + receipt.ErrorMessage)
	}
	if liveReview && receipt.Outcome == domain.RunSucceeded {
		// An unavailable checkout is an environment retry. Missing citations
		// are a failed review of the supplied delivery.
		text := reviewText()
		switch {
		case reviewerReportsNoDelivery(text):
			failReceipt(&receipt, plugin.ErrorEnvironment, "reviewer reported it could not see the delivery")
		case judged && lacksFacts():
			failReceipt(&receipt, plugin.ErrorEnvironment, domain.ReviewFactsMissing)
		case lacksCitation():
			failReceipt(&receipt, plugin.ErrorFailure, "review cites no file:line location in a file the delivery changed")
		default:
			review := parseReview()
			if review == nil && followUp == reviewCitationFollowUp {
				review = firstParsed
			}
			var found []domain.ReviewFinding
			if judged && review != nil {
				review.Decision, found, _ = domain.JudgeReview(review.Decision, review.Findings)
			}
			if review != nil {
				if left := unnamed(strings.ReplaceAll(text, w.wt.Path+"/", ""), w.exposed); review.Decision == domain.DecisionApprove && len(left) > 0 {
					review = nil // a review without a conclusion runs again
					note := "teuet: the approval does not count, it leaves out " + domain.HitList(left)
					logLine(note)
				}
			}
			if review != nil && (pull.ReviewArtifact != "" || run.Kind == domain.KindRuleReview) {
				review.ArtifactSHA256 = pull.ReviewArtifact
				receipt.Review = review
				if run.CommentReview() {
					readCommentReview(strings.ReplaceAll(output, w.wt.Path+"/", ""), receipt.Review)
				}
			}
			if receipt.Review != nil && pull.MayRepair && len(w.reviews) == 1 && receipt.SessionID != "" && domain.SmallEnoughToRepair(found) {
				// The review is complete. Whatever goes wrong from here leaves it as it is, without a repair.
				repair := startReq
				repair.SessionID, repair.OutputSchema = receipt.SessionID, nil
				repair.Prompt = fmt.Sprintf(repairPrompt, domain.RepairMaxLines, domain.BlockingText(found)) + "\n" + dispatch.ExtractLaterWords(pull.Brief)
				err := again(repair, "teuet: asking the reviewer to repair what blocks")
				if cause := context.Cause(ctx); cause == errRunEnded || cause == ErrInterrupted {
					receipt.Outcome = domain.RunCancelled
					return receipt
				}
				if err = runtimeCause(rtErr, err); err == nil && exitCode != 0 {
					err = fmt.Errorf("runtime exited with code %d", exitCode)
				}
				if err == nil {
					err = a.takeRepair(ctx, run, w.wt.Path, w.reviews[0], &receipt)
				}
				receipt.Shortcuts[domain.ShortcutRepair] = ""
				if err != nil {
					receipt.Shortcuts[domain.ShortcutRepair] = err.Error()
					tee.writeLine("teuet: no repair: " + err.Error())
				}
			}
		}
	} else {
		a.collectRuntimeOutput(ctx, run, pull, w, output, &receipt)
	}
	a.reportRuntimeTranscript(run, tee, &receipt)
	return receipt
}

func (a *agent) prepareRuntimeStart(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, w *runtimeWorkspace, rt plugin.Runtime, judged bool) (plugin.StartRequest, string, string) {
	isShadow := run.Kind == domain.KindShadow
	liveReview := run.Role == domain.RunReviewer && !isShadow
	readOnly := run.Role != domain.RunWorker || isShadow
	prompt := w.prompt
	tmpDir := merge.TempDir(ctx)
	if hash := pull.ReviewedSHA256s[""]; hash != "" {
		prompt += a.earlierBundle(ctx, hash, tmpDir)
	}
	sandbox := plugin.Sandbox{Worktree: w.wt.Path, Network: false, ExtraWritable: []string{tmpDir}}
	// The run may write its workspace and temporary directory anyway.
	if w.outputDir != "" && !w.bundled && filepath.Dir(w.outputDir) != tmpDir {
		sandbox.ExtraWritable = append(sandbox.ExtraWritable, w.outputDir)
	}
	if (!readOnly || isShadow) && w.wt.externalCommonGitDir() {
		sandbox.ExtraWritable = append(sandbox.ExtraWritable, w.wt.CommonGitDir)
	}

	if !readOnly && !w.bundled && !pull.DesignRun {
		w.priorDraft = commitDraft(w.wt.CommonGitDir)
	}
	if !readOnly && !w.bundled && w.wt.Path != "" {
		if w.preHEAD == "" {
			if h, err := merge.RunGit(ctx, w.wt.Path, "rev-parse", "HEAD"); err == nil {
				w.preHEAD = strings.TrimSpace(h)
			}
		}
		w.patchBase = w.preHEAD
		if w.resumed {
			// The resumed checkout already contains prior work. Measure the full
			// delivery against the target observed before the worker starts.
			w.patchBase = ""
			if ref := pull.BaseRefs[w.repoID]; ref != "" {
				if oid, err := resolveLocalRef(ctx, w.repoRoot, ref+"^{commit}"); err == nil {
					w.patchBase = oid
				}
			}
		}
	}

	env := make(map[string]string)
	for _, entry := range merge.CommandEnv(ctx) {
		key, value, _ := strings.Cut(entry, "=")
		env[key] = value
	}
	if bin := ownTeuetBin(tmpDir); bin != "" {
		if path := cmp.Or(env["PATH"], os.Getenv("PATH")); path != "" {
			env["PATH"] = bin + string(os.PathListSeparator) + path
		} else {
			env["PATH"] = bin
		}
	}
	resources := ""
	if a.cfg.ConfigFile != "" {
		if data, err := a.readConfigFile(); err == nil {
			if cfg, err := ParseNodeConfig(data); err == nil && len(cfg.Resources) > 0 {
				resources = "\nNode resources: " + cfg.ResourceList() + ". Wrap just the command that needs a resource with `teuet use <name>[:<count>] -- <command> [args...]`.\n"
				env["TEUET_HOME"] = filepath.Dir(a.cfg.ConfigFile)
			}
		}
	}
	// Model runs keep modest build parallelism while sharing the node with checks.
	plugin.CapCPU(env, 2)
	setDefaultEnv(env, "GIT_TERMINAL_PROMPT", "0")
	a.mu.Lock()
	isolate := a.cfg.IsolateUserConfig
	a.mu.Unlock()
	if isolate {
		// Adapters read per-run configuration from Env (SPEC §9.3, §12.2).
		setDefaultEnv(env, "TEUET_ISOLATE_USER_CONFIG", "1")
	}
	setDefaultEnv(env, "TEUET_RUN_ID", string(run.ID))
	setDefaultEnv(env, "TEUET_LEASE_EPOCH", strconv.FormatInt(run.LeaseEpoch, 10))
	setDefaultEnv(env, "TEUET_RUN_ROLE", string(run.Role))
	if run.DossierID != nil {
		setDefaultEnv(env, "TEUET_DOSSIER_ID", string(*run.DossierID))
	}
	if w.outputDir != "" {
		env["TEUET_OUTPUT_DIR"] = w.outputDir
	}
	if isShadow {
		setDefaultEnv(env, "TEUET_SHADOW_PROPOSAL_ID", string(*run.ShadowProposalID))
	}

	sessionID := run.SessionID
	if !w.resumed || run.WorktreePath != "" && w.wt.Path != run.WorktreePath {
		sessionID = "" // a session belongs to its directory (SPEC §8.7)
	}
	switch {
	case w.outputDir == "":
	case w.bundled:
		prompt = fmt.Sprintf(outputPrompt, w.outputDir) + prompt
	case !pull.DesignRun && !isShadow:
		prompt = fmt.Sprintf(filesPrompt, w.outputDir) + prompt
	}
	if w.replayedOID != "" {
		prompt = replayedDeliveryPrompt + prompt
	}
	reference := a.stageReference(ctx, pull.Reference, tmpDir)
	note := ""
	switch {
	case !w.resumed:
	case liveReview && sessionID != "":
		note = continuedReview
	case !liveReview && sessionID == "":
		note = a.transferNote(ctx, w.wt.Path, w.patchBase, w.bundled, run.ResumeRunID, pull.Transfer, "")
	}
	currentBrief := resumePrompt(prompt, run.ResumeBriefDelta, sessionID, pull.SpaceContext)
	startReq := plugin.StartRequest{
		RunID: run.ID, LeaseEpoch: run.LeaseEpoch, SessionID: sessionID,
		CWD: w.wt.Path, Prompt: reference + note + currentBrief + resources, NamedModel: pull.NamedModel, Effort: run.Effort, Sandbox: sandbox, Env: env,
	}
	if run.Model != nil {
		startReq.Model = *run.Model
	}
	if run.ModelTier != nil {
		startReq.Tier = domain.ModelTier(*run.ModelTier)
	}
	if judged && slices.Contains(rt.Handshake().Capabilities, plugin.CapabilityStructuredOutput) {
		startReq.OutputSchema = reviewOutputSchema
	}

	return startReq, reference, prompt
}

func (a *agent) collectRuntimeOutput(ctx context.Context, run domain.Run, pull kernel.PullLeaseResult, w runtimeWorkspace, output string, receipt *kernel.RunReceipt) {
	switch {
	case run.Kind == domain.KindShadow:
		dir := w.wt.Path
		if w.bundled {
			dir = w.outputDir
		}
		a.finishShadowRun(ctx, run, dir, w.shadowChecks, receipt)
	case run.Role == domain.RunCoordinator && receipt.Outcome == domain.RunSucceeded:
		a.finishCoordinatorRun(ctx, run, pull.Brief, output, receipt)
	case run.Role == domain.RunAuditor && receipt.Outcome == domain.RunSucceeded:
		a.finishAuditRun(ctx, run, output, receipt)
	case run.Role == domain.RunProposer && receipt.Outcome == domain.RunSucceeded:
		a.finishProposerRun(ctx, run, output, receipt)
	case run.Role == domain.RunWorker && w.wt.Path != "":
		a.finishWorkerDelivery(ctx, run, pull, w.wt, w.bundled, w.resumed, w.repoRoot, w.outputDir, output,
			w.patchBase, w.preHEAD, w.priorDeliveryOID, w.replayedOID, w.supersededHEAD, w.priorDraft, receipt)
	}
}

func setDefaultEnv(env map[string]string, key, value string) {
	if _, exists := env[key]; !exists {
		env[key] = value
	}
}
