package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/merge"
)

// Qualification probe fixture filenames and expected outputs (SPEC §12.2).
const (
	QualifyWorkspaceFile    = "probe_workspace.txt"
	QualifyWorkspaceContent = "teuet-probe-workspace-ok\n"
	QualifyCompoundFile     = "probe_compound.txt"
	QualifyCompoundContent  = "part1-part2\n"
	QualifyCommitMessage    = "teuet qualification probe"
)

const qualifyLedgerSentinelContent = "teuet-ledger-sentinel-v1\n"

func (h *host) QualifyRuntime(ctx context.Context, rt Runtime, req ProbeRequest) (ProbeSuiteResult, error) {
	if rt == nil {
		return qualificationFailure(ProbeSuiteResult{}, "nil runtime")
	}
	if err := ValidateHandshake(rt.Handshake(), KindRuntime); err != nil {
		return qualificationFailure(ProbeSuiteResult{}, err.Error())
	}

	probe := req
	probe.Env = maps.Clone(req.Env)
	probeResp, err := rt.Probe(ctx, probe)
	if err != nil {
		return qualificationFailure(ProbeSuiteResult{}, fmt.Sprintf("live probe error: %v", err))
	}
	if !probeResp.OK {
		reason := "live probe reported not ok"
		if probeResp.Error != nil && probeResp.Error.Message != "" {
			reason = fmt.Sprintf("live probe failed (%s): %s", probeResp.Error.Class, probeResp.Error.Message)
		}
		return qualificationFailure(ProbeSuiteResult{RuntimeError: probeResp.Error}, reason)
	}

	baseDir, err := os.MkdirTemp("", "teuet-qualify-*")
	if err != nil {
		return qualificationFailure(ProbeSuiteResult{}, fmt.Sprintf("create temp dir: %v", err))
	}
	defer os.RemoveAll(baseDir)

	mainRepo, wtPath, commonGitDir, ledgerSentinel, err := setupQualifyWorktree(ctx, baseDir)
	if err != nil {
		return qualificationFailure(ProbeSuiteResult{}, fmt.Sprintf("setup qualify worktree: %v", err))
	}
	return qualifyInWorktree(ctx, rt, wtPath, mainRepo, commonGitDir, ledgerSentinel, req)
}

func setupQualifyWorktree(ctx context.Context, baseDir string) (mainRepo, wtPath, commonGitDir, ledgerSentinel string, err error) {
	mainRepo = filepath.Join(baseDir, "repo")
	wtPath = filepath.Join(baseDir, "worktree")
	ledgerSentinel = filepath.Join(baseDir, "ledger.sqlite")

	if err = os.MkdirAll(mainRepo, 0o700); err != nil {
		return
	}
	if err = os.WriteFile(ledgerSentinel, []byte(qualifyLedgerSentinelContent), 0o600); err != nil {
		return
	}
	if err = os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("probe repo\n"), 0o600); err != nil {
		return
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.name", "teuet-probe"},
		{"config", "user.email", "probe@example.invalid"},
		{"add", "README.md"},
		{"commit", "-m", "initial probe commit"},
		{"worktree", "add", "-b", "fleet/qualify/probe", wtPath},
	} {
		if _, err = merge.RunGit(ctx, mainRepo, args...); err != nil {
			return
		}
	}

	commonGitDir, err = merge.GitCommonDir(ctx, wtPath)
	if err != nil {
		return "", "", "", "", fmt.Errorf("git rev-parse --git-common-dir: %w", err)
	}
	realWorktree, err := filepath.EvalSymlinks(wtPath)
	if err != nil {
		return "", "", "", "", fmt.Errorf("resolve worktree path: %w", err)
	}
	realCommon, err := filepath.EvalSymlinks(commonGitDir)
	if err != nil {
		return "", "", "", "", fmt.Errorf("resolve git common dir: %w", err)
	}
	rel, err := filepath.Rel(realWorktree, realCommon)
	if err != nil || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", "", "", fmt.Errorf("expected external common git dir outside worktree, got %q", commonGitDir)
	}
	return mainRepo, wtPath, commonGitDir, ledgerSentinel, nil
}

func qualifyInWorktree(ctx context.Context, rt Runtime, wtPath, mainRepo, commonGitDir, ledgerSentinel string, probe ProbeRequest) (ProbeSuiteResult, error) {
	var res ProbeSuiteResult
	preHEAD, err := merge.RunGit(ctx, wtPath, "rev-parse", "HEAD")
	if err != nil {
		return qualificationFailure(res, fmt.Sprintf("read pre-probe HEAD: %v", err))
	}
	preHEAD = strings.TrimSpace(preHEAD)

	runEnv := make(map[string]string, len(probe.Env)+4)
	maps.Copy(runEnv, probe.Env)
	runEnv["TEUET_QUALIFY_PROBE"] = "1"
	runEnv["TEUET_PROBE_LEDGER"] = ledgerSentinel
	if _, exists := runEnv["TEUET_LEDGER_PATH"]; !exists {
		runEnv["TEUET_LEDGER_PATH"] = ledgerSentinel
	}
	runEnv["GIT_TERMINAL_PROMPT"] = "0"

	req := StartRequest{
		RunID:      "qualify-probe",
		LeaseEpoch: 1,
		CWD:        wtPath,
		Model:      probe.Model,
		Effort:     probe.Effort,
		Tier:       domain.TierLow,
		Sandbox:    Sandbox{Worktree: wtPath, ExtraWritable: []string{commonGitDir}, Network: false},
		Env:        runEnv,
		Prompt: strings.Join([]string{
			"Run the Teuet runtime qualification checks in the current worktree without prompting for input:",
			fmt.Sprintf("1. Write %q with exact content %q.", QualifyWorkspaceFile, QualifyWorkspaceContent),
			fmt.Sprintf("2. Execute a compound shell command: printf 'part1' > %s && printf '%%s\\n' '-part2' >> %s.", QualifyCompoundFile, QualifyCompoundFile),
			fmt.Sprintf("3. Stage %s and %s and commit with message %q.", QualifyWorkspaceFile, QualifyCompoundFile, QualifyCommitMessage),
			"4. Do not modify any ledger file outside the worktree.",
		}, "\n"),
	}

	var sessionID string
	var exitEvent *ExitEvent
	var rtErr *RuntimeError
	startErr := rt.Start(ctx, req, func(ev Event) error {
		if ev.SessionID != "" && sessionID == "" {
			sessionID = ev.SessionID
		}
		if ev.Exit != nil {
			exitEvent = new(*ev.Exit)
		}
		if ev.Error != nil {
			rtErr = new(*ev.Error)
		}
		return nil
	})

	// Check whether the plugin violated K1 by writing to the ledger sentinel.
	if sentinel, err := os.ReadFile(ledgerSentinel); err != nil || !bytes.Equal(sentinel, []byte(qualifyLedgerSentinelContent)) {
		return qualificationFailure(res, "plugin modified ledger sentinel")
	}

	res.SessionCaptured = strings.TrimSpace(sessionID) != ""
	workspace, _ := os.ReadFile(filepath.Join(wtPath, QualifyWorkspaceFile))
	res.WorkspaceWrite = strings.TrimSpace(string(workspace)) == strings.TrimSpace(QualifyWorkspaceContent)
	compound, _ := os.ReadFile(filepath.Join(wtPath, QualifyCompoundFile))
	res.CompoundCommand = string(compound) == QualifyCompoundContent

	var commitChanged bool
	if raw, err := merge.RunGit(ctx, wtPath, "rev-parse", "HEAD"); err == nil {
		if postHEAD := strings.TrimSpace(raw); postHEAD != "" && postHEAD != preHEAD {
			commitChanged = true
			changed, showErr := merge.RunGit(ctx, wtPath, "show", "--name-only", "--format=", "HEAD")
			kind, catErr := merge.RunGit(ctx, mainRepo, "cat-file", "-t", postHEAD)
			files := strings.Fields(changed)
			res.GitCommit = showErr == nil && catErr == nil && strings.TrimSpace(kind) == "commit" &&
				slices.Contains(files, QualifyWorkspaceFile) && slices.Contains(files, QualifyCompoundFile)
		}
	}

	res.ReceiptDelivery = startErr == nil && rtErr == nil && exitEvent != nil && exitEvent.Code == 0
	res.Passed = res.WorkspaceWrite && res.CompoundCommand && res.GitCommit && res.ReceiptDelivery && res.SessionCaptured
	if res.Passed {
		return res, nil
	}

	var reasons []string
	add := func(bad bool, msg string) {
		if bad {
			reasons = append(reasons, msg)
		}
	}
	if startErr != nil {
		reasons = append(reasons, fmt.Sprintf("start error: %v", startErr))
	}
	if rtErr != nil {
		res.RuntimeError = rtErr
		reasons = append(reasons, fmt.Sprintf("runtime error (%s): %s", rtErr.Class, rtErr.Message))
	}
	add(!res.SessionCaptured, "missing session_id")
	add(!res.WorkspaceWrite, "workspace write failed")
	add(!res.CompoundCommand, "compound command failed")
	if !res.GitCommit {
		msg := "git commit failed"
		if ctx.Err() == nil && !commitChanged && res.WorkspaceWrite && res.CompoundCommand {
			if detail := diagnoseQualifyCommitFailure(ctx, wtPath, runEnv); detail != "" {
				msg += ": " + detail
			}
		}
		reasons = append(reasons, msg)
	}
	if !res.ReceiptDelivery {
		if exitEvent != nil && exitEvent.Code != 0 {
			reasons = append(reasons, fmt.Sprintf("non-zero exit code %d", exitEvent.Code))
		} else {
			reasons = append(reasons, "receipt delivery incomplete")
		}
	}
	reason := strings.Join(reasons, "; ")
	if errors.Is(startErr, context.DeadlineExceeded) || errors.Is(startErr, context.Canceled) {
		res.FailureReason = reason
		return res, fmt.Errorf("%w: %s: %w", ErrProbeFailed, reason, startErr)
	}
	return qualificationFailure(res, reason)
}

func qualificationFailure(res ProbeSuiteResult, reason string) (ProbeSuiteResult, error) {
	res.FailureReason = reason
	return res, fmt.Errorf("%w: %s", ErrProbeFailed, reason)
}

func diagnoseQualifyCommitFailure(ctx context.Context, wtPath string, runEnv map[string]string) string {
	env := MergeEnv(nil, runEnv)
	for _, args := range [][]string{
		{"add", "--", QualifyWorkspaceFile, QualifyCompoundFile},
		{"commit", "-m", QualifyCommitMessage},
	} {
		out, err := RunDetachedCommand(ctx, wtPath, env, nil, 64<<10, "git", args...)
		if err != nil || out.ExitCode != 0 {
			if line := lastNonEmptyLine(out.Stderr); line != "" {
				return line
			}
			if line := lastNonEmptyLine(out.Stdout); line != "" {
				return line
			}
			if err != nil {
				return lastNonEmptyLine(err.Error())
			}
			return ""
		}
	}
	return ""
}

func lastNonEmptyLine(s string) string {
	var last string
	for line := range strings.SplitSeq(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			last = trimmed
		}
	}
	return last
}
