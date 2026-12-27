// Command agy adapts the Agy CLI stream-json protocol to the runtime contract.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

var (
	requiredAgyFlags = []string{
		"--output-format", "--model", "--mode", "--dangerously-skip-permissions",
		"--add-dir", "-p", "--conversation",
	}
	conversationID = regexp.MustCompile(`"conversation_id"\s*:\s*"([0-9a-f-]{36})"`)
	shellSafePath  = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)
)

type agyAdapter struct {
	cli runtimecli.CLI
}

var agyEffortSuffixes = []string{"-low", "-medium", "-mid", "-high", "-xhigh", "-max"}

// agyModel selects the model variant for an explicit dispatch effort (agy encodes effort in the model name).
func agyModel(model, effort string) string {
	model = strings.TrimSpace(model)
	effort = strings.ToLower(strings.TrimSpace(effort))
	if model == "" || effort == "" {
		return model
	}
	lower := strings.ToLower(model)
	for _, suf := range agyEffortSuffixes {
		if strings.HasSuffix(lower, suf) {
			model = model[:len(model)-len(suf)]
			break
		}
	}
	return model + "-" + effort
}

func buildAgyArgs(req plugin.StartRequest, sessionID string) []string {
	dir := runtimecli.FirstText(runtimecli.WorkDir(req), ".")
	args := []string{"--output-format", "stream-json"}
	model := strings.TrimSpace(req.Model)
	if !req.NamedModel {
		model = agyModel(model, req.Effort)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--mode", "auto", "--dangerously-skip-permissions", "--add-dir", dir)
	args = runtimecli.AddDirs(args, req.Sandbox.ExtraWritable)
	if sessionID != "" {
		args = append(args, "--conversation", sessionID)
	}
	if len(req.OutputSchema) > 0 {
		args = append(args, "--json-schema", string(req.OutputSchema))
	}
	return args
}

// Probe checks the installed agy CLI's flags, then reads its own read-only "usage" command.
// agy has no confirmed read-only status command (unlike claude's "auth status" or codex's
// "login status"), so a failed usage read is reported as quota-unavailable, not auth
// failure, and a healthy probe here does not itself prove the stored credential is valid,
// only that the binary is installed, up to date, and its usage report is reachable (SPEC
// §8.1, §12.2).
func (a *agyAdapter) Probe(ctx context.Context, req plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	resp, err := a.cli.Probe(ctx, req, requiredAgyFlags)
	if err != nil || !resp.OK {
		return resp, err
	}
	a.applyAgyUsage(ctx, req.Env, req.Model, &resp)
	return resp, nil
}

// agyUsageFamily is agy's own read-only "usage" command's model-family row label — its
// equivalent of the other adapters' usage sources (SPEC §8.1, §9.1, §12.2); no new
// network call and no secret crosses this boundary, since the adapter only reads its own
// CLI's read-only report. A pool's reading comes from the family its model routes to.
type agyUsageFamily string

const (
	agyUsageFamilyGemini      agyUsageFamily = "Gemini Models"
	agyUsageFamilyClaudeOrGPT agyUsageFamily = "Claude and GPT models"
)

// agyUsageReading is one governing-window reading parsed from one model family's rows of
// agy's own "usage" report.
type agyUsageReading struct {
	remaining float64
	window    string
	resetsAt  *time.Time
}

// agyUsageFamilyForModel maps a pool's model to the family row agy's own "usage" report
// carries its reading under: Gemini models read the "Gemini Models" rows, claude-*/gpt-*
// models read the "Claude and GPT models" rows. Returns "" for a model naming neither.
func agyUsageFamilyForModel(model string) agyUsageFamily {
	m := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(m, "gemini"):
		return agyUsageFamilyGemini
	case strings.HasPrefix(m, "claude"), strings.HasPrefix(m, "gpt"):
		return agyUsageFamilyClaudeOrGPT
	default:
		return ""
	}
}

// agyUsageWindowLabel renders agy's own window column ("Weekly Limit Remaining", "Five Hour
// Limit Remaining") as Fleet names it.
func agyUsageWindowLabel(column string) string {
	switch c := strings.ToLower(column); {
	case strings.Contains(c, "weekly"):
		return "weekly"
	case strings.Contains(c, "five hour"):
		return "5h"
	default:
		return strings.TrimSpace(column)
	}
}

// parseAgyUsageText parses agy's own "usage" command's real output: one row per
// family/window, tab-separated as family, window label, remaining percent (or "disabled",
// meaning no limit for that window, which this skips rather than treat as 0 remaining), and
// an optional resets_at. It returns family's governing (lowest-remaining) window among its
// rows, or ok=false when family has no row with a parseable remaining percent.
func parseAgyUsageText(text string, family agyUsageFamily) (agyUsageReading, bool) {
	var best agyUsageReading
	found := false
	for line := range strings.SplitSeq(text, "\n") {
		cols := strings.Split(line, "\t")
		if len(cols) < 3 || agyUsageFamily(strings.TrimSpace(cols[0])) != family {
			continue
		}
		value := strings.TrimSpace(cols[2])
		if strings.EqualFold(value, "disabled") {
			continue
		}
		remaining, err := strconv.ParseFloat(strings.TrimSuffix(value, "%"), 64)
		if err != nil {
			continue
		}
		var resetsAt *time.Time
		if len(cols) > 3 {
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(cols[3])); err == nil {
				resetsAt = &t
			}
		}
		if !found || remaining < best.remaining {
			found = true
			best = agyUsageReading{remaining: remaining, window: agyUsageWindowLabel(cols[1]), resetsAt: resetsAt}
		}
	}
	return best, found
}

// applyAgyUsage reads agy's own usage report, parses model's governing family's rows, and
// sets that reading on resp, scaled to basis points on RemainingUnits/CapacityUnits so
// existing unit-based routing already uses it. A failure to run the command, a model naming
// neither family, or no parseable row for that family reports why in resp.QuotaUnavailable
// rather than guess (K7); this never fails the probe itself, which by this point has only
// confirmed the binary is installed and up to date, not that the stored credential is valid
// (agy has no confirmed read-only status command to check that separately).
func (a *agyAdapter) applyAgyUsage(ctx context.Context, env map[string]string, model string, resp *plugin.ProbeResponse) {
	bin := a.cli.ResolveBinary(env)
	res, err := plugin.RunDetachedCommand(ctx, "", plugin.MergeEnv(nil, env), nil, 64<<10, bin, "usage")
	if ctx.Err() != nil || err != nil || res.ExitCode != 0 {
		resp.QuotaUnavailable = plugin.QuotaSourceUnavailable
		return
	}
	family := agyUsageFamilyForModel(model)
	if family == "" {
		resp.QuotaUnavailable = plugin.QuotaUnexpectedShape
		return
	}
	reading, ok := parseAgyUsageText(res.Stdout, family)
	if !ok {
		resp.QuotaUnavailable = plugin.QuotaUnexpectedShape
		return
	}

	remaining := reading.remaining
	resp.RemainingPercent = &remaining
	resp.Window = reading.window
	resp.ResetsAt = reading.resetsAt
	resp.QuotaFamily = domain.ModelFamily(model)
	units := int(math.Round(remaining * 100))
	capacity := 10000
	resp.RemainingUnits = &units
	resp.CapacityUnits = &capacity
}

func (a *agyAdapter) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	return a.run(ctx, req, buildAgyArgs(req, ""), emit)
}

func (a *agyAdapter) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	id := strings.TrimSpace(req.SessionID)
	if id == "" {
		return plugin.ErrMissingSessionID
	}
	return a.run(ctx, req, buildAgyArgs(req, id), emit)
}

// run streams one agy turn. It mirrors runtimecli.CLI.Run (used by the grok
// adapter) for session capture, usage, output, and exit handling, but adds
// one thing that generic helper cannot: before parseAgyLine's own handling
// of a line, it checks agyProgress, and if the line is an init or
// step_update row it emits that as a Progress event immediately, not as
// Output, so a long agy run stays visible in the live stream and keeps
// updating last-event time for silent-run detection without duplicating or
// fragmenting the final Output. Any agent_response text fragments are also
// collected verbatim (without inserted line breaks) as a fallback in case
// the turn ends without a final answer in the terminal result row.
func (a *agyAdapter) run(ctx context.Context, req plugin.StartRequest, args []string, emit func(plugin.Event) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bin := a.cli.ResolveBinary(req.Env)
	env := plugin.MergeEnv(nil, req.Env)
	if runtimecli.IsolateUserConfig(req.Env) {
		dir, cleanup, err := runtimecli.IsolatedAgyDir(req.Env["TMPDIR"], cmp.Or(req.Env["HOME"], os.Getenv("HOME")))
		if err != nil {
			return agyEmitExit(emit, 1, agyEnvironmentError(err.Error()))
		}
		defer cleanup()
		// --gemini_dir is not in agy's help; HOME stays, so commands keep the owner's tools. A
		// shared server would outlive the directory.
		args = append([]string{"--gemini_dir", dir, "--no-server"}, args...)
	}

	// agy 1.6.4 truncates long stdin messages before they reach the session.
	promptDir, err := filepath.Abs(cmp.Or(req.Env["TMPDIR"], os.TempDir()))
	if err != nil {
		return agyEmitExit(emit, 1, agyEnvironmentError(err.Error()))
	}
	f, err := os.CreateTemp(promptDir, "teuet-agy-prompt-*.txt")
	if err != nil {
		return agyEmitExit(emit, 1, agyEnvironmentError(err.Error()))
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(req.Prompt)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return agyEmitExit(emit, 1, agyEnvironmentError(err.Error()))
	}
	dir := runtimecli.FirstText(runtimecli.WorkDir(req), ".")
	if !shellSafePath.MatchString(dir) {
		dir = "'" + strings.ReplaceAll(dir, "'", "'\"'\"'") + "'"
	}
	prompt := "Your shell may start outside your working directory: run `cd " + dir + "` before any command.\n\n" +
		"Read and follow the full prompt in " + strconv.Quote(filepath.ToSlash(f.Name())) + ". Read it in sections if needed."
	args = append(args, "-p", prompt)

	var terminal, sessionEmitted bool
	var failures, codes, streamOut, fragments strings.Builder
	var finalOut, cliText string
	var structured json.RawMessage
	var usage plugin.Usage
	var totals runtimecli.CumulativeUsage
	var stepTokens int64
	var sawStepTokens, sawFileWrite bool
	var emitErr error
	emitUsage := func() error { return totals.Emit(usage, emit) }

	stderr, exitCode, err := plugin.StreamDetachedCommand(ctx, runtimecli.WorkDir(req), env, nil, func(raw []byte) error {
		if tokens, fileWrite := agyStepAccount(raw); tokens != nil {
			stepTokens += *tokens
			usage.Context = tokens
			sawStepTokens = true
		} else if fileWrite && !sawFileWrite {
			sawFileWrite = true
			if sawStepTokens {
				usage.BeforeFirstWrite = new(stepTokens)
			}
		}
		progress, fragment := agyProgress(raw)
		if progress != "" {
			if emitErr = emit(plugin.Event{Progress: progress}); emitErr != nil {
				return emitErr
			}
		}
		if fragment != "" && fragments.Len() < 1<<20 {
			fragments.WriteString(fragment[:min(len(fragment), (1<<20)-fragments.Len())])
		}
		line := parseAgyLine(raw)
		terminal = terminal || line.Terminal
		appendAgyDiagnostic(&failures, line.Failure)
		appendAgyDiagnostic(&codes, line.ErrorCode)
		cliText = runtimecli.FirstText(line.CLIText, cliText)
		if len(line.Structured) > 0 {
			structured = line.Structured
		}
		if line.Output != "" {
			if line.Terminal {
				finalOut = strings.TrimSpace(line.Output)
			} else {
				appendAgyBounded(&streamOut, line.Output, 1<<20)
			}
		}
		if line.Usage.Tokens != nil {
			usage.TokenParts = line.Usage.TokenParts
			t := *line.Usage.Tokens
			if usage.Tokens == nil || *usage.Tokens != t {
				usage.Tokens = &t
			}
		}
		if line.Usage.Cost != nil {
			c := *line.Usage.Cost
			if usage.Cost == nil || *usage.Cost != c || !sameAgyBasis(usage.Basis, line.Usage.Basis) {
				usage.Cost = &c
				usage.Basis = nil
				if line.Usage.Basis != nil {
					basis := *line.Usage.Basis
					usage.Basis = &basis
				}
			}
		}
		if line.SessionID != "" && !sessionEmitted {
			sessionEmitted = true
			emitErr = emit(plugin.Event{SessionID: line.SessionID})
		}
		if emitErr == nil {
			emitErr = emitUsage()
		}
		return emitErr
	}, bin, args...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if emitErr != nil {
		return emitErr
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		var lookupErr *exec.Error
		var pathErr *os.PathError
		if errors.As(err, &lookupErr) || (errors.As(err, &pathErr) && pathErr.Op == "fork/exec") {
			return agyEmitExit(emit, 127, agyEnvironmentError(err.Error()))
		}
		return err
	}
	if err := emitUsage(); err != nil {
		return err
	}
	// A completed turn wins over transient retry text from the CLI.
	if terminal && failures.Len() == 0 && exitCode == 0 {
		if out := runtimecli.FirstText(finalOut, streamOut.String(), fragments.String()); out != "" || len(structured) > 0 {
			ev := runtimecli.OutputEvent(out)
			ev.StructuredOutput = structured
			if err := emit(ev); err != nil {
				return err
			}
		}
		return agyEmitExit(emit, exitCode, nil)
	}
	return agyEmitExit(emit, exitCode, runtimecli.ClassifyStream(exitCode, terminal, codes.String(), failures.String(), stderr, cliText, time.Now()))
}

func appendAgyDiagnostic(b *strings.Builder, message string) {
	appendAgyBounded(b, message, 8<<10)
}

func appendAgyBounded(b *strings.Builder, message string, limit int) {
	if message = strings.TrimSpace(message); message != "" && b.Len() < limit {
		b.WriteString(message[:min(len(message), limit-b.Len())])
		b.WriteByte('\n')
	}
}

func agyEmitExit(emit func(plugin.Event) error, code int, failure *plugin.RuntimeError) error {
	if failure != nil {
		if err := emit(plugin.Event{Error: failure}); err != nil {
			return err
		}
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: code}})
}

func agyEnvironmentError(message string) *plugin.RuntimeError {
	message = strings.TrimSpace(message)
	return &plugin.RuntimeError{Class: plugin.ErrorEnvironment, Message: message[:min(len(message), 1024)]}
}

func sameAgyBasis(a, b *domain.Basis) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func parseAgyLine(line []byte) runtimecli.Line {
	var row struct {
		runtimecli.Spend
		Event   string           `json:"event"`
		Role    string           `json:"role"`
		Status  json.RawMessage  `json:"status"`
		Error   json.RawMessage  `json:"error"`
		Message json.RawMessage  `json:"message"`
		Result  json.RawMessage  `json:"result"`
		Text    string           `json:"text"`
		Usage   runtimecli.Spend `json:"usage"`
		Stats   runtimecli.Spend `json:"stats"`
	}
	if err := json.Unmarshal(line, &row); err != nil {
		if json.Valid(line) {
			return runtimecli.Line{}
		}
		return runtimecli.Line{CLIText: string(line)}
	}

	// Agy 1.5 nests the terminal status/response/usage under "result" instead
	// of reporting them at the top level. Recognize that shape first and fall
	// back to the older flat format otherwise.
	var nested struct {
		Turns    *int64 `json:"num_turns"`
		Status   string `json:"status"`
		Response string `json:"response"`
		// Structured repeats the response as JSON when the run asked for a schema.
		Structured json.RawMessage  `json:"structured_output"`
		Usage      runtimecli.Spend `json:"usage"`
	}
	if (row.Event == "result" || row.Event == "") && len(row.Result) > 0 && json.Unmarshal(row.Result, &nested) == nil && nested.Status != "" {
		result := runtimecli.Line{
			Terminal: true,
			Usage:    runtimecli.ReportedUsage(nested.Usage, row.Spend, row.Usage, row.Stats),
		}
		result.Usage.Turns = nested.Turns
		if match := conversationID.FindSubmatch(line); len(match) > 0 {
			result.SessionID = string(match[1])
		}
		status := strings.ToLower(strings.TrimSpace(nested.Status))
		if status == "success" || status == "ok" {
			result.Output = nested.Response
			if string(nested.Structured) != "null" {
				result.Structured = nested.Structured
			}
		} else {
			result.ErrorCode = runtimecli.ErrorCodes(line, row.Error, row.Result)
			result.Failure = runtimecli.FirstText(runtimecli.ErrorText(row.Error), nested.Response, "agy result status: "+runtimecli.FirstText(nested.Status, "missing"))
		}
		return result
	}

	resultText := runtimecli.FirstText(runtimecli.ErrorText(row.Result), row.Text)
	result := runtimecli.Line{
		Terminal: row.Event == "result",
	}
	if match := conversationID.FindSubmatch(line); len(match) > 0 {
		result.SessionID = string(match[1])
	}
	if row.Event == "message" && (row.Role == "" || row.Role == "assistant") {
		result.Output = resultText
	}
	if result.Terminal {
		result.Usage = runtimecli.ReportedUsage(row.Spend, row.Usage, row.Stats)
		if status := runtimecli.ErrorText(row.Status); status != "success" && status != "ok" {
			result.Failure = runtimecli.FirstText(runtimecli.ErrorText(row.Error), runtimecli.ErrorText(row.Message), resultText, "agy result status: "+runtimecli.FirstText(status, "missing"))
		} else {
			result.Output = resultText
		}
	}
	if row.Event == "error" {
		result.Failure = runtimecli.FirstText(runtimecli.ErrorText(row.Error), runtimecli.ErrorText(row.Message), resultText, "agy reported an error")
	}
	if result.Failure != "" {
		result.ErrorCode = runtimecli.ErrorCodes(line, row.Error, row.Message, row.Result)
	}
	return result
}

// agyProgress extracts a short progress line and, for agent_response rows, the
// raw text fragment from an agy init or step_update row. The run loop emits the
// progress line as Event.Progress immediately so the live stream and silent-run
// detection see activity without polluting Event.Output, and collects raw
// fragments without inserted line breaks as a fallback if the terminal result
// row carries no final response.
func agyProgress(line []byte) (progress, fragment string) {
	var row struct {
		Event string `json:"event"`
		Init  *struct {
			Model json.RawMessage `json:"model"`
		} `json:"init"`
		StepUpdate *struct {
			StepType  string `json:"step_type"`
			ToolName  string `json:"tool_name"`
			Text      string `json:"text"`
			TextDelta string `json:"text_delta"`
		} `json:"step_update"`
	}
	if err := json.Unmarshal(line, &row); err != nil {
		return "", ""
	}
	switch row.Event {
	case "init":
		model := ""
		if row.Init != nil {
			var s string
			if json.Unmarshal(row.Init.Model, &s) == nil {
				model = strings.TrimSpace(s)
			}
		}
		return strings.TrimSpace("init " + model), ""
	case "step_update":
		su := row.StepUpdate
		if su == nil {
			return "", ""
		}
		switch su.StepType {
		case "tool":
			name := strings.TrimSpace(su.ToolName)
			if name == "" {
				return "tool", ""
			}
			return "tool " + name, ""
		case "agent_response":
			frag := su.TextDelta
			if frag == "" {
				frag = su.Text
			}
			return strings.TrimSpace(runtimecli.FirstText(su.Text, su.TextDelta)), frag
		default:
			return strings.TrimSpace(su.StepType), ""
		}
	default:
		return "", ""
	}
}

// agyStepAccount reads per-step token usage and file-write tool invocations from agy step_update rows.
func agyStepAccount(line []byte) (tokens *int64, fileWrite bool) {
	var row struct {
		Event      string `json:"event"`
		StepUpdate *struct {
			StepType string           `json:"step_type"`
			ToolName string           `json:"tool_name"`
			Usage    runtimecli.Spend `json:"usage"`
		} `json:"step_update"`
	}
	if json.Unmarshal(line, &row) != nil || row.Event != "step_update" || row.StepUpdate == nil {
		return nil, false
	}
	if row.StepUpdate.StepType == "tool" && runtimecli.IsFileWriteTool(row.StepUpdate.ToolName) {
		return nil, true
	}
	if u := runtimecli.ReportedUsage(row.StepUpdate.Usage); u.Tokens != nil {
		return u.Tokens, false
	}
	return nil, false
}

func agyHandshake() plugin.Handshake {
	return plugin.Handshake{
		DefaultModels: []plugin.DefaultModel{
			{Model: "gemini-4-hydrogen", Effort: "low", Tier: domain.TierLow, Cost: new(33.75)},
			{Model: "gemini-4-neon", Effort: "medium", Tier: domain.TierMid, Cost: new(67.5)},
			{Model: "gemini-4-carbon", Effort: "high", Tier: domain.TierStrong, Cost: new(90.0)},
		},
		Kind:                plugin.KindRuntime,
		ContractVersion:     plugin.ContractVersion,
		Capabilities:        []string{"agy", "session_capture", "sandbox_extra_writable", "stream_usage", plugin.CapabilityStructuredOutput, plugin.CapabilityEffortInModel},
		UsageScope:          domain.UsageScopeSession,
		CacheWriteReadRatio: new(10.0),
	}
}

func main() {
	adapter := &agyAdapter{cli: runtimecli.CLI{Name: "agy"}}
	if err := plugin.ServeRuntime(context.Background(), os.Stdin, os.Stdout, agyHandshake(), adapter); err != nil {
		fmt.Fprintf(os.Stderr, "agy runtime adapter: %v\n", err)
		os.Exit(1)
	}
}
