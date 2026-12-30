// Command codex is the out-of-process Codex CLI runtime adapter plugin (SPEC §12.1–§12.2).
package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/plugins/runtime/internal"
)

var requiredCodexExecFlags = []string{
	"--json",
	"-C",
	"--sandbox",
	"-m",
	"-c",
	"--add-dir",
	"--skip-git-repo-check",
}

type codexAdapter struct {
	binary       string
	now          func() time.Time
	quotaTimeout time.Duration // zero means codexQuotaTimeout
}

func newAdapter() plugin.RuntimeHandler {
	return &codexAdapter{
		binary: os.Getenv("TEUET_CODEX_BIN"),
		now:    time.Now, // node-local: a bare "try again at 7:14 PM" is this wall clock
	}
}

func (a *codexAdapter) resolveBinary(env map[string]string) string {
	return (runtimecli.CLI{Name: "codex", Binary: a.binary}).ResolveBinary(env)
}

func (a *codexAdapter) currentTime() time.Time {
	// Local, not UTC: a vendor's bare "try again at 9:05 AM" is this node's wall clock,
	// and plugin.ParseRetryAt reads it in this time's Location (it returns UTC).
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func codexEffort(req plugin.StartRequest) string {
	return runtimecli.Effort(req.Effort, req.Tier, "xhigh")
}

func buildCodexStartArgs(req plugin.StartRequest) []string {
	return append(appendCodexArgs([]string{"exec"}, req), "-")
}

// buildCodexResumeArgs resumes a session. codex-cli 0.177's `codex exec
// resume` subcommand does not accept -C/--sandbox/--add-dir (they are
// exec-level options: "codex exec [OPTIONS] <COMMAND> [ARGS]"), so every
// exec-level flag must be placed before the "resume" subcommand, not after
// it. --skip-git-repo-check is accepted at both levels but is placed here
// too for consistency with the start argv.
func buildCodexResumeArgs(req plugin.StartRequest) ([]string, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		return nil, plugin.ErrMissingSessionID
	}
	args := appendCodexArgs([]string{"exec"}, req)
	return append(args, "resume", sessionID, "-"), nil
}

func appendCodexArgs(args []string, req plugin.StartRequest) []string {
	args = append(args, "--json")
	if workDir := runtimecli.WorkDir(req); workDir != "" {
		args = append(args, "-C", workDir)
	}
	// Runs already execute inside a node-managed worktree, so isolation is the
	// node/container boundary, not codex's own sandbox (the same reasoning
	// that gives claude bypassPermissions and grok --always-approve; see
	// plugins/runtime/README.md). workspace-write keeps every .git directory
	// read-only even with --add-dir, so git commit fails in a linked
	// worktree; danger-full-access is required for a real run to commit.
	// --add-dir only widens workspace-write's own writable roots, so it is
	// meaningless (and dropped) under danger-full-access.
	args = append(args, "--sandbox", "danger-full-access")
	if m := strings.TrimSpace(req.Model); m != "" {
		args = append(args, "-m", m)
	}
	args = append(args, "-c", fmt.Sprintf(`model_reasoning_effort=%q`, codexEffort(req)))
	// A resumed thread keeps the approval policy it was saved with; codex-cli 0.178 `exec`
	// rejects every approval request non-interactively, so a thread saved with on-request
	// approvals fails its first write. Runs are headless by construction: never ask.
	args = append(args, "-c", `approval_policy="never"`)
	// codexRunEnv hides the owner's home from codex; the commands the worker runs still need it
	// for git, ssh and tool caches.
	if home := cmp.Or(req.Env["HOME"], os.Getenv("HOME")); home != "" && runtimecli.IsolateUserConfig(req.Env) {
		args = append(args, "-c", fmt.Sprintf(`shell_environment_policy.set.HOME=%q`, home))
	}
	// Node-managed worktrees are not necessarily trusted git repos/dirs from
	// Codex's point of view; without this the live probe and real runs can
	// fail with "Not inside a trusted directory" outside a recognized repo.
	return append(args, "--skip-git-repo-check")
}

// codexInstructionSurfaceRoots names the fixed, well-known locations of codex's own
// user-level configuration under base — global AGENTS.md, config, prompts, and skills
// (SPEC §12.2, dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN). It excludes auth.json.
func codexInstructionSurfaceRoots(base string) []string {
	if strings.TrimSpace(base) == "" {
		return nil
	}
	return []string{
		filepath.Join(base, "AGENTS.md"),
		filepath.Join(base, "config.toml"),
		filepath.Join(base, "prompts"),
		filepath.Join(base, "skills"),
	}
}

// codexRunEnv builds the merged process env for one codex invocation. When the node asked for
// isolate_user_config, CODEX_HOME is a private, project-only directory that still carries the
// real auth file, and so is HOME, because codex also loads skills from $HOME/.agents (SPEC
// §9.3, §12.2; dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN).
// Isolation off returns env unchanged and a no-op cleanup; the caller always calls cleanup
// once the command using env has exited.
func codexRunEnv(req plugin.StartRequest) (env []string, cleanup func(), err error) {
	env = plugin.MergeEnv(nil, req.Env)
	cleanup = func() {}
	if !runtimecli.IsolateUserConfig(req.Env) {
		return env, cleanup, nil
	}
	runTemp := req.Env["TMPDIR"]
	if runTemp != "" {
		// codex makes no helper commands in a home below its TMPDIR, so that goes beside the home.
		temp := filepath.Join(runTemp, "codex")
		if err := os.MkdirAll(temp, 0o700); err != nil {
			return env, cleanup, err
		}
		env = runtimecli.SetEnv(runtimecli.SetEnv(env, "TMPDIR", temp), "GOTMPDIR", temp)
	}
	home, cleanupHome, err := runtimecli.IsolatedCodexHome(runTemp, runtimecli.CodexHome(req.Env), req.SessionID)
	if err != nil {
		return env, cleanup, err
	}
	env = runtimecli.SetEnv(env, "CODEX_HOME", home)
	return runtimecli.SetEnv(env, "HOME", home), cleanupHome, nil
}

func (a *codexAdapter) Probe(ctx context.Context, req plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	if err := ctx.Err(); err != nil {
		return plugin.ProbeResponse{}, err
	}
	bin := a.resolveBinary(req.Env)
	env := plugin.MergeEnv(nil, req.Env)

	// Re-read --help of the installed binary and fail when any required flag is absent.
	helpRes, helpErr := plugin.RunDetachedCommand(ctx, "", env, nil, 512<<10, bin, "exec", "--help")
	if ctx.Err() != nil {
		return plugin.ProbeResponse{}, ctx.Err()
	}
	helpText := helpRes.Stdout + "\n" + helpRes.Stderr
	if helpErr != nil {
		return plugin.ProbeResponse{
			OK: false,
			Error: &plugin.RuntimeError{
				Class:   plugin.ErrorEnvironment,
				Message: fmt.Sprintf("codex exec --help failed: %v", helpErr),
			},
		}, nil
	}
	for _, flag := range requiredCodexExecFlags {
		if !strings.Contains(helpText, flag) {
			return plugin.ProbeResponse{
				OK: false,
				Error: &plugin.RuntimeError{
					Class:   plugin.ErrorEnvironment,
					Message: fmt.Sprintf("codex exec --help missing required flag %s", flag),
				},
			}, nil
		}
	}

	tmpDir, err := os.MkdirTemp("", "teuet-codex-probe-*")
	if err != nil {
		return plugin.ProbeResponse{}, err
	}
	defer os.RemoveAll(tmpDir)

	// Build the real resume argv (the one Resume() would send) and check the
	// installed CLI's argument parser accepts it, instead of only checking
	// that "codex exec resume --help" text mentions a flag by name. On
	// codex-cli 0.177, `codex exec resume` rejects exec-level options
	// (-C/--sandbox/--add-dir) placed after the "resume" subcommand, so a
	// text-only check of resume --help would not have caught that argv was
	// rejected at runtime with "unexpected argument".
	resumeArgs, resumeArgsErr := buildCodexResumeArgs(plugin.StartRequest{
		SessionID: "teuet-probe-session",
		CWD:       tmpDir,
		Model:     req.Model,
	})
	if resumeArgsErr != nil {
		return plugin.ProbeResponse{}, resumeArgsErr
	}
	resumeArgs[len(resumeArgs)-1] = "--help" // replace the stdin prompt marker; only argv parsing is checked
	resumeCheck, resumeCheckErr := plugin.RunDetachedCommand(ctx, tmpDir, env, nil, 512<<10, bin, resumeArgs...)
	if ctx.Err() != nil {
		return plugin.ProbeResponse{}, ctx.Err()
	}
	resumeCheckText := resumeCheck.Stdout + "\n" + resumeCheck.Stderr
	if resumeCheckErr != nil || strings.Contains(resumeCheckText, "unexpected argument") {
		return plugin.ProbeResponse{
			OK: false,
			Error: &plugin.RuntimeError{
				Class:   plugin.ErrorEnvironment,
				Message: fmt.Sprintf("codex rejected resume argv %q: %s", resumeArgs, strings.TrimSpace(resumeCheckText)),
			},
		}, nil
	}

	if rtErr := checkCodexLoginStatus(ctx, bin, env); rtErr != nil {
		if ctx.Err() != nil {
			return plugin.ProbeResponse{}, ctx.Err()
		}
		return plugin.ProbeResponse{OK: false, Error: rtErr}, nil
	}
	if ctx.Err() != nil {
		return plugin.ProbeResponse{}, ctx.Err()
	}

	resp := plugin.ProbeResponse{OK: true}
	a.applyCodexUsage(ctx, tmpDir, bin, env, req.QuotaModels(), &resp)
	if ctx.Err() != nil {
		return plugin.ProbeResponse{}, ctx.Err()
	}
	return resp, nil
}

// checkCodexLoginStatus runs the codex CLI's own read-only "login status" subcommand and
// reports an auth-class RuntimeError when it is not logged in. "codex login status" prints
// "Logged in ..." or "Not logged in" on stderr and exits 0 or 1, respectively.
// A warning may precede the status line.
func checkCodexLoginStatus(ctx context.Context, bin string, env []string) *plugin.RuntimeError {
	res, err := plugin.RunDetachedCommand(ctx, "", env, nil, 64<<10, bin, "login", "status")
	if ctx.Err() != nil {
		return nil
	}
	if err == nil {
		output := strings.TrimSpace(res.Stdout) + "\n" + strings.TrimSpace(res.Stderr)
		for line := range strings.SplitSeq(output, "\n") {
			if strings.HasPrefix(line, "Logged in") {
				return nil
			}
		}
	}
	msg := strings.TrimSpace(runtimecli.FirstText(res.Stdout, res.Stderr))
	if msg == "" {
		msg = "codex login status reported not logged in"
	}
	return &plugin.RuntimeError{Class: plugin.ErrorAuth, Message: msg, LoginCommand: codexLoginCommand}
}

const codexLoginCommand = "codex login"

const codexQuotaTimeout = 5 * time.Second

var errCodexQuotaShape = errors.New("unexpected Codex quota response")

func (a *codexAdapter) applyCodexUsage(ctx context.Context, dir, bin string, env, models []string, resp *plugin.ProbeResponse) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(a.quotaTimeout, codexQuotaTimeout))
	defer cancel()
	var result json.RawMessage
	err := plugin.ExchangeDetachedCommand(ctx, dir, env, func(stdin io.WriteCloser, stdout io.Reader) error {
		lines := bufio.NewScanner(stdout)
		if err := initializeCodexRPC(stdin, lines); err != nil {
			return err
		}
		if _, err := io.WriteString(stdin, `{"id":2,"method":"account/rateLimits/read"}`+"\n"); err != nil {
			return err
		}
		var err error
		result, err = readCodexRPCResult(lines, "2")
		return err
	}, bin, "app-server", "--stdio")
	if err != nil {
		resp.QuotaUnavailable = plugin.QuotaSourceUnavailable
		if errors.Is(err, errCodexQuotaShape) {
			resp.QuotaUnavailable = plugin.QuotaUnexpectedShape
		}
		return
	}
	if !parseCodexQuota(result, models, resp) {
		resp.QuotaUnavailable = plugin.QuotaUnexpectedShape
	}
}

func initializeCodexRPC(stdin io.Writer, lines *bufio.Scanner) error {
	if _, err := io.WriteString(stdin, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"teuet","version":"1.0"}}}`+"\n"); err != nil {
		return err
	}
	if _, err := readCodexRPCResult(lines, "1"); err != nil {
		return err
	}
	_, err := io.WriteString(stdin, `{"method":"initialized"}`+"\n")
	return err
}

func readCodexRPCResult(lines *bufio.Scanner, id string) (json.RawMessage, error) {
	for lines.Scan() {
		var reply struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(lines.Bytes(), &reply); err != nil {
			return nil, errCodexQuotaShape
		}
		if string(reply.ID) != id {
			continue // notifications and replies for other requests
		}
		if len(reply.Error) > 0 && string(reply.Error) != "null" {
			return nil, errors.New("Codex app-server RPC failed")
		}
		if len(reply.Result) == 0 || reply.Result[0] != '{' {
			return nil, errCodexQuotaShape
		}
		return reply.Result, nil
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func parseCodexQuota(result json.RawMessage, models []string, resp *plugin.ProbeResponse) bool {
	var limits struct {
		ByID map[string]json.RawMessage `json:"rateLimitsByLimitId"`
		Flat json.RawMessage            `json:"rateLimits"`
	}
	if json.Unmarshal(result, &limits) != nil {
		return false
	}

	// The flat snapshot can repeat one of the keyed snapshots.
	var flat struct {
		ID string `json:"limitId"`
	}
	if json.Unmarshal(limits.Flat, &flat) == nil && flat.ID != "" {
		if limits.ByID == nil {
			limits.ByID = make(map[string]json.RawMessage)
		}
		if _, ok := limits.ByID[flat.ID]; !ok {
			limits.ByID[flat.ID] = limits.Flat
		}
	}
	if raw, ok := limits.ByID["codex"]; ok {
		appendCodexWindows(resp, raw, "codex", models)
		delete(limits.ByID, "codex")
	}
	for _, id := range slices.Sorted(maps.Keys(limits.ByID)) {
		appendCodexWindows(resp, limits.ByID[id], id, models)
	}
	return len(resp.Windows) > 0
}

func appendCodexWindows(resp *plugin.ProbeResponse, snapshot json.RawMessage, id string, models []string) {
	var windows struct {
		ID        string          `json:"limitId"`
		Name      string          `json:"limitName"`
		Primary   json.RawMessage `json:"primary"`
		Secondary json.RawMessage `json:"secondary"`
	}
	if id == "" || json.Unmarshal(snapshot, &windows) != nil || (windows.ID != "" && windows.ID != id) {
		return
	}
	applies := id == "codex" || slices.ContainsFunc(models, func(model string) bool {
		return model != "" && (strings.EqualFold(model, id) || strings.EqualFold(model, windows.Name))
	})
	for _, raw := range []json.RawMessage{windows.Primary, windows.Secondary} {
		var window struct {
			Used    *float64        `json:"usedPercent"`
			Minutes int             `json:"windowDurationMins"`
			Reset   json.RawMessage `json:"resetsAt"`
		}
		if json.Unmarshal(raw, &window) != nil || window.Used == nil || *window.Used < 0 || *window.Used > 100 || window.Minutes <= 0 {
			continue
		}
		var reset *time.Time
		var seconds int64
		const lastRFC3339Second = 253402300799
		if json.Unmarshal(window.Reset, &seconds) == nil && seconds > 0 && seconds <= lastRFC3339Second {
			reset = new(time.Unix(seconds, 0).UTC())
		}
		name := fmt.Sprintf("%dm", window.Minutes)
		switch window.Minutes {
		case 300:
			name = "5h"
		case 10080:
			name = "weekly"
		}
		if id != "codex" {
			name += " " + cmp.Or(windows.Name, id)
		}
		resp.Windows = append(resp.Windows, domain.QuotaReading{
			Name: name, RemainingPercent: new(100 - *window.Used), ResetsAt: reset, Informational: !applies,
		})
	}
}

func (a *codexAdapter) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	args := buildCodexStartArgs(req)
	return a.run(ctx, req, args, emit)
}

func (a *codexAdapter) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	args, err := buildCodexResumeArgs(req)
	if err != nil {
		return err
	}
	return a.run(ctx, req, args, emit)
}

func (a *codexAdapter) run(ctx context.Context, req plugin.StartRequest, args []string, emit func(plugin.Event) error) error {
	bin := a.resolveBinary(req.Env)
	workDir := runtimecli.WorkDir(req)
	env, cleanupEnv, err := codexRunEnv(req)
	if err != nil {
		if emitErr := emit(plugin.Event{Error: plugin.ClassifyRuntimeError(1, err.Error(), a.currentTime())}); emitErr != nil {
			return emitErr
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
	}
	defer cleanupEnv()

	instructions, err := codexInstructionOverride(ctx, workDir, bin, env)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Leave Codex's own instructions in effect if the optional read fails.
	if err == nil {
		args = slices.Insert(args, 1, "-c", instructions)
	}

	if len(req.OutputSchema) > 0 {
		f, err := os.CreateTemp(req.Env["TMPDIR"], "teuet-codex-schema-*.json")
		if err == nil {
			defer os.Remove(f.Name())
			_, werr := f.Write(req.OutputSchema)
			err = errors.Join(werr, f.Close())
		}
		if err != nil {
			_ = emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorEnvironment, Message: fmt.Sprintf("write codex output schema: %v", err)}})
			return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
		}
		args = slices.Insert(args, 1, "--output-schema", f.Name())
	}

	tick, stopTick := runtimecli.Ticks()
	defer stopTick()
	progress := runtimecli.NewProgress(emit, tick)
	defer progress.Close()
	emit = progress.Emit

	var offset int64
	if req.SessionID != "" {
		offset = -1
		if info, err := os.Stat(runtimecli.CodexSessionFile(req.Env, req.SessionID)); err == nil {
			offset = info.Size()
		}
	}
	var (
		threadID    string
		totalTokens int64
		hasTokens   bool
		totalCost   float64
		hasCost     bool
		jsonErrors  []string
		streamCodes string
		completed   bool
		// lastOutput holds the most recent agent message seen; finalOutput
		// holds one explicitly marked phase "final_answer". Only one of the
		// two (final_answer, when present) becomes the run's Output -
		// earlier commentary messages are never concatenated in front of it.
		lastOutput  string
		finalOutput string
	)
	// Stdout reports cumulative session usage. The rollout identifies calls in this invocation.
	var totals runtimecli.CumulativeUsage
	var parts domain.TokenParts
	var steps plugin.Usage
	sendUsage := func() error {
		usage := steps
		if hasTokens {
			usage.TokenParts = parts
			usage.Turns = steps.Turns
			tokens := totalTokens
			usage.Tokens = &tokens
		}
		if hasCost {
			cost := totalCost
			basis := domain.BasisMeasured
			usage.Cost, usage.Basis = &cost, &basis
		}
		return totals.Emit(usage, emit)
	}

	onLine := func(line []byte) error {
		if text, opened, closed := codexProgress(line); text != "" {
			if err := progress.Row(text, opened, closed); err != nil {
				return err
			}
		}
		if threadID == "" {
			if tid := extractCodexThreadID(line); tid != "" {
				threadID = tid
				if err := emit(plugin.Event{SessionID: tid}); err != nil {
					return err
				}
			}
		}
		if tokens, reported := extractCodexUsage(line); tokens != nil {
			parts, totalTokens = reported, *tokens
			hasTokens = true
		}
		if cost, ok := extractCodexCost(line); ok {
			totalCost += cost
			hasCost = true
		}
		if msg, codes := extractCodexError(line); msg != "" {
			streamCodes += codes
			jsonErrors = append(jsonErrors, msg)
		}
		if extractCodexLineType(line) == "turn.completed" {
			// turn.completed means the turn succeeded; any transient stream
			// error rows seen earlier in this same turn are superseded.
			jsonErrors = nil
			streamCodes = ""
			completed = true
		}
		if out, final := extractCodexOutput(line); out != "" {
			out = plugin.CutMiddle(out, 1<<20)
			if final {
				finalOutput = out
			} else {
				lastOutput = out
			}
		}
		return sendUsage()
	}

	stderr, exitCode, runErr := plugin.StreamDetachedCommand(ctx, workDir, env, []byte(req.Prompt), onLine, bin, args...)
	if ctx.Err() != nil && threadID == "" && req.SessionID == "" {
		return ctx.Err()
	}
	if runErr != nil && exitCode == -1 && ctx.Err() == nil {
		// Binary could not be started (e.g., ENOENT).
		if err := emit(plugin.Event{
			Error: plugin.ClassifyRuntimeError(127, runErr.Error(), a.currentTime()),
		}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 127}})
	}

	steps = codexRunUsage(runtimecli.CodexSessionFile(req.Env, cmp.Or(threadID, req.SessionID)), offset)
	if hasTokens && (steps.Tokens == nil || *steps.Tokens != totalTokens) {
		steps = plugin.Usage{Context: steps.Context}
	}
	if err := sendUsage(); err != nil {
		return err
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	// Only the errors of the stream count: stderr can repeat what the model or a tool wrote.
	if i := slices.IndexFunc(jsonErrors, func(msg string) bool { return strings.Contains(msg, codexRefusal) }); i >= 0 {
		if err := emit(plugin.Event{Error: &plugin.RuntimeError{Class: plugin.ErrorRefused, Message: codexRefusal}}); err != nil {
			return err
		}
	} else if rtErr := runtimecli.ClassifyStream(exitCode, completed, streamCodes, strings.Join(jsonErrors, "\n"), stderr, "", a.currentTime()); rtErr != nil {
		if err := emit(plugin.Event{Error: runtimecli.WithLoginCommand(rtErr, codexLoginCommand)}); err != nil {
			return err
		}
	} else if exitCode == 0 {
		if out := strings.TrimSpace(runtimecli.FirstText(finalOutput, lastOutput)); out != "" {
			ev := runtimecli.OutputEvent(out)
			if len(req.OutputSchema) > 0 && strings.HasPrefix(out, "{") && json.Valid([]byte(out)) {
				ev.StructuredOutput = json.RawMessage(out)
			}
			if err := emit(ev); err != nil {
				return err
			}
		}
	}

	if runErr != nil && !isExitError(runErr) && exitCode == 0 {
		return runErr
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: exitCode}})
}

// codexRefusal is what codex reports when the platform stopped the run for safety reasons.
const codexRefusal = "This content was flagged for possible cybersecurity risk."

func isExitError(err error) bool {
	var target interface{ ExitCode() int }
	return errors.As(err, &target)
}

// codexProgress names a row that shows work: a turn or item that starts,
// updates or completes. Error, retry and reconnect rows, and rows that do not
// parse, report nothing. A command or tool call item is open until completed.
func codexProgress(line []byte) (text string, opened, closed []string) {
	var row struct {
		Type string `json:"type"`
		Item *struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Command string `json:"command"`
			Server  string `json:"server"`
			Tool    string `json:"tool"`
		} `json:"item"`
	}
	if json.Unmarshal(line, &row) != nil {
		return "", nil, nil
	}
	switch row.Type {
	case "turn.started", "turn.completed":
		return row.Type, nil, nil
	case "item.started", "item.updated", "item.completed":
	default:
		return "", nil, nil
	}
	it := row.Item
	if it == nil || it.Type == "" || it.Type == "error" {
		return "", nil, nil
	}
	detail := it.Command
	if it.Type == "mcp_tool_call" {
		detail = strings.Trim(it.Server+"."+it.Tool, ".")
	}
	if it.Type == "command_execution" || it.Type == "mcp_tool_call" {
		if row.Type == "item.started" {
			opened = []string{it.ID}
		} else if row.Type == "item.completed" {
			closed = []string{it.ID}
		}
	}
	return runtimecli.ProgressText(row.Type+" "+it.Type, detail), opened, closed
}

func extractCodexThreadID(line []byte) string {
	var raw struct {
		ThreadID  string `json:"thread_id"`
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return ""
	}
	if id := strings.TrimSpace(raw.ThreadID); id != "" {
		return id
	}
	return strings.TrimSpace(raw.SessionID)
}

func extractCodexUsage(line []byte) (*int64, domain.TokenParts) {
	var row struct {
		Type  string      `json:"type"`
		Usage *codexUsage `json:"usage"`
	}
	if json.Unmarshal(line, &row) != nil || row.Usage == nil || (row.Type != "turn.completed" && row.Type != "turn.failed") {
		return nil, domain.TokenParts{}
	}
	usage := row.Usage.reported()
	return usage.Tokens, usage.TokenParts
}

// codexUsage is the CLI's own count, whose input_tokens include cache reads and writes.
type codexUsage struct {
	runtimecli.Spend
	CacheRead  *int64 `json:"cached_input_tokens"`
	CacheWrite *int64 `json:"cache_write_input_tokens"`
}

func (u codexUsage) reported() plugin.Usage {
	usage := runtimecli.ReportedUsage(u.Spend)
	usage.Tokens = u.TotalTokens
	if usage.Tokens == nil {
		var input, output int64
		if u.Input != nil {
			input = *u.Input
		}
		if u.Output != nil {
			output = *u.Output
		}
		if input > 0 || output > 0 {
			usage.Tokens = new(input + output)
		}
	}
	usage.TokenParts = domain.CachedInputParts(u.Input, u.CacheWrite, u.CacheRead, u.Output)
	return usage
}

func extractCodexCost(line []byte) (float64, bool) {
	var raw struct {
		CostUSD *float64 `json:"cost_usd"`
		Cost    *float64 `json:"cost"`
		Usage   *struct {
			CostUSD *float64 `json:"cost_usd"`
			Cost    *float64 `json:"cost"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return 0, false
	}
	switch {
	case raw.CostUSD != nil:
		return *raw.CostUSD, true
	case raw.Cost != nil:
		return *raw.Cost, true
	case raw.Usage != nil && raw.Usage.CostUSD != nil:
		return *raw.Usage.CostUSD, true
	case raw.Usage != nil && raw.Usage.Cost != nil:
		return *raw.Usage.Cost, true
	default:
		return 0, false
	}
}

func extractCodexError(line []byte) (string, string) {
	var row struct {
		Type    string          `json:"type"`
		Message string          `json:"message"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &row) != nil || (row.Type != "error" && row.Type != "turn.failed") {
		return "", ""
	}
	return runtimecli.FirstText(runtimecli.ErrorText(row.Error), row.Message, "codex reported an error"),
		runtimecli.ErrorCodes(line, row.Error)
}

// extractCodexOutput returns the agent-visible text of one stream line, if
// any, and whether it is the turn's authoritative final answer. codex marks
// the one true final message with item.phase == "final_answer"; any other
// agent_message/message rows seen along the way are commentary and must not
// be concatenated with it (commentary can itself hold JSON that downstream
// meta-run decoding would have to tell apart from the answer).
func extractCodexOutput(line []byte) (text string, final bool) {
	var raw struct {
		Type   string `json:"type"`
		Text   string `json:"text"`
		Result string `json:"result"`
		Item   *struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Phase   string `json:"phase"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"item"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return "", false
	}
	switch raw.Type {
	case "item.completed":
		if raw.Item == nil || (raw.Item.Type != "agent_message" && raw.Item.Type != "message") {
			return "", false
		}
		final = raw.Item.Phase == "final_answer"
		if t := strings.TrimSpace(raw.Item.Text); t != "" {
			return t, final
		}
		var parts []string
		for _, c := range raw.Item.Content {
			if c.Type == "" || c.Type == "text" || c.Type == "output_text" {
				if t := strings.TrimSpace(c.Text); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n"), final
	case "message", "response.output_text.done":
		return strings.TrimSpace(raw.Text), false
	case "result":
		return runtimecli.FirstText(raw.Result, raw.Text), true
	default:
		return "", false
	}
}

func extractCodexLineType(line []byte) string {
	var raw struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return ""
	}
	return raw.Type
}

func main() {
	hs := plugin.Handshake{
		DefaultModels: []plugin.DefaultModel{
			{Model: "gpt-6.2-sol", Effort: "low", Tier: domain.TierLow, Cost: new(45.0)},
			{Model: "gpt-6.2-sol", Effort: "medium", Tier: domain.TierMid, Cost: new(45.0)},
			{Model: "gpt-6.3-astra", Effort: "high", Tier: domain.TierStrong, Cost: new(180.0)},
		},
		Kind:                plugin.KindRuntime,
		ContractVersion:     plugin.ContractVersion,
		Capabilities:        []string{"codex", "session_capture", "sandbox_extra_writable", plugin.CapabilityStructuredOutput},
		UsageScope:          domain.UsageScopeSession,
		CacheWriteReadRatio: new(10.0),
	}
	hs.InstructionSurfaceDigest, hs.InstructionSurfaceFiles = runtimecli.InstructionSurfaceDigest(codexInstructionSurfaceRoots(runtimecli.CodexHome(nil)))
	if err := plugin.ServeRuntime(context.Background(), os.Stdin, os.Stdout, hs, newAdapter()); err != nil {
		fmt.Fprintf(os.Stderr, "codex runtime adapter: %v\n", err)
		os.Exit(1)
	}
}
