// Command claude is the out-of-process Claude Code runtime adapter plugin (SPEC §12.1–§12.2).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	"github.com/teuet/teuet/plugins/runtime/internal"
)

var requiredClaudeFlags = []string{
	"-p",
	"--session-id",
	"--resume",
	"--model",
	"--effort",
	"--permission-mode",
	"--output-format",
	"--verbose",
}

type claudeAdapter struct {
	binary string
	now    func() time.Time
	newID  func() string
}

func newAdapter() plugin.RuntimeHandler {
	return &claudeAdapter{
		binary: os.Getenv("TEUET_CLAUDE_BIN"),
		now:    time.Now, // node-local: a bare "try again at 7:14 PM" is this wall clock
		newID:  runtimecli.NewUUIDv4,
	}
}

func (a *claudeAdapter) resolveBinary(env map[string]string) string {
	return (runtimecli.CLI{Name: "claude", Binary: a.binary}).ResolveBinary(env)
}

func (a *claudeAdapter) currentTime() time.Time {
	// Local, not UTC: a vendor's bare "try again at 9:05 AM" is this node's wall clock,
	// and plugin.ParseRetryAt reads it in this time's Location (it returns UTC).
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

func (a *claudeAdapter) nextSessionID() string {
	if a.newID != nil {
		return a.newID()
	}
	return runtimecli.NewUUIDv4()
}

func claudeEffort(req plugin.StartRequest) string {
	return runtimecli.Effort(req.Effort, req.Tier, "max")
}

func buildClaudeStartArgs(req plugin.StartRequest, sessionID string) []string {
	args := []string{"-p", "--session-id", sessionID}
	if m := strings.TrimSpace(req.Model); m != "" {
		args = append(args, "--model", m)
	}
	return appendClaudeArgs(args, req)
}

func buildClaudeResumeArgs(req plugin.StartRequest) ([]string, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		return nil, plugin.ErrMissingSessionID
	}
	// Resume repeats --effort and --permission-mode and omits --model (SPEC §12.2: the
	// adapter owns its own CLI argv mapping).
	return appendClaudeArgs([]string{"-p", "--resume", sessionID}, req), nil
}

func appendClaudeArgs(args []string, req plugin.StartRequest) []string {
	args = append(args, "--effort", claudeEffort(req), "--permission-mode", "bypassPermissions")
	if runtimecli.IsolateUserConfig(req.Env) {
		// isolate_user_config (SPEC §9.3, §12.2; dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN):
		// load only project settings, excluding the node owner's global CLAUDE.md, memory,
		// skills, hooks, and MCP servers from this run.
		args = append(args, "--setting-sources", "project")
	}
	args = runtimecli.AddDirs(args, req.Sandbox.ExtraWritable)
	if len(req.OutputSchema) > 0 {
		args = append(args, "--json-schema", string(req.OutputSchema))
	}
	return append(args, "--output-format", "stream-json", "--verbose")
}

// claudeInstructionSurfaceRoots names the fixed, well-known locations of claude's own
// user-level configuration (SPEC §12.2, dossier id-CL3YPEOZX3ADR7KV5NA67HHPIN): global
// instructions and memory, settings, skills, and hooks. It excludes credentials.
func claudeInstructionSurfaceRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".claude", "CLAUDE.md"),
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(home, ".claude", "skills"),
		filepath.Join(home, ".claude", "hooks"),
		filepath.Join(home, ".claude.json"),
	}
}

func (a *claudeAdapter) Probe(ctx context.Context, req plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	if err := ctx.Err(); err != nil {
		return plugin.ProbeResponse{}, err
	}
	bin := a.resolveBinary(req.Env)
	env := plugin.MergeEnv(nil, req.Env)

	helpRes, helpErr := plugin.RunDetachedCommand(ctx, "", env, nil, 512<<10, bin, "--help")
	if ctx.Err() != nil {
		return plugin.ProbeResponse{}, ctx.Err()
	}
	helpText := helpRes.Stdout + "\n" + helpRes.Stderr
	if helpErr != nil {
		return plugin.ProbeResponse{
			OK: false,
			Error: &plugin.RuntimeError{
				Class:   plugin.ErrorEnvironment,
				Message: fmt.Sprintf("claude --help failed: %v", helpErr),
			},
		}, nil
	}
	for _, flag := range requiredClaudeFlags {
		if !strings.Contains(helpText, flag) {
			return plugin.ProbeResponse{
				OK: false,
				Error: &plugin.RuntimeError{
					Class:   plugin.ErrorEnvironment,
					Message: fmt.Sprintf("claude --help missing required flag %s", flag),
				},
			}, nil
		}
	}

	if rtErr := checkClaudeAuthStatus(ctx, bin, env); rtErr != nil {
		if ctx.Err() != nil {
			return plugin.ProbeResponse{}, ctx.Err()
		}
		return plugin.ProbeResponse{OK: false, Error: rtErr}, nil
	}
	if ctx.Err() != nil {
		return plugin.ProbeResponse{}, ctx.Err()
	}

	resp := plugin.ProbeResponse{OK: true}
	a.applyClaudeUsage(ctx, req.Env, &resp)
	return resp, nil
}

// claudeAuthStatus is the shape of `claude auth status --json`'s read-only output: whether
// the CLI has a stored, valid login (verified directly against the installed CLI, dossier
// id-23EOEEXZ43R4372C6G3IG6HVAZ). It starts no model turn.
type claudeAuthStatus struct {
	LoggedIn bool `json:"loggedIn"`
}

// checkClaudeAuthStatus runs the claude CLI's own read-only "auth status" subcommand and
// reports an auth-class RuntimeError when it is not logged in. "claude auth status --json"
// exits 0 or 1 either way and always prints loggedIn, so a run error, a non-JSON response, or
// loggedIn:false are all treated as the same logged-out signal; this is the only credential
// read the probe performs, and it starts no model turn.
func checkClaudeAuthStatus(ctx context.Context, bin string, env []string) *plugin.RuntimeError {
	res, err := plugin.RunDetachedCommand(ctx, "", env, nil, 64<<10, bin, "auth", "status", "--json")
	if ctx.Err() != nil {
		return nil
	}
	var status claudeAuthStatus
	if err == nil && json.Unmarshal([]byte(res.Stdout), &status) == nil && status.LoggedIn {
		return nil
	}
	msg := strings.TrimSpace(runtimecli.FirstText(res.Stdout, res.Stderr))
	if msg == "" {
		msg = "claude auth status reported not logged in"
	}
	return &plugin.RuntimeError{Class: plugin.ErrorAuth, Message: msg}
}

// claudeOAuthUsageURL is the OAuth usage endpoint the claude CLI's own /usage view reads
// (dossier id-23EOEEXZ43R4372C6G3IG6HVAZ). "claude usage …" is not a subcommand but a
// prompt, so running it starts a full paid agent turn; this reads the same read-only
// vendor endpoint the CLI itself uses instead, with the node's existing OAuth access
// token. An env override lets tests point it at a fake server.
const claudeOAuthUsageURL = "https://api.anthropic.com/api/oauth/usage"

// claudeOAuthBeta is the anthropic-beta header value the CLI's own OAuth usage calls send.
const claudeOAuthBeta = "oauth-2025-04-20"

// claudeOAuthCredentials is the shape of the claude CLI's own credentials file
// (~/.claude/.credentials.json): the OAuth access token this probe reuses read-only. The
// token never leaves the node and the kernel never stores it (SPEC §1.3 K5).
type claudeOAuthCredentials struct {
	ClaudeAiOauth struct {
		AccessToken string `json:"accessToken"`
	} `json:"claudeAiOauth"`
}

// claudeOAuthUsageWindow is one window (five_hour or seven_day) of the OAuth usage endpoint's
// response.
type claudeOAuthUsageWindow struct {
	Utilization *float64   `json:"utilization"`
	ResetsAt    *time.Time `json:"resets_at"`
}

type claudeOAuthUsageResponse struct {
	FiveHour *claudeOAuthUsageWindow `json:"five_hour"`
	SevenDay *claudeOAuthUsageWindow `json:"seven_day"`
}

// claudeHomeDir resolves the HOME the claude CLI would use for this request's env: the
// request's own HOME, else the adapter process's, else the OS default (mirrors
// runtimecli.CodexHome's precedence for CODEX_HOME).
func claudeHomeDir(env map[string]string) string {
	if v := strings.TrimSpace(env["HOME"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("HOME")); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// claudeOAuthAccessToken reads the OAuth access token from the claude CLI's own credentials
// file, read-only. Returns "" when the file is absent, unreadable, or carries no token.
func claudeOAuthAccessToken(env map[string]string) string {
	home := claudeHomeDir(env)
	if home == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", ".credentials.json"))
	if err != nil {
		return ""
	}
	var creds claudeOAuthCredentials
	if json.Unmarshal(data, &creds) != nil {
		return ""
	}
	return strings.TrimSpace(creds.ClaudeAiOauth.AccessToken)
}

// applyClaudeUsage reads the claude pool's quota reading from the OAuth usage endpoint the
// CLI's own /usage view reads, using the node's existing OAuth access token: no agent turn,
// no secret leaves the node. When the token is unavailable, the request fails, or the
// response carries no recognized window, it reports why in resp.QuotaUnavailable rather than
// guess (K7).
func (a *claudeAdapter) applyClaudeUsage(ctx context.Context, env map[string]string, resp *plugin.ProbeResponse) {
	token := claudeOAuthAccessToken(env)
	if token == "" {
		resp.QuotaUnavailable = plugin.QuotaSourceUnavailable
		return
	}
	url := runtimecli.FirstText(env["TEUET_CLAUDE_OAUTH_USAGE_URL"], claudeOAuthUsageURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		resp.QuotaUnavailable = plugin.QuotaSourceUnavailable
		return
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("anthropic-beta", claudeOAuthBeta)
	httpReq.Header.Set("User-Agent", "claude-cli/teuet-probe")

	httpResp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		resp.QuotaUnavailable = plugin.QuotaSourceUnavailable
		return
	}
	defer httpResp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(httpResp.Body, 1<<20))
	if err != nil || httpResp.StatusCode != http.StatusOK {
		resp.QuotaUnavailable = plugin.QuotaSourceUnavailable
		return
	}
	var usage claudeOAuthUsageResponse
	if json.Unmarshal(body, &usage) != nil {
		resp.QuotaUnavailable = plugin.QuotaUnexpectedShape
		return
	}
	applyClaudeOAuthUsage(resp, usage)
}

// applyClaudeOAuthUsage sets resp's reading from usage's governing (lower-remaining) window
// among five_hour and seven_day, scaled to basis points on RemainingUnits/CapacityUnits so
// existing unit-based routing already uses it.
func applyClaudeOAuthUsage(resp *plugin.ProbeResponse, usage claudeOAuthUsageResponse) {
	windows := []struct {
		label string
		w     *claudeOAuthUsageWindow
	}{
		{"5h", usage.FiveHour},
		{"7d", usage.SevenDay},
	}
	var found, usable bool
	var bestRemaining float64
	var bestLabel string
	var bestResetsAt *time.Time
	for _, win := range windows {
		if win.w == nil || win.w.Utilization == nil {
			continue
		}
		found = true
		remaining := 100 - *win.w.Utilization
		if usable && remaining >= bestRemaining {
			continue
		}
		usable = true
		bestRemaining, bestLabel, bestResetsAt = remaining, win.label, win.w.ResetsAt
	}
	switch {
	case !found:
		resp.QuotaUnavailable = plugin.QuotaUnexpectedShape
	case !usable:
		resp.QuotaUnavailable = plugin.QuotaUnexpectedShape
	default:
		remaining := bestRemaining
		resp.RemainingPercent = &remaining
		resp.Window = bestLabel
		resp.ResetsAt = bestResetsAt
		units := int(math.Round(remaining * 100))
		capacity := 10000
		resp.RemainingUnits = &units
		resp.CapacityUnits = &capacity
	}
}

func (a *claudeAdapter) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = a.nextSessionID()
	}
	args := buildClaudeStartArgs(req, sessionID)
	return a.run(ctx, req, sessionID, args, emit)
}

func (a *claudeAdapter) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	args, err := buildClaudeResumeArgs(req)
	if err != nil {
		return err
	}
	return a.run(ctx, req, strings.TrimSpace(req.SessionID), args, emit)
}

func (a *claudeAdapter) run(ctx context.Context, req plugin.StartRequest, sessionID string, args []string, emit func(plugin.Event) error) error {
	bin := a.resolveBinary(req.Env)
	workDir := runtimecli.WorkDir(req)
	env := plugin.MergeEnv(nil, req.Env)
	if runtimecli.IsolateUserConfig(req.Env) {
		// No setting source covers the connectors of the owner's account. They would join after the
		// start, and every later step would pay for their tools.
		env = runtimecli.SetEnv(env, "ENABLE_CLAUDEAI_MCP_SERVERS", "false")
	}

	// Assign mode emits the assigned session ID up front.
	if err := emit(plugin.Event{SessionID: sessionID}); err != nil {
		return err
	}

	var (
		assistantTokens int64
		resultTokens    int64
		hasResultTokens bool
		resultCost      float64
		hasCost         bool
		jsonErrors      []string
		resultError     bool
		completed       bool
		streamCodes     string
		assistantText   strings.Builder
		resultText      string
		structuredOut   json.RawMessage
		refusal         *plugin.RuntimeError // set while the last message of the run is a refusal
	)
	// Claude's stream carries the running total. Prefer the result-row count over
	// the summed assistant usage, and skip a second copy of the same total.
	var totals runtimecli.CumulativeUsage
	var assistantParts, resultParts domain.TokenParts
	var assistantUsage []plugin.Usage
	assistantMessages := map[string]int{}
	var turns *int64
	var beforeFirstWrite, sessionContext *int64
	var sawFileWrite bool
	var steps domain.StepUsage
	sendUsage := func() error {
		usage := plugin.Usage{BeforeFirstWrite: beforeFirstWrite, Context: sessionContext, StepUsage: steps}
		if hasResultTokens {
			tokens := resultTokens
			usage.Tokens, usage.TokenParts = &tokens, resultParts
		} else if len(assistantUsage) > 0 {
			tokens := assistantTokens
			usage.Tokens, usage.TokenParts = &tokens, assistantParts
		}
		usage.Turns = turns
		if steps.MedianStepTokens != nil {
			usage.Turns = new(int64(len(assistantUsage)))
		}
		if hasCost {
			cost := resultCost
			basis := domain.BasisMeasured
			usage.Cost, usage.Basis = &cost, &basis
		}
		return totals.Emit(usage, emit)
	}

	tick, stopTick := runtimecli.Ticks()
	defer stopTick()
	progress := runtimecli.NewProgress(emit, tick)
	defer progress.Close()
	emit = progress.Emit

	onLine := func(line []byte) error {
		var row claudeStreamRow
		if err := json.Unmarshal(line, &row); err != nil && row.Type != "error" {
			return nil
		}
		if text, opened, closed := claudeProgress(row); text != "" {
			if err := progress.Row(text, opened, closed); err != nil {
				return err
			}
		}
		switch row.Type {
		case "assistant":
			if row.Message != nil {
				if row.ParentToolUseID == "" { // the run's own message, not a subagent's
					refusal = claudeRefusal(row)
				}
				if row.Message.Usage != nil {
					u := runtimecli.ReportedUsage(*row.Message.Usage)
					if row.ParentToolUseID == "" {
						sessionContext = u.Tokens
					}
					start := len(assistantUsage)
					id := row.Message.ID
					if index, seen := assistantMessages[id]; seen {
						// A later block can revise the usage for the same message.
						assistantUsage[index] = u
						start, assistantTokens = 0, 0
					} else {
						if id != "" {
							assistantMessages[id] = start
						}
						assistantUsage = append(assistantUsage, u)
					}
					for index, usage := range assistantUsage[start:] {
						if start+index == 0 {
							assistantParts = usage.TokenParts
						} else {
							assistantParts = assistantParts.Add(usage.TokenParts)
						}
						if usage.Tokens != nil {
							assistantTokens += *usage.Tokens
						}
					}
				}
				for _, block := range row.Message.Content {
					if !sawFileWrite && block.Type == "tool_use" && runtimecli.IsFileWriteTool(block.Name) {
						sawFileWrite = true
						if len(assistantUsage) > 0 {
							beforeFirstWrite = new(assistantTokens)
						}
					}
					if block.Type == "" || block.Type == "text" {
						runtimecli.AppendMiddle(&assistantText, block.Text, 1<<20)
					}
				}
			}
		case "result":
			turns = row.Turns
			if row.Usage != nil {
				u := runtimecli.ReportedUsage(*row.Usage)
				resultParts = u.TokenParts
				if u.Tokens != nil {
					resultTokens = *u.Tokens
				}
				hasResultTokens = true
			}
			if row.TotalCostUSD != nil {
				resultCost = *row.TotalCostUSD
				hasCost = true
			} else if row.CostUSD != nil {
				resultCost = *row.CostUSD
				hasCost = true
			}
			if !row.IsError && !strings.HasPrefix(row.Subtype, "error") {
				completed = true
				resultText = strings.TrimSpace(row.Result)
				if raw := strings.TrimSpace(string(row.StructuredOutput)); raw != "" && raw != "null" {
					structuredOut = json.RawMessage(raw)
				}
				break
			}
			fallthrough
		case "error":
			var detail struct {
				Message json.RawMessage `json:"message"`
			}
			_ = json.Unmarshal(line, &detail)
			resultError = true
			streamCodes += runtimecli.ErrorCodes(line, row.Error, detail.Message)
			jsonErrors = append(jsonErrors, runtimecli.FirstText(runtimecli.ErrorText(row.Error), row.Result, runtimecli.ErrorText(detail.Message)))
		}
		return sendUsage()
	}

	stderr, exitCode, runErr := plugin.StreamDetachedCommand(ctx, workDir, env, []byte(req.Prompt), onLine, bin, args...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if runErr != nil && exitCode == -1 {
		if err := emit(plugin.Event{
			Error: plugin.ClassifyRuntimeError(127, runErr.Error(), a.currentTime()),
		}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 127}})
	}

	// Result totals can cover calls that the assistant stream didn't expose.
	if !hasResultTokens || resultTokens == assistantTokens {
		sizes := make([]int64, 0, len(assistantUsage))
		for _, usage := range assistantUsage {
			if usage.Tokens == nil {
				sizes = nil
				break
			}
			sizes = append(sizes, *usage.Tokens)
		}
		steps = runtimecli.StepSummary(sizes)
	}
	if err := sendUsage(); err != nil {
		return err
	}

	failure := strings.TrimSpace(strings.Join(jsonErrors, "\n"))
	if resultError && failure == "" {
		failure = "claude stream reported error result"
	}

	rtErr := refusal
	if rtErr == nil {
		rtErr = runtimecli.ClassifyStream(exitCode, completed, streamCodes, failure, stderr, "", a.currentTime())
	}
	if rtErr != nil {
		if err := emit(plugin.Event{Error: rtErr}); err != nil {
			return err
		}
	}
	// Keep assistant output available when the result row is missing.
	if exitCode == 0 && (rtErr == nil || (!resultError && rtErr.Class == plugin.ErrorFailure)) {
		out := runtimecli.FirstText(resultText, assistantText.String())
		if out != "" || len(structuredOut) > 0 {
			ev := runtimecli.OutputEvent(out)
			ev.StructuredOutput = structuredOut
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

type claudeStreamRow struct {
	Turns            *int64            `json:"num_turns"`
	Type             string            `json:"type"`
	Subtype          string            `json:"subtype"`
	SessionID        string            `json:"session_id"`
	IsError          bool              `json:"is_error"`
	Result           string            `json:"result"`
	StructuredOutput json.RawMessage   `json:"structured_output"`
	TotalCostUSD     *float64          `json:"total_cost_usd"`
	CostUSD          *float64          `json:"cost_usd"`
	Usage            *runtimecli.Spend `json:"usage"`
	Error            json.RawMessage   `json:"error"`
	// ParentToolUseID names the call that started the subagent a row belongs to.
	ParentToolUseID string `json:"parent_tool_use_id"`
	Message         *struct {
		ID          string `json:"id"`
		StopReason  string `json:"stop_reason"`
		StopDetails *struct {
			Type        string `json:"type"`
			Category    string `json:"category"`
			Explanation string `json:"explanation"`
		} `json:"stop_details"`
		Usage   *runtimecli.Spend `json:"usage"`
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			ToolUseID string          `json:"tool_use_id"`
			Input     json.RawMessage `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

// claudeRefusal returns the platform refusal an assistant row reports, or nil. The CLI writes
// such a row only when it gives up: a response it continues after has no stop_reason here.
func claudeRefusal(row claudeStreamRow) *plugin.RuntimeError {
	details := row.Message.StopDetails
	if row.Message.StopReason != "refusal" || details == nil || details.Type != "refusal" {
		return nil
	}
	msg := fmt.Sprintf("the platform refused the content (%s): %s", details.Category, details.Explanation)
	return &plugin.RuntimeError{Class: plugin.ErrorRefused, Message: msg[:min(len(msg), 1024)]}
}

// claudeProgress names an assistant row (message or tool call) or a user row
// that carries tool results. Other rows, including errors, report nothing. A
// tool call is open until its result arrives.
func claudeProgress(row claudeStreamRow) (text string, opened, closed []string) {
	if row.Message == nil || (row.Type != "assistant" && row.Type != "user") {
		return "", nil, nil
	}
	kind, detail := "", ""
	for _, block := range row.Message.Content {
		switch {
		case row.Type == "assistant" && block.Type == "tool_use":
			opened = append(opened, block.ID)
			if kind != "tool_use" {
				kind, detail = "tool_use", strings.TrimSpace(block.Name+" "+runtimecli.ToolCommand(block.Input))
			}
		case row.Type == "user" && block.Type == "tool_result":
			closed = append(closed, block.ToolUseID)
			kind = "tool_result"
		case row.Type == "assistant" && kind == "":
			kind = "assistant"
		}
	}
	if kind == "" {
		return "", nil, nil
	}
	return runtimecli.ProgressText(kind, detail), opened, closed
}

func isExitError(err error) bool {
	var target interface{ ExitCode() int }
	return errors.As(err, &target)
}

func main() {
	hs := plugin.Handshake{
		DefaultModels: []plugin.DefaultModel{
			{Model: "haiku", Effort: "low", Tier: domain.TierLow, Cost: new(2.7)},
			{Model: "sonnet", Effort: "medium", Tier: domain.TierMid, Cost: new(45.0)},
			{Model: "opus", Effort: "medium", Tier: domain.TierStrong, Cost: new(90.0)},
		},
		Kind:                  plugin.KindRuntime,
		ContractVersion:       plugin.ContractVersion,
		Capabilities:          []string{"claude", "session_assign", "stream_usage", plugin.CapabilityStructuredOutput},
		UsageScope:            domain.UsageScopeRun,
		CacheWriteReadRatio:   new(12.5),
		CacheWriteReadRatio1h: new(20.0),
	}
	hs.InstructionSurfaceDigest, hs.InstructionSurfaceFiles = runtimecli.InstructionSurfaceDigest(claudeInstructionSurfaceRoots())
	if err := plugin.ServeRuntime(context.Background(), os.Stdin, os.Stdout, hs, newAdapter()); err != nil {
		fmt.Fprintf(os.Stderr, "claude runtime adapter: %v\n", err)
		os.Exit(1)
	}
}
