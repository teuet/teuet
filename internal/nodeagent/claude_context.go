package nodeagent

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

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
	var input, total int64
	for _, n := range []*int64{u.Input, u.Write, u.Read, u.Output} {
		if n != nil {
			total += *n
		}
	}
	var combined *int64
	if u.Input != nil || u.Write != nil {
		for _, n := range []*int64{u.Input, u.Write} {
			if n != nil {
				input += *n
			}
		}
		combined = &input
	}
	return total, domain.TokenParts{Input: combined, CacheRead: u.Read, Output: u.Output}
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

type claudeSessionRegistration struct {
	SessionID string `json:"sessionId"`
	ProcStart string `json:"procStart"`
	Status    string `json:"status"`
}

func claudeSession(root string, pids []int) (claudeSessionRegistration, bool) {
	for _, pid := range pids {
		data, err := os.ReadFile(filepath.Join(root, "sessions", strconv.Itoa(pid)+".json"))
		if err != nil {
			continue
		}
		var session claudeSessionRegistration
		if json.Unmarshal(data, &session) != nil ||
			!filepath.IsLocal(session.SessionID) || filepath.Base(session.SessionID) != session.SessionID {
			continue
		}
		start, ok := processStartTime(pid)
		if !ok || session.ProcStart != strconv.FormatUint(start, 10) {
			continue
		}
		return session, true
	}
	return claudeSessionRegistration{}, false
}

// claudePayback holds the cache-read payback accounting since the last compaction (SPEC §7.8).
type claudePayback struct {
	known       bool
	base        int64
	rewritten   int64
	rewritten1h int64
	excessRead  int64
	calls       int
	lastWorkAt  time.Time
}

type claudeCallRecord struct {
	usage      claudeUsage
	stopReason string
	at         time.Time
}

// readClaudeTranscript reads the context tokens after the latest usage or compaction, the ID of the
// latest compaction boundary, the usage of the whole session, and the cache-read payback since the
// last compaction. Unparseable lines are skipped because the transcript may be mid-write.
func readClaudeTranscript(path string) (tokens int, reason, boundary string, usage domain.HostedTokenUsage, payback claudePayback) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "transcript_unavailable", "", domain.HostedTokenUsage{Unavailable: "transcript_unavailable"}, claudePayback{}
	}
	defer f.Close()
	var anonymous []claudeCallRecord
	var modelAt time.Time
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
		return 0, "transcript_unavailable", "", domain.HostedTokenUsage{Unavailable: "transcript_unavailable"}, claudePayback{}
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
	return tokens, reason, boundary, usage, payback
}

func claudeContextLeftPct(path string, window int) (*float64, string) {
	tokens, reason, _, _, _ := readClaudeTranscript(path)
	return contextLeftPct(tokens, reason, window)
}

func contextLeftPct(tokens int, reason string, window int) (*float64, string) {
	if reason != "" {
		return nil, reason
	}
	pct := 100 * (1 - float64(tokens)/float64(window))
	pct = max(0, pct)
	return &pct, ""
}

// tmuxSocketArgs lets a test point every tmux invocation this file makes at a private,
// disposable server instead of the ambient one (SPEC §7.8, requirement 7); nil
// in production, which always talks to the node's one ambient tmux server.
var tmuxSocketArgs = func() []string { return nil }

func tmuxCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "tmux", append(tmuxSocketArgs(), args...)...)
}

// paneProcesses returns the exact tmux pane PID and its descendants in breadth-first
// order. /proc provides the parent PID for each live process on the node.
func paneProcesses(ctx context.Context, member domain.ID) []int {
	out, err := tmuxCommand(ctx, "display-message", "-p", "-t", "="+tmuxWindowName(member)+":", "#{pane_pid}").Output()
	if err != nil {
		return nil
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return nil
	}
	return processTree(pid)
}

func processTree(pid int) []int {
	tree := map[int][]int{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	for _, e := range entries {
		childPID, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue
		}
		// Field 4 (after the `(comm)` field, which may itself contain spaces/parens) is the
		// parent PID.
		closeParen := strings.LastIndexByte(string(data), ')')
		if closeParen < 0 {
			continue
		}
		fields := strings.Fields(string(data)[closeParen+1:])
		if len(fields) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		tree[ppid] = append(tree[ppid], childPID)
	}
	pids := []int{pid}
	seen := map[int]bool{pid: true}
	for i := 0; i < len(pids); i++ {
		for _, child := range tree[pids[i]] {
			if !seen[child] {
				pids = append(pids, child)
				seen[child] = true
			}
		}
	}
	return pids
}

// runsL3Wait reports whether pid's own argv (not its descendants') is a `teuet l3 wait`
// invocation.
func runsL3Wait(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return false
	}
	args := strings.Split(strings.TrimRight(string(data), "\x00"), "\x00")
	hasTeuet, hasL3, hasWait := false, false, false
	for _, a := range args {
		switch {
		case a == "teuet" || strings.HasSuffix(a, "/teuet"):
			hasTeuet = true
		case a == "l3":
			hasL3 = true
		case a == "wait":
			hasWait = true
		}
	}
	return hasTeuet && hasL3 && hasWait
}

// claudeIdle is the status of a registered session that is at the end of its turn.
const claudeIdle = "idle"

// claudeSessionStatus reads the status the member's session registered, "" when unknown. A
// session without one that runs `teuet l3 wait` is idle; one that says it is busy is not, since
// the wait may run in the background.
func claudeSessionStatus(ctx context.Context, member domain.ID) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	pids := paneProcesses(ctx, member)
	session, _ := claudeSession(filepath.Join(home, ".claude"), pids)
	if session.Status == "" && slices.ContainsFunc(pids, runsL3Wait) {
		return claudeIdle
	}
	return session.Status
}

// claudeContextProbe uses process registrations to identify the hosted session,
// including when its runtime command is a launcher.
func claudeContextProbe(spec HostL3Spec, observe ...func(path, boundary string, usage domain.HostedTokenUsage, payback claudePayback)) hostL3ContextProbe {
	return hostedContextProbe(spec, func(ctx context.Context) []int { return paneProcesses(ctx, spec.Member) }, observe...)
}

func hostedContextProbe(spec HostL3Spec, processes func(context.Context) []int, observe ...func(path, boundary string, usage domain.HostedTokenUsage, payback claudePayback)) hostL3ContextProbe {
	return func(ctx context.Context) (*float64, bool, string) {
		if spec.ContextWindow <= 0 && len(observe) == 0 {
			return nil, false, "context_window_undeclared"
		}
		unavailable := func(session, reason string) (*float64, bool, string) {
			for _, report := range observe {
				report("", "", domain.HostedTokenUsage{Session: session, Unavailable: reason}, claudePayback{})
			}
			if spec.ContextWindow <= 0 {
				reason = "context_window_undeclared"
			}
			return nil, false, reason
		}
		pids := processes(ctx)
		if len(pids) == 0 {
			return unavailable("", "pane_process_unavailable")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return unavailable("", "session_registration_unavailable")
		}
		root := filepath.Join(home, ".claude")
		session, ok := claudeSession(root, pids)
		if !ok {
			if path := codexRolloutPath(pids); path != "" {
				usage := readCodexRollout(path)
				for _, report := range observe {
					report(path, "", usage, claudePayback{})
				}
				reason := "context_unavailable"
				if spec.ContextWindow <= 0 {
					reason = "context_window_undeclared"
				}
				return nil, slices.ContainsFunc(pids, runsL3Wait), reason
			}
			return unavailable("", "session_registration_unavailable")
		}
		escape := strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`)
		matches, err := filepath.Glob(filepath.Join(escape.Replace(root), "projects", "*", escape.Replace(session.SessionID)+".jsonl"))
		if err != nil || len(matches) != 1 {
			return unavailable(session.SessionID, "transcript_unavailable")
		}
		tokens, reason, boundary, usage, payback := readClaudeTranscript(matches[0])
		usage.Session = session.SessionID
		for _, report := range observe {
			report(matches[0], boundary, usage, payback)
		}
		idle := session.Status == claudeIdle || slices.ContainsFunc(pids, runsL3Wait)
		if spec.ContextWindow <= 0 {
			return nil, idle, "context_window_undeclared"
		}
		pct, reason := contextLeftPct(tokens, reason, spec.ContextWindow)
		return pct, idle, reason
	}
}
