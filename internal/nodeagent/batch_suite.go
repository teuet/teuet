package nodeagent

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/merge"
	"github.com/teuet/teuet/internal/plugin"
)

func (a *agent) traceBatchFailures(ctx context.Context, payload verifyBriefPayload, head, checkout, root string, run domain.Run, checks []domain.Check, probes []kernel.ProbeEvidence, addEvidence func(plugin.VerifyResult) domain.Hash) {
	if !slices.ContainsFunc(probes, func(probe kernel.ProbeEvidence) bool { return probe.Result != domain.VerificationPass }) {
		return
	}
	history, historyReason := batchHistory(ctx, checkout, payload.BatchGreenCommit, head, payload.BatchMergeCommits)
	// A fresh worktree for each trial keeps generated files and edits from earlier checks out.
	trialPath := filepath.Join(root, "trial")
	for i := range probes {
		probe := &probes[i]
		if probe.Result == domain.VerificationPass {
			continue
		}
		failure := &kernel.BatchFailure{Reason: kernel.BatchCannotRun}
		probe.BatchFailure = failure
		if probe.Result != domain.VerificationFail {
			continue
		}
		req := plugin.VerifyRequest{
			RunID: run.ID, LeaseEpoch: run.LeaseEpoch, IntentRev: run.IntentRev,
			Fresh: true, Worktree: trialPath, Env: a.cpuEnv(),
			OnOutput: func() { a.touchLastEvent(run.ID, run.LeaseEpoch, a.now()) },
		}
		for _, check := range checks {
			if check.ID == probe.CheckID {
				req.Check = check
				break
			}
		}
		trial := func(commit string) domain.VerificationResult {
			t := kernel.BatchTrial{Commit: commit, Result: domain.VerificationInconclusive}
			if _, err := merge.RunGit(ctx, checkout, "worktree", "add", "--quiet", "--detach", trialPath, commit); err == nil {
				req.Commit = commit
				if res, err := a.verifier.Verify(ctx, req); err == nil && res.ReusedFrom == "" {
					t.Result, t.Evidence = res.Result, addEvidence(res)
				}
				_, _ = merge.RunGit(ctx, checkout, "worktree", "remove", "--force", trialPath)
			}
			failure.Trials = append(failure.Trials, t)
			return t.Result
		}
		parent := func(commit string) (string, error) {
			return gitLine(ctx, checkout, "rev-parse", "--verify", commit+"^1")
		}
		failure.Reason = traceBatchFailure(failure, history, historyReason, head, trial, parent)
	}
}

// batchHistory orders the recorded merges by Git history between green and the tested head.
func batchHistory(ctx context.Context, checkout, green, head string, merges []string) ([]string, string) {
	if !domain.ValidOID(green) {
		return nil, kernel.BatchNoGreen
	}
	if green == head {
		return []string{green}, ""
	}
	raw, err := merge.RunGit(ctx, checkout, "rev-list", "--first-parent", "--reverse", green+".."+head)
	commits := strings.Fields(raw)
	if err != nil || len(commits) == 0 {
		return nil, kernel.BatchHistoryLost
	}
	parent, err := gitLine(ctx, checkout, "rev-parse", commits[0]+"^1")
	if err != nil || parent != green {
		return nil, kernel.BatchHistoryLost
	}
	landed := make(map[string]bool, len(merges))
	for _, commit := range merges {
		landed[commit] = true
	}
	landed[head] = true // the tested head can include commits outside the ledger
	commits = slices.DeleteFunc(commits, func(commit string) bool { return !landed[commit] })
	return append([]string{green}, commits...), ""
}

func traceBatchFailure(failure *kernel.BatchFailure, history []string, historyReason, head string, trial func(string) domain.VerificationResult, parent func(string) (string, error)) string {
	switch trial(head) {
	case domain.VerificationPass:
		return kernel.BatchFlaky
	case domain.VerificationFail:
	default:
		return kernel.BatchCannotRun
	}
	if historyReason != "" {
		return historyReason
	}
	if len(history) == 1 {
		return kernel.BatchAlreadyRed
	}
	switch trial(history[0]) {
	case domain.VerificationFail:
		return kernel.BatchAlreadyRed
	case domain.VerificationPass:
	default:
		return kernel.BatchCannotRun
	}

	good, bad := 0, len(history)-1
	for bad-good > 1 {
		mid := good + (bad-good)/2
		switch trial(history[mid]) {
		case domain.VerificationPass:
			good = mid
		case domain.VerificationFail:
			bad = mid
		default:
			return kernel.BatchCannotRun
		}
	}
	// The failing observation is the head retry or a midpoint. Repeat the midpoint
	// and check its actual parent again, even when that parent passed in the search.
	if history[bad] != head {
		switch trial(history[bad]) {
		case domain.VerificationPass:
			return kernel.BatchFlaky
		case domain.VerificationFail:
		default:
			return kernel.BatchCannotRun
		}
	}
	previous, err := parent(history[bad])
	if err != nil {
		return kernel.BatchHistoryLost
	}
	switch trial(previous) {
	case domain.VerificationPass:
		failure.Culprit = history[bad]
		return ""
	case domain.VerificationFail:
		return kernel.BatchParentRed
	default:
		return kernel.BatchCannotRun
	}
}
