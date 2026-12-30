// Command grok adapts the Grok CLI streaming-json protocol to the runtime contract.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
	runtimecli "github.com/teuet/teuet/plugins/runtime/internal"
)

var requiredGrokFlags = []string{
	"--prompt-file", "--output-format", "--session-id", "-r", "--model",
	"--effort", "--always-approve", "--cwd",
}

type grokAdapter struct {
	cli       runtimecli.CLI
	newID     func() string
	promptDir string
}

func grokEffort(effort string, tier domain.ModelTier) string {
	return runtimecli.Effort(effort, tier, "xhigh")
}

func buildGrokArgs(req plugin.StartRequest, promptFile, sessionFlag, sessionID string) []string {
	args := []string{"--prompt-file", promptFile, "--output-format", "streaming-json", sessionFlag, sessionID}
	if model := strings.TrimSpace(req.Model); model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--effort", grokEffort(req.Effort, req.Tier), "--always-approve")
	if dir := runtimecli.WorkDir(req); dir != "" {
		args = append(args, "--cwd", dir)
	}
	// Grok's session CLI rejects --add-dir non-interactively ("additionalDirectories
	// is not supported"). It does not need one: --add-dir only widens grok's own
	// file-editing tools, while git commands run through its unrestricted shell
	// tool and can already reach the shared .git dir outside cwd (verified against
	// the installed grok CLI in a real worktree). See plugins/runtime/README.md.
	return args
}

// Probe checks the installed grok CLI's flags. grok has no confirmed read-only status
// command (unlike claude's "auth status" or codex's "login status"), so this is the only
// credential signal the probe can give: a healthy probe here does not itself prove the
// stored credential is valid, only that the binary is installed and up to date (SPEC §8.1,
// §12.2).
func (a *grokAdapter) Probe(ctx context.Context, req plugin.ProbeRequest) (plugin.ProbeResponse, error) {
	return a.cli.Probe(ctx, req, requiredGrokFlags)
}

func (a *grokAdapter) Start(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = a.newID()
	}
	return a.run(ctx, req, "--session-id", sessionID, emit)
}

func (a *grokAdapter) Resume(ctx context.Context, req plugin.StartRequest, emit func(plugin.Event) error) error {
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		return plugin.ErrMissingSessionID
	}
	return a.run(ctx, req, "-r", sessionID, emit)
}

func (a *grokAdapter) run(ctx context.Context, req plugin.StartRequest, sessionFlag, sessionID string, emit func(plugin.Event) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// CreateTemp uses mode 0600.
	f, err := os.CreateTemp(cmp.Or(a.promptDir, req.Env["TMPDIR"]), "teuet-grok-prompt-*.txt")
	if err == nil {
		defer os.Remove(f.Name())
		_, writeErr := f.WriteString(req.Prompt)
		err = errors.Join(writeErr, f.Close())
	}
	if err != nil {
		if err := emit(plugin.Event{Error: &plugin.RuntimeError{
			Class: plugin.ErrorEnvironment, Message: fmt.Sprintf("write grok prompt file: %v", err),
		}}); err != nil {
			return err
		}
		return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: 1}})
	}

	if err := emit(plugin.Event{SessionID: sessionID}); err != nil {
		return err
	}
	return a.cli.Run(ctx, req, buildGrokArgs(req, f.Name(), sessionFlag, sessionID), parseGrokLine, func(event plugin.Event) error {
		event.Error = runtimecli.WithLoginCommand(event.Error, "grok login")
		return emit(event)
	})
}

func rawJSONString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) > 0 && json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	return "", false
}

func parseGrokLine(line []byte) runtimecli.Line {
	var row struct {
		runtimecli.Spend
		Type              string           `json:"type"`
		Subtype           string           `json:"subtype"`
		Status            json.RawMessage  `json:"status"`
		IsError           bool             `json:"is_error"`
		Result            json.RawMessage  `json:"result"`
		StopReason        string           `json:"stopReason"`
		StopReasonSnake   string           `json:"stop_reason"`
		Message           json.RawMessage  `json:"message"`
		Data              json.RawMessage  `json:"data"`
		ToolCallID        string           `json:"toolCallId"`
		ToolName          string           `json:"toolName"`
		RawInput          json.RawMessage  `json:"rawInput"`
		Error             json.RawMessage  `json:"error"`
		Errors            json.RawMessage  `json:"errors"`
		Usage             runtimecli.Spend `json:"usage"`
		Turns             *int64           `json:"num_turns"`
		CostIsPartial     bool             `json:"cost_is_partial"`
		UsageIsIncomplete bool             `json:"usage_is_incomplete"`
	}
	if err := json.Unmarshal(line, &row); err != nil {
		if json.Valid(line) {
			return runtimecli.Line{}
		}
		return runtimecli.Line{CLIText: string(line)}
	}

	message := runtimecli.ErrorText(row.Message)
	resultText := runtimecli.ErrorText(row.Result)
	dataText := runtimecli.ErrorText(row.Data)
	errorText := runtimecli.ErrorText(row.Error)
	status := runtimecli.ErrorText(row.Status)
	result := runtimecli.Line{
		Text:     runtimecli.FirstText(message, resultText, dataText),
		Terminal: row.Type == "end" || row.Type == "result" || (row.Type == "" && len(row.Result) > 0),
	}
	switch reason := runtimecli.FirstText(row.StopReason, row.StopReasonSnake); {
	case row.Type == "text":
		result.TextFragment = true
		if raw, ok := rawJSONString(row.Data); ok {
			result.Output = raw
		} else {
			result.Output = dataText
		}
	case row.Type == "thought" || row.Type == "tool_call" || row.Type == "tool_call_update":
	case errorText != "":
		result.Failure = errorText
	case row.Type == "error" || row.IsError || strings.HasPrefix(row.Subtype, "error") ||
		status == "error" || status == "failure" || status == "failed":
		result.Failure = runtimecli.FirstText(runtimecli.ErrorText(row.Errors), message, resultText, "grok reported an error")
	case result.Terminal && reason != "" && reason != "end_turn":
		result.Failure = runtimecli.FirstText(message, resultText, "grok turn ended with stop reason "+reason)
	case result.Terminal:
		result.Output = resultText
	}
	// A usage row is a live cumulative total, not only a terminal receipt.
	// end.total_tokens stays authoritative because each row replaces the last.
	if (row.Type == "usage" || result.Terminal || result.Failure != "") && !row.UsageIsIncomplete {
		result.Usage = runtimecli.ReportedUsage(row.Spend, row.Usage)
		result.Usage.Turns = row.Turns
		if row.CostIsPartial {
			result.Usage.Cost, result.Usage.Basis = nil, nil
		}
	}
	result.Progress, result.Opened, result.Closed = grokProgress(row.Type, status, row.ToolCallID, row.ToolName, runtimecli.ToolCommand(row.RawInput))
	if result.Failure != "" {
		result.ErrorCode = runtimecli.ErrorCodes(line, row.Error, row.Message, row.Result)
		result.Progress = "" // an error row is not work
	}
	return result
}

// grokProgress names a thought or tool row. A tool call is open until an
// update reports it completed, failed or cancelled.
func grokProgress(kind, status, id, tool, command string) (text string, opened, closed []string) {
	switch kind {
	case "thought":
		return kind, nil, nil
	case "tool_call":
		return runtimecli.ProgressText(kind+" "+tool, command), []string{id}, nil
	case "tool_call_update":
		if status == "completed" || status == "failed" || status == "cancelled" {
			closed = []string{id}
		}
		return kind, nil, closed
	}
	return "", nil, nil
}

func main() {
	hs := plugin.Handshake{
		DefaultModels: []plugin.DefaultModel{
			{Model: "grok-4.7", Effort: "low", Tier: domain.TierLow, Cost: new(73.0)},
			{Model: "grok-4.7", Effort: "medium", Tier: domain.TierMid, Cost: new(73.0)},
			{Model: "grok-4.7", Effort: "xhigh", Tier: domain.TierStrong, Cost: new(73.0)},
		},
		Kind:                plugin.KindRuntime,
		ContractVersion:     plugin.ContractVersion,
		Capabilities:        []string{"grok", "session_assign", "sandbox_extra_writable", "stream_usage"},
		UsageScope:          domain.UsageScopeRun,
		CacheWriteReadRatio: new(4.0),
	}
	adapter := &grokAdapter{cli: runtimecli.CLI{Name: "grok"}, newID: runtimecli.NewUUIDv4}
	if err := plugin.ServeRuntime(context.Background(), os.Stdin, os.Stdout, hs, adapter); err != nil {
		fmt.Fprintf(os.Stderr, "grok runtime adapter: %v\n", err)
		os.Exit(1)
	}
}
