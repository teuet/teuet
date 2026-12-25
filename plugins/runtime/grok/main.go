// Command grok adapts the Grok CLI streaming-json protocol to the runtime contract.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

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
	return a.stream(ctx, req, buildGrokArgs(req, f.Name(), sessionFlag, sessionID), emit)
}

const (
	grokOutputLimit        = 1 << 20
	grokDiagnosticLimit    = 8 << 10
	grokProgressChunkLimit = 160
)

func (a *grokAdapter) stream(ctx context.Context, req plugin.StartRequest, args []string, emit func(plugin.Event) error) error {
	var terminal bool
	var failures, codes, streamOut strings.Builder
	var finalOut, cliText string
	var usage plugin.Usage
	var totals runtimecli.CumulativeUsage
	var textBuf grokTextBuffer
	var emitErr error

	tick, stopTick := runtimecli.Ticks()
	defer stopTick()
	progress := runtimecli.NewProgress(emit, tick)
	defer progress.Close()
	emit = progress.Emit

	emitProgress := func(text string) error { return progress.Row(text, nil, nil) }
	emitUsage := func() error { return totals.Emit(usage, emit) }

	stderr, exitCode, err := plugin.StreamDetachedCommand(ctx, runtimecli.WorkDir(req), plugin.MergeEnv(nil, req.Env), nil, func(raw []byte) error {
		line, isText := parseGrokEvent(raw)
		if isText {
			if err := textBuf.Add(line.Output, emitProgress); err != nil {
				emitErr = err
				return err
			}
			return nil
		}
		if err := textBuf.Flush(&streamOut, emitProgress); err != nil {
			emitErr = err
			return err
		}
		if err := progress.Row(line.Progress, line.Opened, line.Closed); err != nil {
			emitErr = err
			return err
		}
		terminal = terminal || line.Terminal
		appendGrokDiagnostic(&failures, line.Failure)
		appendGrokDiagnostic(&codes, line.ErrorCode)
		cliText = runtimecli.FirstText(line.CLIText, cliText)
		if line.Output != "" {
			finalOut = strings.TrimSpace(line.Output)
		}
		if line.Usage.Tokens != nil {
			usage.TokenParts = line.Usage.TokenParts
			usage.Tokens = new(*line.Usage.Tokens)
		}
		if line.Usage.Cost != nil {
			usage.Cost = new(*line.Usage.Cost)
			usage.Basis = nil
			if line.Usage.Basis != nil {
				usage.Basis = new(*line.Usage.Basis)
			}
		}
		emitErr = emitUsage()
		return emitErr
	}, a.cli.ResolveBinary(req.Env), args...)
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
			msg := strings.TrimSpace(err.Error())
			return emitGrokExit(emit, 127, &plugin.RuntimeError{
				Class:   plugin.ErrorEnvironment,
				Message: msg[:min(len(msg), 1024)],
			})
		}
		return err
	}
	if err := textBuf.Flush(&streamOut, emitProgress); err != nil {
		return err
	}
	if err := emitUsage(); err != nil {
		return err
	}
	if out := cmp.Or(finalOut, streamOut.String()); out != "" {
		if err := emit(runtimecli.OutputEvent(out)); err != nil {
			return err
		}
	}
	// A completed turn wins over transient retry text from the CLI.
	if terminal && failures.Len() == 0 && exitCode == 0 {
		return emitGrokExit(emit, exitCode, nil)
	}
	now := time.Now()
	if a.cli.Now != nil {
		now = a.cli.Now()
	}
	return emitGrokExit(emit, exitCode, runtimecli.ClassifyStream(exitCode, terminal, codes.String(), failures.String(), stderr, cliText, now))
}

// grokTextBuffer joins neighbouring {"type":"text"} pieces verbatim and emits
// readable progress lines as lines or chunks complete.
type grokTextBuffer struct {
	span strings.Builder
	prog strings.Builder
}

func (b *grokTextBuffer) Add(piece string, emitProgress func(string) error) error {
	if piece == "" {
		return nil
	}
	if b.span.Len()+len(piece) <= grokOutputLimit {
		b.span.WriteString(piece)
	} else {
		cut := plugin.CutMiddle(b.span.String()+piece, grokOutputLimit)
		b.span.Reset()
		b.span.WriteString(cut)
	}
	b.prog.WriteString(piece)
	for {
		s := b.prog.String()
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			line, rest := s[:nl], s[nl+1:]
			b.prog.Reset()
			b.prog.WriteString(rest)
			if err := emitTextProgress(line, emitProgress); err != nil {
				return err
			}
			continue
		}
		if len(s) < grokProgressChunkLimit {
			return nil
		}
		cut := splitProgressChunk(s, grokProgressChunkLimit)
		chunk, rest := s[:cut], s[cut:]
		b.prog.Reset()
		b.prog.WriteString(rest)
		if err := emitTextProgress(chunk, emitProgress); err != nil {
			return err
		}
	}
}

func (b *grokTextBuffer) Flush(streamOut *strings.Builder, emitProgress func(string) error) error {
	if b.prog.Len() > 0 {
		rest := b.prog.String()
		b.prog.Reset()
		if err := emitTextProgress(rest, emitProgress); err != nil {
			return err
		}
	}
	if b.span.Len() > 0 {
		span := b.span.String()
		if streamOut.Len() > 0 && !strings.HasSuffix(streamOut.String(), "\n") && !strings.HasPrefix(span, "\n") {
			streamOut.WriteByte('\n')
		}
		streamOut.WriteString(span)
		if streamOut.Len() > grokOutputLimit {
			cut := plugin.CutMiddle(streamOut.String(), grokOutputLimit)
			streamOut.Reset()
			streamOut.WriteString(cut)
		}
		b.span.Reset()
	}
	return nil
}

func emitTextProgress(text string, emitProgress func(string) error) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return emitProgress(runtimecli.ProgressText("text", text))
}

func splitProgressChunk(s string, limit int) int {
	cut := min(limit, len(s))
	if cut < len(s) {
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(s)
			return size
		}
	}
	if sp := strings.LastIndexAny(s[:cut], " \t"); sp >= cut/2 {
		return sp + 1
	}
	return cut
}

func appendGrokDiagnostic(b *strings.Builder, message string) {
	if message = strings.TrimSpace(message); message != "" && b.Len() < grokDiagnosticLimit {
		b.WriteString(message[:min(len(message), grokDiagnosticLimit-b.Len())])
		b.WriteByte('\n')
	}
}

func emitGrokExit(emit func(plugin.Event) error, code int, failure *plugin.RuntimeError) error {
	if failure != nil {
		if err := emit(plugin.Event{Error: failure}); err != nil {
			return err
		}
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: code}})
}

func rawJSONString(raw json.RawMessage) (string, bool) {
	var s string
	if len(raw) > 0 && json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	return "", false
}

func parseGrokLine(line []byte) runtimecli.Line {
	parsed, _ := parseGrokEvent(line)
	return parsed
}

func parseGrokEvent(line []byte) (runtimecli.Line, bool) {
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
			return runtimecli.Line{}, false
		}
		return runtimecli.Line{CLIText: string(line)}, false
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
	return result, row.Type == "text"
}

// grokProgress names a text, thought or tool row. A tool call is open until an
// update reports it completed, failed or cancelled.
func grokProgress(kind, status, id, tool, command string) (text string, opened, closed []string) {
	switch kind {
	case "text", "thought":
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
