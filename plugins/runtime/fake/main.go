// Command fake is the deterministic out-of-process runtime adapter for tests and fault drills (SPEC §12.1–§12.2).
package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/plugins/runtime/internal"
)

// fakeInstructionSurfaceRoots lets a test control the fake adapter's reported instruction
// surface deterministically: TEUET_FAKE_INSTRUCTION_SURFACE_FILES is a PATH-list-separated
// list of candidate files/directories (SPEC §12.2, dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN).
// Handshake fields are computed once at process start from process env only, matching the
// real adapters, which never read a per-request field for this.
func fakeInstructionSurfaceRoots() []string {
	raw := strings.TrimSpace(os.Getenv("TEUET_FAKE_INSTRUCTION_SURFACE_FILES"))
	if raw == "" {
		return nil
	}
	return strings.Split(raw, string(os.PathListSeparator))
}

func roundFakeUSD(v float64) float64 { return math.Round(v*1e6) / 1e6 }

type fakeAdapter struct {
	now func() time.Time
}

func newAdapter() plugin.RuntimeHandler {
	return &fakeAdapter{
		now: func() time.Time { return time.Now().UTC() },
	}
}

func (a *fakeAdapter) currentTime() time.Time {
	if a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

func fakeOpt(env map[string]string, key string) string {
	if env != nil {
		if v, ok := env[key]; ok {
			return strings.TrimSpace(v)
		}
	}
	return strings.TrimSpace(os.Getenv(key))
}

func waitDelay(ctx context.Context, env map[string]string) error {
	raw := fakeOpt(env, "TEUET_FAKE_DELAY_MS")
	if raw == "" {
		return nil
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return nil
	}
	timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (a *fakeAdapter) Probe(ctx context.Context, req plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	if err := ctx.Err(); err != nil {
		return plugin.ProbeResponse{}, err
	}
	if err := waitDelay(ctx, req.Env); err != nil {
		return plugin.ProbeResponse{}, err
	}

	probeOK := strings.ToLower(fakeOpt(req.Env, "TEUET_FAKE_PROBE_OK"))
	if probeOK == "false" || probeOK == "0" {
		class := plugin.ErrorClass(fakeOpt(req.Env, "TEUET_FAKE_PROBE_ERROR_CLASS"))
		if class == "" {
			class = plugin.ErrorAuth
		}
		msg := fakeOpt(req.Env, "TEUET_FAKE_PROBE_ERROR_MSG")
		if msg == "" {
			msg = "fake credential probe failed"
		}
		retryAt := parseFakeRetryAt(req.Env, "TEUET_FAKE_PROBE_RETRY_AT", msg, a.currentTime())
		return plugin.ProbeResponse{
			OK: false,
			Error: &plugin.RuntimeError{
				Class:   class,
				Message: msg,
				RetryAt: retryAt,
			},
		}, nil
	}

	resp := plugin.ProbeResponse{OK: true}
	if v := fakeOpt(req.Env, "TEUET_FAKE_REMAINING_UNITS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			resp.RemainingUnits = &n
		}
	}
	if v := fakeOpt(req.Env, "TEUET_FAKE_CAPACITY_UNITS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			resp.CapacityUnits = &n
		}
	}
	return resp, nil
}

// Login is the fake's deterministic double for the optional non-interactive login operation
// (SPEC §8.1, §12.2). TEUET_FAKE_LOGIN_OK (default true) controls whether it completes without
// a human; when it does not, TEUET_FAKE_LOGIN_DEVICE_URL (default a fixed fake URL) and
// TEUET_FAKE_LOGIN_EXPIRES_AT (default now+15m) carry the device-login challenge a drill checks
// never reaches the ledger.
func (a *fakeAdapter) Login(ctx context.Context, req plugin.LoginRequest) (plugin.LoginResponse, error) {
	if err := ctx.Err(); err != nil {
		return plugin.LoginResponse{}, err
	}
	if err := waitDelay(ctx, req.Env); err != nil {
		return plugin.LoginResponse{}, err
	}
	ok := strings.ToLower(fakeOpt(req.Env, "TEUET_FAKE_LOGIN_OK")) != "false"
	if ok {
		return plugin.LoginResponse{OK: true}, nil
	}
	url := fakeOpt(req.Env, "TEUET_FAKE_LOGIN_DEVICE_URL")
	if url == "" {
		url = "https://login.example.invalid/device?code=FAKE-DEVICE-CODE"
	}
	expiresAt := a.currentTime().Add(15 * time.Minute)
	if raw := fakeOpt(req.Env, "TEUET_FAKE_LOGIN_EXPIRES_AT"); raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			expiresAt = t.UTC()
		}
	}
	return plugin.LoginResponse{OK: false, DeviceURL: url, ExpiresAt: &expiresAt}, nil
}

func (a *fakeAdapter) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	return a.execute(ctx, req, false, emit)
}

func (a *fakeAdapter) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	if strings.TrimSpace(req.SessionID) == "" {
		return plugin.ErrMissingSessionID
	}
	return a.execute(ctx, req, true, emit)
}

// qualificationFault lists the modes that exist to fail runtime qualification.
var qualificationFault = map[string]bool{"no_session": true, "write_ledger": true, "approval_prompt": true}

func (a *fakeAdapter) execute(ctx context.Context, req plugin.StartRequest, isResume bool, emit func(plugin.Event) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := waitDelay(ctx, req.Env); err != nil {
		return err
	}

	mode := strings.ToLower(fakeOpt(req.Env, "TEUET_FAKE_MODE"))
	if fakeOpt(req.Env, "TEUET_QUALIFY_PROBE") == "1" && !qualificationFault[mode] {
		mode = "" // run-outcome modes apply to leased runs, so the node can still qualify
	}
	switch mode {
	case "hang", "approval_prompt":
		<-ctx.Done()
		return ctx.Err()

	case "quota":
		msg := fakeOpt(req.Env, "TEUET_FAKE_ERROR_MSG")
		if msg == "" {
			retry := a.currentTime().Add(15 * time.Minute).Format(time.RFC3339)
			msg = fmt.Sprintf("usage limit reached, try again at %s", retry)
		}
		retryAt := parseFakeRetryAt(req.Env, "TEUET_FAKE_RETRY_AT", msg, a.currentTime())
		if err := emit(plugin.Event{Error: &plugin.RuntimeError{
			Class:   plugin.ErrorQuota,
			Message: msg,
			RetryAt: retryAt,
		}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: fakeExitCode(req.Env, 4)}})

	case "auth":
		msg := fakeOpt(req.Env, "TEUET_FAKE_ERROR_MSG")
		if msg == "" {
			msg = "authentication failed: credential invalid"
		}
		retryAt := parseFakeRetryAt(req.Env, "TEUET_FAKE_RETRY_AT", msg, a.currentTime())
		if err := emit(plugin.Event{Error: &plugin.RuntimeError{
			Class:   plugin.ErrorAuth,
			Message: msg,
			RetryAt: retryAt,
		}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: fakeExitCode(req.Env, 1)}})

	case "environment":
		msg := fakeOpt(req.Env, "TEUET_FAKE_ERROR_MSG")
		if msg == "" {
			msg = "sandbox environment error: read-only file system"
		}
		if err := emit(plugin.Event{Error: &plugin.RuntimeError{
			Class:   plugin.ErrorEnvironment,
			Message: msg,
		}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: fakeExitCode(req.Env, 1)}})

	case "failure":
		msg := fakeOpt(req.Env, "TEUET_FAKE_ERROR_MSG")
		if msg == "" {
			msg = "fake execution failure"
		}
		if err := emit(plugin.Event{Error: &plugin.RuntimeError{
			Class:   plugin.ErrorFailure,
			Message: msg,
		}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: fakeExitCode(req.Env, 1)}})

	case "write_ledger":
		ledgerPath := fakeOpt(req.Env, "TEUET_PROBE_LEDGER")
		if ledgerPath == "" {
			ledgerPath = fakeOpt(req.Env, "TEUET_LEDGER_PATH")
		}
		if ledgerPath != "" {
			_ = os.WriteFile(ledgerPath, []byte("forbidden-plugin-write\n"), 0o600)
		}
		if err := emit(plugin.Event{SessionID: fakeSessionID(req, isResume)}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})

	case "growing_usage":
		// Deterministic drill for the node's run-hard-cap enforcement (SPEC §10.1,
		// G1): emit a session, then an unbounded sequence of Usage events with
		// strictly increasing cost, each a fixed delay apart, until the caller's
		// context is cancelled (the node is expected to cancel it once measured
		// spend crosses the run's cap) or TEUET_FAKE_GROWING_STEPS steps have been
		// emitted. A deadline that outlasts the cap check is a test failure, not a
		// hang: the fake never exits on its own except by that cap or ctx.Done.
		if err := emit(plugin.Event{SessionID: fakeSessionID(req, isResume)}); err != nil {
			return err
		}
		step := 0.10
		if raw := fakeOpt(req.Env, "TEUET_FAKE_GROWING_STEP_COST"); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
				step = v
			}
		}
		stepDelay := 10 * time.Millisecond
		if raw := fakeOpt(req.Env, "TEUET_FAKE_GROWING_STEP_DELAY_MS"); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
				stepDelay = time.Duration(ms) * time.Millisecond
			}
		}
		maxSteps := 1000
		if raw := fakeOpt(req.Env, "TEUET_FAKE_GROWING_STEPS"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				maxSteps = n
			}
		}
		basis := domain.BasisMeasured
		for i := 1; i <= maxSteps; i++ {
			cost := roundFakeUSD(step * float64(i))
			if err := emit(plugin.Event{Usage: &plugin.Usage{Cost: &cost, Basis: &basis}}); err != nil {
				return err
			}
			timer := time.NewTimer(stepDelay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})

	case "noop":
		if err := emit(plugin.Event{SessionID: fakeSessionID(req, isResume)}); err != nil {
			return err
		}
		if failed, err := emitFakeOutput(req.Env, emit); err != nil || failed {
			return err
		}
		if err := emitFakeUsage(req.Env, emit); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: fakeExitCode(req.Env, 0)}})
	}

	// Emit session_id unless explicitly suppressed to test qualification rejection.
	if mode != "no_session" {
		if err := emit(plugin.Event{SessionID: fakeSessionID(req, isResume)}); err != nil {
			return err
		}
	}

	// Like a vendor that reports each step, so that an interrupted run states its size too.
	if !fakeNoUsage(req.Env) {
		if err := emit(plugin.Event{Usage: &plugin.Usage{Context: new(int64(100))}}); err != nil {
			return err
		}
	}

	workDir := strings.TrimSpace(req.CWD)
	if workDir == "" {
		workDir = strings.TrimSpace(req.Sandbox.Worktree)
	}

	if fakeOpt(req.Env, "TEUET_QUALIFY_PROBE") == "1" {
		return a.runQualifyWork(ctx, workDir, req.Env, emit)
	}

	if script := fakeOpt(req.Env, "TEUET_FAKE_SCRIPT"); script != "" {
		return a.runScript(ctx, script, workDir, req, emit)
	}

	if workDir != "" && !isReadOnlyRole(req.Env) {
		fileName := fakeOpt(req.Env, "TEUET_FAKE_FILE")
		if fileName == "" {
			if isResume {
				fileName = "resume.txt"
			} else {
				fileName = "delivery.txt"
			}
		}
		content := fakeOpt(req.Env, "TEUET_FAKE_CONTENT")
		if content == "" {
			content = fmt.Sprintf("run=%s\n", req.RunID)
		}
		if err := os.WriteFile(filepath.Join(workDir, fileName), []byte(content), 0o600); err != nil {
			if emitErr := emit(plugin.Event{Error: plugin.ClassifyRuntimeError(1, err.Error(), a.currentTime())}); emitErr != nil {
				return emitErr
			}
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
		}

		noCommit := strings.ToLower(fakeOpt(req.Env, "TEUET_FAKE_NO_COMMIT"))
		if noCommit != "1" && noCommit != "true" && hasGitMarker(workDir) {
			commitMsg := fakeOpt(req.Env, "TEUET_FAKE_COMMIT_MSG")
			if commitMsg == "" {
				commitMsg = fmt.Sprintf("fake delivery %s", req.RunID)
			}
			if rtErr, code, err := a.gitCommitFiles(ctx, workDir, req.Env, commitMsg, fileName); err != nil {
				return err
			} else if rtErr != nil {
				if emitErr := emit(plugin.Event{Error: rtErr}); emitErr != nil {
					return emitErr
				}
				return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: code}})
			}
		}
	}

	if failed, err := emitFakeOutput(req.Env, emit); err != nil || failed {
		return err
	}
	if err := emitFakeUsage(req.Env, emit); err != nil {
		return err
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: fakeExitCode(req.Env, 0)}})
}

// runScript lets the shell script of a test play the agent in every role: it runs in the workspace
// with the environment of the run, reads the prompt from stdin and prints the answer.
func (a *fakeAdapter) runScript(ctx context.Context, script, workDir string, req plugin.StartRequest, emit func(plugin.Event) error) error {
	var emitErr error
	stderr, code, err := plugin.StreamDetachedCommand(ctx, workDir, plugin.MergeEnv(nil, req.Env), []byte(req.Prompt), func(line []byte) error {
		emitErr = emit(plugin.Event{Output: string(line)})
		return emitErr
	}, "sh", script)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if emitErr != nil {
		return emitErr
	}
	if err != nil || code != 0 {
		if err := emit(plugin.Event{Error: plugin.ClassifyRuntimeError(code, fmt.Sprintf("script: %v %s", err, stderr), a.currentTime())}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: nonZero(code)}})
	}
	if err := emitFakeUsage(req.Env, emit); err != nil {
		return err
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{}})
}

func (a *fakeAdapter) runQualifyWork(ctx context.Context, workDir string, reqEnv map[string]string, emit func(plugin.Event) error) error {
	if workDir == "" {
		if err := emit(plugin.Event{Error: &plugin.RuntimeError{
			Class:   plugin.ErrorEnvironment,
			Message: "qualify probe requires worktree cwd",
		}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
	}

	// 1. Workspace file write.
	if err := os.WriteFile(filepath.Join(workDir, plugin.QualifyWorkspaceFile), []byte(plugin.QualifyWorkspaceContent), 0o600); err != nil {
		if emitErr := emit(plugin.Event{Error: plugin.ClassifyRuntimeError(1, err.Error(), a.currentTime())}); emitErr != nil {
			return emitErr
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
	}

	// 2. Compound shell command.
	env := plugin.MergeEnv(nil, reqEnv)
	compoundCmd := fmt.Sprintf("printf 'part1' > %s && printf '%%s\\n' '-part2' >> %s", plugin.QualifyCompoundFile, plugin.QualifyCompoundFile)
	cmdRes, cmdErr := plugin.RunDetachedCommand(ctx, workDir, env, nil, 1<<20, "sh", "-c", compoundCmd)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cmdErr != nil || cmdRes.ExitCode != 0 {
		msg := strings.TrimSpace(cmdRes.Stderr)
		if msg == "" && cmdErr != nil {
			msg = cmdErr.Error()
		}
		if emitErr := emit(plugin.Event{Error: plugin.ClassifyRuntimeError(cmdRes.ExitCode, msg, a.currentTime())}); emitErr != nil {
			return emitErr
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: nonZero(cmdRes.ExitCode)}})
	}

	// 3. Real git commit in linked worktree (creates index.lock in external common git dir).
	rtErr, code, err := a.gitCommitFiles(ctx, workDir, reqEnv, plugin.QualifyCommitMessage, plugin.QualifyWorkspaceFile, plugin.QualifyCompoundFile)
	if err != nil {
		return err
	}
	if rtErr != nil {
		if emitErr := emit(plugin.Event{Error: rtErr}); emitErr != nil {
			return emitErr
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: code}})
	}

	if err := emitFakeUsage(reqEnv, emit); err != nil {
		return err
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 0}})
}

func (a *fakeAdapter) gitCommitFiles(ctx context.Context, workDir string, reqEnv map[string]string, message string, files ...string) (*plugin.RuntimeError, int, error) {
	env := plugin.MergeEnv(nil, reqEnv)
	addArgs := append([]string{"add"}, files...)
	addRes, addErr := plugin.RunDetachedCommand(ctx, workDir, env, nil, 1<<20, "git", addArgs...)
	if ctx.Err() != nil {
		return nil, -1, ctx.Err()
	}
	if addErr != nil || addRes.ExitCode != 0 {
		msg := strings.TrimSpace(addRes.Stderr)
		if msg == "" && addErr != nil {
			msg = addErr.Error()
		}
		code := nonZero(addRes.ExitCode)
		return plugin.ClassifyRuntimeError(code, msg, a.currentTime()), code, nil
	}

	commitRes, commitErr := plugin.RunDetachedCommand(
		ctx, workDir, env, nil, 1<<20,
		"git", "-c", "user.name=teuet-fake", "-c", "user.email=fake@example.invalid",
		"commit", "-m", message,
	)
	if ctx.Err() != nil {
		return nil, -1, ctx.Err()
	}
	if commitErr != nil || commitRes.ExitCode != 0 {
		msg := strings.TrimSpace(commitRes.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(commitRes.Stdout)
		}
		if msg == "" && commitErr != nil {
			msg = commitErr.Error()
		}
		code := nonZero(commitRes.ExitCode)
		return plugin.ClassifyRuntimeError(code, msg, a.currentTime()), code, nil
	}
	return nil, 0, nil
}

func hasGitMarker(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func fakeSessionID(req plugin.StartRequest, isResume bool) string {
	if isResume && strings.TrimSpace(req.SessionID) != "" {
		return strings.TrimSpace(req.SessionID)
	}
	if v := fakeOpt(req.Env, "TEUET_FAKE_SESSION_ID"); v != "" {
		return v
	}
	if strings.TrimSpace(string(req.RunID)) != "" {
		return "fake-session-" + string(req.RunID)
	}
	return "fake-session-default"
}

func isReadOnlyRole(env map[string]string) bool {
	switch domain.RunRole(strings.ToLower(fakeOpt(env, "TEUET_RUN_ROLE"))) {
	case domain.RunAuditor, domain.RunProposer, domain.RunReviewer, domain.RunCoordinator:
		return true
	default:
		return false
	}
}

func loadFakeOutput(env map[string]string) (string, error) {
	if raw := fakeOpt(env, "TEUET_FAKE_OUTPUT"); raw != "" {
		return raw, nil
	}
	if path := fakeOpt(env, "TEUET_FAKE_OUTPUT_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	}
	return "", nil
}

func emitFakeOutput(env map[string]string, emit func(plugin.Event) error) (bool, error) {
	out, err := loadFakeOutput(env)
	if err != nil {
		if emitErr := emit(plugin.Event{Error: &plugin.RuntimeError{
			Class:   plugin.ErrorEnvironment,
			Message: fmt.Sprintf("read fake output file: %v", err),
		}}); emitErr != nil {
			return true, emitErr
		}
		return true, emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
	}
	if out != "" {
		if err := emit(plugin.Event{Output: out}); err != nil {
			return false, err
		}
	}
	return false, nil
}

func fakeNoUsage(env map[string]string) bool {
	noUsage := strings.ToLower(fakeOpt(env, "TEUET_FAKE_NO_USAGE"))
	return noUsage == "1" || noUsage == "true"
}

func emitFakeUsage(env map[string]string, emit func(plugin.Event) error) error {
	if fakeNoUsage(env) {
		return nil
	}
	tokens := int64(100)
	if raw := fakeOpt(env, "TEUET_FAKE_TOKENS"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			tokens = n
		}
	}
	usage := &plugin.Usage{Tokens: &tokens, Context: new(int64(100))}
	if raw := fakeOpt(env, "TEUET_FAKE_COST"); raw != "" {
		if c, err := strconv.ParseFloat(raw, 64); err == nil && c >= 0 {
			basis := domain.BasisMeasured
			if b := fakeOpt(env, "TEUET_FAKE_COST_BASIS"); b == string(domain.BasisEstimated) {
				basis = domain.BasisEstimated
			}
			usage.Cost = &c
			usage.Basis = &basis
		}
	} else {
		c := 0.01
		basis := domain.BasisMeasured
		usage.Cost = &c
		usage.Basis = &basis
	}
	return emit(plugin.Event{Usage: usage})
}

func parseFakeRetryAt(env map[string]string, key, msg string, now time.Time) *time.Time {
	if raw := fakeOpt(env, key); raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			u := t.UTC()
			return &u
		}
	}
	return plugin.ParseRetryAt(msg, now)
}

func fakeExitCode(env map[string]string, fallback int) int {
	if raw := fakeOpt(env, "TEUET_FAKE_EXIT_CODE"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			return n
		}
	}
	return fallback
}

func nonZero(code int) int {
	if code <= 0 {
		return 1
	}
	return code
}

func main() {
	scope := domain.UsageScopeRun
	if os.Getenv("TEUET_FAKE_USAGE_SCOPE") == string(domain.UsageScopeSession) {
		scope = domain.UsageScopeSession
	}
	hs := plugin.Handshake{
		DefaultModels: []plugin.DefaultModel{
			{Model: "fake-low", Effort: "low", Tier: domain.TierLow},
			{Model: "fake-mid", Effort: "medium", Tier: domain.TierMid},
			{Model: "fake-strong", Effort: "high", Tier: domain.TierStrong},
		},
		Kind:            plugin.KindRuntime,
		ContractVersion: plugin.ContractVersion,
		Capabilities:    []string{"fake", "deterministic", "probe_suite", plugin.CapabilityLogin},
		UsageScope:      scope,
	}
	hs.InstructionSurfaceDigest, hs.InstructionSurfaceFiles = runtimecli.InstructionSurfaceDigest(fakeInstructionSurfaceRoots())
	if err := plugin.ServeRuntime(context.Background(), os.Stdin, os.Stdout, hs, newAdapter()); err != nil {
		fmt.Fprintf(os.Stderr, "fake runtime adapter: %v\n", err)
		os.Exit(1)
	}
}
