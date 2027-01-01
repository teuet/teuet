package nodeagent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const ClaudeContextArg = "--internal-claude-context"

// Claude reports the window in statusLine input, independently of the model
// name. Keep only the session ID and window beside this launch's authority.
func claudeContextArgs(args []string) []string {
	if (runtime.GOOS != "linux" && runtime.GOOS != "darwin") || slices.ContainsFunc(args, func(arg string) bool {
		return arg == "--settings" || strings.HasPrefix(arg, "--settings=")
	}) {
		return args
	}
	exe, err := os.Executable()
	if err != nil {
		return args
	}
	command, _ := json.Marshal(shellQuoteAll([]string{exe, ClaudeContextArg}))
	return append(args, "--settings", `{"statusLine":{"type":"command","command":`+string(command)+`}}`)
}

type claudeWindow struct {
	Session string `json:"session_id"`
	Size    int    `json:"context_window_size"`
}

// RecordClaudeContext handles the hosted status line without saving its full input.
func RecordClaudeContext(input io.Reader, output io.Writer) error {
	path := os.Getenv("TEUET_L3_SESSION")
	if !filepath.IsAbs(path) || !hostedAuthorityName.MatchString(filepath.Base(path)) {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return err
	}
	var status struct {
		Session string `json:"session_id"`
		Window  struct {
			Size  int     `json:"context_window_size"`
			Input int     `json:"total_input_tokens"`
			Used  float64 `json:"used_percentage"`
		} `json:"context_window"`
	}
	if err := json.NewDecoder(input).Decode(&status); err != nil {
		return err
	}
	// Claude rounds the used share of its auto-compact window, which can be far below the model's
	// window, so one more percent gives a lower bound that grows exact as the context fills.
	window := claudeWindow{Session: status.Session, Size: status.Window.Size}
	if status.Window.Input > 0 && status.Window.Used > 0 {
		window.Size = min(window.Size, int(100*float64(status.Window.Input)/(status.Window.Used+1)))
	}
	data, err := json.Marshal(window)
	if err != nil {
		return err
	}
	if err := writePrivateFile(path+".context", data); err != nil {
		return err
	}
	if status.Window.Size > 0 {
		_, err = fmt.Fprintf(output, "Context window: %d tokens\n", status.Window.Size)
	}
	return err
}

func claudeContextWindow(path, session string) int {
	var window claudeWindow
	data, err := os.ReadFile(path + ".context")
	if err != nil || json.Unmarshal(data, &window) != nil || window.Session != session {
		return 0
	}
	return window.Size
}

type claudeCacheCreation struct {
	Ephemeral5m *int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h *int64 `json:"ephemeral_1h_input_tokens"`
}

type claudeUsage struct {
	Input         *int64               `json:"input_tokens"`
	Write         *int64               `json:"cache_creation_input_tokens"`
	CacheCreation *claudeCacheCreation `json:"cache_creation"`
	Read          *int64               `json:"cache_read_input_tokens"`
	Output        *int64               `json:"output_tokens"`
}

// cacheWriteSplit splits cache_creation_input_tokens into 5-minute and 1-hour writes;
// without an explicit split (or for any unattributed remainder), the 5-minute price holds.
func (u claudeUsage) cacheWriteSplit() (write5m, write1h int64) {
	var total int64
	if u.Write != nil && *u.Write > 0 {
		total = *u.Write
	}
	if u.CacheCreation != nil {
		if u.CacheCreation.Ephemeral5m != nil && *u.CacheCreation.Ephemeral5m > 0 {
			write5m = *u.CacheCreation.Ephemeral5m
		}
		if u.CacheCreation.Ephemeral1h != nil && *u.CacheCreation.Ephemeral1h > 0 {
			write1h = *u.CacheCreation.Ephemeral1h
		}
	}
	if sum := write5m + write1h; sum < total {
		write5m += total - sum
	}
	return write5m, write1h
}

func (u claudeUsage) parts() (int64, domain.TokenParts) {
	var total int64
	for _, n := range []*int64{u.Input, u.Write, u.Read, u.Output} {
		if n != nil {
			total += *n
		}
	}
	return total, domain.TokenParts{Input: u.Input, CacheWrite: u.Write, CacheRead: u.Read, Output: u.Output}
}

type claudeTranscriptEntry struct {
	Type             string `json:"type"`
	Subtype          string `json:"subtype"`
	UUID             string `json:"uuid"`
	Timestamp        string `json:"timestamp"`
	IsMeta           bool   `json:"isMeta"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	CompactMetadata  struct {
		PostTokens int `json:"postTokens"`
	} `json:"compactMetadata"`
	Message *struct {
		ID         string          `json:"id"`
		Model      string          `json:"model"`
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      *claudeUsage    `json:"usage"`
	} `json:"message"`
}

func isLocalCommandOutput(s string) bool {
	s = strings.TrimSpace(s)
	for _, tag := range []string{"local-command-stdout", "local-command-stderr", "local-command-caveat"} {
		if strings.HasPrefix(s, "<"+tag+">") && strings.HasSuffix(s, "</"+tag+">") {
			return true
		}
	}
	return false
}

// isUserTurn reports whether e is a message or wake from outside that starts a turn,
// ignoring records Claude writes in the user role (meta records, tool results, local command output).
func (e claudeTranscriptEntry) isUserTurn() bool {
	if e.Type != "user" || e.IsMeta || e.IsCompactSummary || e.Message == nil {
		return false
	}
	if e.Message.Role != "" && e.Message.Role != "user" {
		return false
	}
	if len(e.Message.Content) == 0 {
		return false
	}
	var text string
	if json.Unmarshal(e.Message.Content, &text) == nil {
		return strings.TrimSpace(text) != "" && !isLocalCommandOutput(text)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) == nil {
		for _, b := range blocks {
			switch b.Type {
			case "tool_result":
				continue
			case "text":
				if strings.TrimSpace(b.Text) == "" || isLocalCommandOutput(b.Text) {
					continue
				}
			}
			return true
		}
	}
	return false
}

// movesOn reports whether e is a tool result or the end of a turn, which no open prompt allows.
func (e claudeTranscriptEntry) movesOn() bool {
	if e.Message == nil {
		return false
	}
	if e.Type == "assistant" {
		return e.Message.StopReason != "" && e.Message.StopReason != "tool_use"
	}
	type block struct {
		Type string `json:"type"`
	}
	var blocks []block
	return e.Type == "user" && json.Unmarshal(e.Message.Content, &blocks) == nil &&
		slices.ContainsFunc(blocks, func(b block) bool { return b.Type == "tool_result" })
}

type claudeSessionRegistration struct {
	SessionID string `json:"sessionId"`
	ProcStart string `json:"procStart"`
	Status    string `json:"status"`
}

func claudeSession(root string, procs *hostedProcesses) (claudeSessionRegistration, bool) {
	for _, pid := range procs.pids {
		data, err := os.ReadFile(filepath.Join(root, "sessions", strconv.Itoa(pid)+".json"))
		if err != nil {
			continue
		}
		var session claudeSessionRegistration
		if json.Unmarshal(data, &session) != nil ||
			!filepath.IsLocal(session.SessionID) || filepath.Base(session.SessionID) != session.SessionID {
			continue
		}
		want := normalizeStartToken(session.ProcStart)
		start, ok := procs.startToken(pid)
		if !ok || want == "" || normalizeStartToken(start) != want {
			continue
		}
		return session, true
	}
	return claudeSessionRegistration{}, false
}

type claudeCallRecord struct {
	usage      claudeUsage
	stopReason string
	at         time.Time
}

// readClaudeTranscript reads the context tokens after the latest usage or compaction, the ID of the
// latest compaction boundary, the usage of the whole session, and the cache-read payback since the
// last compaction. Unparseable lines are skipped because the transcript may be mid-write.
func readClaudeTranscript(path string) sessionReading {
	var tokens int
	var reason, boundary string
	var usage domain.HostedTokenUsage
	var payback sessionPayback
	f, err := os.Open(path)
	if err != nil {
		return unavailableSession("", "transcript_unavailable")
	}
	defer f.Close()
	var anonymous []claudeCallRecord
	var modelAt, startedAt, movedAt time.Time
	var sawMessage bool
	messages := map[string]claudeCallRecord{}
	var sinceCompact []claudeUsage
	sinceIndex := map[string]int{}
	compacted := false
	var postTokens int64
	reason = "transcript_unavailable"
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		var entry claudeTranscriptEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		if !sawMessage && (entry.Type == "user" || entry.Type == "assistant") {
			startedAt, _ = time.Parse(time.RFC3339Nano, entry.Timestamp)
			sawMessage = true
		}
		if entry.movesOn() {
			if at, err := time.Parse(time.RFC3339Nano, entry.Timestamp); err == nil && at.After(movedAt) {
				movedAt = at
			}
		}
		switch {
		case entry.Type == "system" && entry.Subtype == "compact_boundary":
			tokens, reason, boundary = entry.CompactMetadata.PostTokens, "", entry.UUID
			if tokens <= 0 {
				reason = "compacted_usage_unavailable"
			}
			compacted, postTokens = true, int64(entry.CompactMetadata.PostTokens)
			sinceCompact, sinceIndex = nil, map[string]int{}
		case entry.isUserTurn():
			if entry.Timestamp != "" {
				if at, err := time.Parse(time.RFC3339Nano, entry.Timestamp); err == nil && at.After(payback.lastWorkAt) {
					payback.lastWorkAt = at
				}
			}
		case entry.Message != nil && entry.Message.Usage != nil:
			total, _ := entry.Message.Usage.parts()
			tokens, reason = int(total), ""
			var at time.Time
			if entry.Timestamp != "" {
				at, _ = time.Parse(time.RFC3339Nano, entry.Timestamp)
			}
			if total > 0 && (at.IsZero() || !at.Before(modelAt)) {
				usage.Model, modelAt = entry.Message.Model, at
			}
			rec := claudeCallRecord{usage: *entry.Message.Usage, stopReason: entry.Message.StopReason, at: at}
			if entry.Message.ID == "" {
				anonymous = append(anonymous, rec)
				sinceCompact = append(sinceCompact, *entry.Message.Usage)
			} else {
				if prev, ok := messages[entry.Message.ID]; ok && rec.at.IsZero() {
					rec.at = prev.at
				}
				messages[entry.Message.ID] = rec
				if i, ok := sinceIndex[entry.Message.ID]; ok {
					sinceCompact[i] = *entry.Message.Usage
				} else {
					sinceIndex[entry.Message.ID] = len(sinceCompact)
					sinceCompact = append(sinceCompact, *entry.Message.Usage)
				}
			}
		}
	}
	add := func(rec claudeCallRecord) {
		total, parts := rec.usage.parts()
		if usage.Tokens == nil {
			usage.Tokens, usage.TokenParts = &total, parts
		} else {
			*usage.Tokens += total
			usage.TokenParts = usage.TokenParts.Add(parts)
		}
		if rec.stopReason != "end_turn" && rec.at.After(payback.lastWorkAt) {
			payback.lastWorkAt = rec.at
		}
	}
	for _, rec := range anonymous {
		add(rec)
	}
	for _, rec := range messages {
		add(rec)
	}
	if scanner.Err() != nil {
		return unavailableSession("", "transcript_unavailable")
	}
	if usage.Tokens == nil {
		usage.Unavailable = "transcript_unavailable"
	}
	payback.calls = len(anonymous) + len(messages)
	if compacted {
		if postTokens > 0 {
			payback.base = postTokens
			payback.rewritten = postTokens
			if len(sinceCompact) > 0 {
				if w5, w1h := sinceCompact[0].cacheWriteSplit(); w5+w1h > 0 {
					payback.rewritten = w5
					payback.rewritten1h = w1h
				}
			}
			payback.known = true
		}
	} else if len(sinceCompact) > 0 {
		if w5, w1h := sinceCompact[0].cacheWriteSplit(); w5+w1h > 0 {
			payback.base = w5 + w1h
			payback.rewritten = w5
			payback.rewritten1h = w1h
			payback.known = true
		}
	}
	if payback.known {
		hasRead := false
		for _, u := range sinceCompact {
			if u.Read != nil {
				hasRead = true
				if *u.Read > payback.base {
					payback.excessRead += *u.Read - payback.base
				}
			}
		}
		if len(sinceCompact) > 1 && !hasRead {
			payback.known = false
		}
	}
	return sessionReading{tokens: tokens, reason: reason, boundary: boundary, usage: usage, startedAt: startedAt, movedAt: movedAt, payback: payback}
}

// tmuxSocketArgs lets a test point every tmux invocation this file makes at a private,
// disposable server instead of the ambient one (SPEC §7.8, requirement 7); nil
// in production, which always talks to the node's one ambient tmux server.
var tmuxSocketArgs = func() []string { return nil }

func tmuxCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "tmux", append(tmuxSocketArgs(), args...)...)
}
