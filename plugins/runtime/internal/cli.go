// Package runtimecli shares the CLI lifecycle for streaming runtime adapters.
package runtimecli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

type CLI struct {
	Name   string
	Binary string
	Now    func() time.Time
}

func (c CLI) ResolveBinary(env map[string]string) string {
	key := "TEUET_" + strings.ToUpper(c.Name) + "_BIN"
	return FirstText(env[key], c.Binary, os.Getenv(key), c.Name)
}

func WorkDir(req plugin.StartRequest) string {
	return FirstText(req.CWD, req.Sandbox.Worktree)
}

func AddDirs(args, dirs []string) []string {
	for _, dir := range dirs {
		if dir = strings.TrimSpace(dir); dir != "" {
			args = append(args, "--add-dir", dir)
		}
	}
	return args
}

func FirstText(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

// NewUUIDv4 returns a random RFC 4122 version-4 UUID string.
func NewUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Probe checks that the installed binary exposes the required flags. It is read-only and
// never starts a model turn (SPEC §8.1, §12.2): a caller that wants a credential or quota
// signal adds its own read-only read after a healthy Probe, the way agy's own adapter reads
// its "usage" command.
func (c CLI) Probe(ctx context.Context, req plugin.ProbeRequest, flags []string) (plugin.ProbeResponse, error) {
	bin := c.ResolveBinary(req.Env)
	help, err := plugin.RunDetachedCommand(ctx, "", plugin.MergeEnv(nil, req.Env), nil, 512<<10, bin, "--help")
	if ctx.Err() != nil {
		return plugin.ProbeResponse{}, ctx.Err()
	}
	if err != nil {
		return plugin.ProbeResponse{Error: environmentError(fmt.Sprintf("%s --help failed: %v", c.Name, err))}, nil
	}
	helpWords := strings.FieldsFunc(help.Stdout+"\n"+help.Stderr, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("[],=|()", r)
	})
	for _, flag := range flags {
		if !slices.Contains(helpWords, flag) {
			return plugin.ProbeResponse{Error: environmentError(fmt.Sprintf("%s --help missing required flag %s", c.Name, flag))}, nil
		}
	}
	return plugin.ProbeResponse{OK: true}, nil
}

// Line contains the protocol fields an adapter recognizes in one stdout row.
type Line struct {
	SessionID string
	Terminal  bool
	Failure   string
	CLIText   string
	Text      string
	ErrorCode string
	// Progress is one short work line; Opened and Closed list the command or
	// tool call ids the row started and completed.
	Progress string
	Opened   []string
	Closed   []string
	Output   string
	// TextFragment marks Output as a verbatim piece of streamed answer text.
	TextFragment bool
	// Structured is the answer in the requested output schema.
	Structured json.RawMessage
	Usage      plugin.Usage
}

// Run streams progress, session IDs and cumulative usage, then emits the
// available answer, any runtime failure and the child exit.
func (c CLI) Run(ctx context.Context, req plugin.StartRequest, args []string, parse func([]byte) Line, emit func(plugin.Event) error) error {
	var terminal, sessionEmitted bool
	var failures, codes strings.Builder
	var finalOut, cliText string
	var usage plugin.Usage
	var totals CumulativeUsage
	var answer streamedText
	tick, stopTick := Ticks()
	defer stopTick()
	progress := NewProgress(emit, tick)
	defer progress.Close()
	emit = progress.Emit
	// Forward each new cumulative total while the child is still running.
	// A later row replaces the previous total; the same total is not emitted twice.
	emitUsage := func() error { return totals.Emit(usage, emit) }
	onLine := func(raw []byte) error {
		line := parse(raw)
		if line.TextFragment {
			return answer.add(line.Output, progress)
		}
		if err := answer.flush(progress); err != nil {
			return err
		}
		if err := progress.Row(line.Progress, line.Opened, line.Closed); err != nil {
			return err
		}
		terminal = terminal || line.Terminal
		appendDiagnostic(&failures, line.Failure)
		appendDiagnostic(&codes, line.ErrorCode)
		cliText = FirstText(line.CLIText, cliText)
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
		if line.SessionID != "" && !sessionEmitted {
			sessionEmitted = true
			if err := emit(plugin.Event{SessionID: line.SessionID}); err != nil {
				return err
			}
		}
		return emitUsage()
	}
	var lineErr error
	stderr, exitCode, err := plugin.StreamDetachedCommand(ctx, WorkDir(req), plugin.MergeEnv(nil, req.Env), nil, func(raw []byte) error {
		lineErr = onLine(raw)
		return lineErr
	}, c.ResolveBinary(req.Env), args...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if lineErr != nil {
		return lineErr
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		var lookupErr *exec.Error
		var pathErr *os.PathError
		if errors.As(err, &lookupErr) || (errors.As(err, &pathErr) && pathErr.Op == "fork/exec") {
			return emitExit(emit, 127, environmentError(err.Error()))
		}
		return err
	}
	if err := answer.flush(progress); err != nil {
		return err
	}
	if out := cmp.Or(finalOut, answer.output.String()); out != "" {
		if err := emit(OutputEvent(out)); err != nil {
			return err
		}
	}
	// A completed turn wins over transient retry text from the CLI.
	if terminal && failures.Len() == 0 && exitCode == 0 {
		return emitExit(emit, exitCode, nil)
	}
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	return emitExit(emit, exitCode, ClassifyStream(exitCode, terminal, codes.String(), failures.String(), stderr, cliText, now))
}

// WithLoginCommand adds sign-in guidance to an authentication failure.
func WithLoginCommand(err *plugin.RuntimeError, command string) *plugin.RuntimeError {
	if err != nil && err.Class == plugin.ErrorAuth {
		err.LoginCommand = command
	}
	return err
}

// CumulativeUsage forwards each new total and skips a second copy of the same total.
// Callers choose which total to report.
type CumulativeUsage struct {
	last plugin.Usage
	sent bool
}

func (u *CumulativeUsage) Emit(usage plugin.Usage, emit func(plugin.Event) error) error {
	if usage.Tokens == nil && usage.Cost == nil && usage.TokenParts == (domain.TokenParts{}) {
		return nil
	}
	if u.sent && sameUsage(u.last, usage) {
		return nil
	}
	snap := cloneUsage(usage)
	if err := emit(plugin.Event{Usage: snap}); err != nil {
		return err
	}
	u.last = *snap
	u.sent = true
	return nil
}

// StepSummary sorts observed call sizes in place.
func StepSummary(sizes []int64) domain.StepUsage {
	if len(sizes) == 0 {
		return domain.StepUsage{}
	}
	slices.Sort(sizes)
	lo, hi := sizes[(len(sizes)-1)/2], sizes[len(sizes)/2]
	return domain.StepUsage{MedianStepTokens: new(lo + (hi-lo)/2), PeakStepTokens: new(sizes[len(sizes)-1])}
}

func cloneUsage(u plugin.Usage) *plugin.Usage {
	for _, n := range []**int64{&u.Tokens, &u.BeforeFirstWrite, &u.Context, &u.Input, &u.CacheWrite, &u.CacheRead, &u.Output, &u.Turns, &u.MedianStepTokens, &u.PeakStepTokens, &u.WaitingTokens} {
		if *n != nil {
			*n = new(**n)
		}
	}
	if u.Cost != nil {
		u.Cost = new(*u.Cost)
	}
	if u.Basis != nil {
		u.Basis = new(*u.Basis)
	}
	return &u
}

func sameUsage(a, b plugin.Usage) bool {
	return sameInt64(a.Tokens, b.Tokens) && sameInt64(a.BeforeFirstWrite, b.BeforeFirstWrite) && sameInt64(a.Context, b.Context) &&
		sameInt64(a.Input, b.Input) && sameInt64(a.CacheWrite, b.CacheWrite) && sameInt64(a.CacheRead, b.CacheRead) &&
		sameInt64(a.Output, b.Output) && sameInt64(a.Turns, b.Turns) && sameInt64(a.MedianStepTokens, b.MedianStepTokens) &&
		sameInt64(a.PeakStepTokens, b.PeakStepTokens) && sameInt64(a.WaitingTokens, b.WaitingTokens) &&
		sameFloat64(a.Cost, b.Cost) && sameBasis(a.Basis, b.Basis)
}

// IsFileWriteTool reports whether a runtime tool name writes or edits a file.
func IsFileWriteTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "write", "edit", "multiedit", "notebookedit",
		"write_file", "edit_file", "write_to_file", "replace_file_content", "multi_replace_file_content",
		"file_change", "apply_patch":
		return true
	}
	return false
}

func sameInt64(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameFloat64(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameBasis(a, b *domain.Basis) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func appendDiagnostic(b *strings.Builder, message string) {
	appendBounded(b, message, 8<<10)
}

// AppendMiddle appends message to b, cutting from the middle when the combined text exceeds limit.
func AppendMiddle(b *strings.Builder, message string, limit int) {
	if message = strings.TrimSpace(message); message == "" {
		return
	}
	if b.Len()+len(message)+1 <= limit {
		b.WriteString(message)
		b.WriteByte('\n')
		return
	}
	cut := plugin.CutMiddle(b.String()+message+"\n", limit)
	b.Reset()
	b.WriteString(cut)
}

func appendBounded(b *strings.Builder, message string, limit int) {
	if message = strings.TrimSpace(message); message != "" && b.Len() < limit {
		b.WriteString(message[:min(len(message), limit-b.Len())])
		b.WriteByte('\n')
	}
}

func emitExit(emit func(plugin.Event) error, code int, failure *plugin.RuntimeError) error {
	if failure != nil {
		if err := emit(plugin.Event{Error: failure}); err != nil {
			return err
		}
	}
	return emit(plugin.Event{Exit: &plugin.ExitEvent{Code: code}})
}

func environmentError(message string) *plugin.RuntimeError {
	return &plugin.RuntimeError{Class: plugin.ErrorEnvironment, Message: compact(message)}
}

var (
	quotaText = regexp.MustCompile(`(?im)resource[\s_-]?exhausted|exhausted your quota|credits? balance is too low|credit[\s_-]?limit|usage[\s_-]?limit|out of credits|\b(?:returned|got|responded with)\s+429\b|^\s*429\s*$`)
	authText  = regexp.MustCompile(`(?i)not signed in|please sign in|sign in again|login expired`)
)

// ClassifyStream selects a diagnostic from the vendor stream or CLI.
func ClassifyStream(exitCode int, terminal bool, codes, failure, stderr, stdout string, now time.Time) *plugin.RuntimeError {
	if failure == "" {
		if exitCode == 0 && terminal {
			return nil
		}
		stderr = strings.TrimSpace(stderr)
		failure = strings.TrimSpace(stderr[strings.LastIndexByte(stderr, '\n')+1:])
		if strings.Contains(failure, "exec_command failed") {
			failure = ""
		} else if stderr == "" && !terminal {
			failure = stdout
		}
	} else if codes != "" {
		if classified := Classify(exitCode, codes, now); classified != nil && (classified.Class == plugin.ErrorAuth || classified.Class == plugin.ErrorQuota || classified.Class == plugin.ErrorUnknownModel) {
			classified.Message = plugin.ClassifyRuntimeError(1, failure, now).Message
			classified.RetryAt = plugin.ParseRetryAt(failure, now)
			return classified
		}
		if classified := Classify(exitCode, strings.Join(strings.Fields(codes), " ")+" "+failure, now); classified != nil && classified.Class == plugin.ErrorUnknownModel {
			classified.Message = plugin.ClassifyRuntimeError(1, failure, now).Message
			classified.RetryAt = plugin.ParseRetryAt(failure, now)
			return classified
		}
	}
	if exitCode == 0 {
		exitCode = 1
	}
	return Classify(exitCode, failure, now)
}

// Classify extends the plugin classifier with spellings used by streaming CLIs.
func Classify(exitCode int, message string, now time.Time) *plugin.RuntimeError {
	rtErr := plugin.ClassifyRuntimeError(exitCode, message, now)
	if rtErr != nil && (rtErr.Class == plugin.ErrorQuota || rtErr.Class == plugin.ErrorAuth || rtErr.Class == plugin.ErrorUnknownModel) {
		return rtErr
	}
	switch {
	case quotaText.MatchString(message):
		return &plugin.RuntimeError{Class: plugin.ErrorQuota, Message: compact(message), RetryAt: plugin.ParseRetryAt(message, now)}
	case authText.MatchString(message):
		return &plugin.RuntimeError{Class: plugin.ErrorAuth, Message: compact(message), RetryAt: plugin.ParseRetryAt(message, now)}
	default:
		return rtErr
	}
}

func compact(message string) string {
	message = strings.TrimSpace(message)
	return message[:min(len(message), 1024)]
}

// Effort resolves a CLI reasoning effort flag from an explicit dispatch effort,
// falling back to the coarse model tier when Effort is empty. strongEffort names
// the CLI's highest effort spelling ("max" for claude, "xhigh" for codex/grok).
func Effort(effort string, tier domain.ModelTier, strongEffort string) string {
	switch e := strings.ToLower(strings.TrimSpace(effort)); e {
	case "low":
		return "low"
	case "medium", "mid":
		return "medium"
	case "high":
		return "high"
	case "xhigh", "max":
		return strongEffort
	case "":
		switch tier {
		case domain.TierLow:
			return "low"
		case domain.TierHigh:
			return "high"
		case domain.TierStrong:
			return strongEffort
		default:
			return "medium"
		}
	default:
		return e
	}
}
