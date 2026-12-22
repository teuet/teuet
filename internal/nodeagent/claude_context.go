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

	"github.com/teuet/teuet/internal/domain"
)

// claudeUsage is the subset of a Claude CLI transcript entry's `message.usage` object this
// probe reads (SPEC §8.3, requirement 4): the same fields the runtime itself
// reports for billing, already summed by the CLI to include cache reads/writes.
type claudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	OutputTokens             int `json:"output_tokens"`
}

func (u claudeUsage) total() int {
	return u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens + u.OutputTokens
}

type claudeTranscriptEntry struct {
	Type            string `json:"type"`
	Subtype         string `json:"subtype"`
	CompactMetadata struct {
		PostTokens int `json:"postTokens"`
	} `json:"compactMetadata"`
	Message *struct {
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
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

// lastClaudeContextTokens reads the latest usage or compaction boundary.
// Unparseable lines are skipped because the transcript may be mid-write.
func lastClaudeContextTokens(path string) (int, string) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "transcript_unavailable"
	}
	defer f.Close()
	var tokens int
	reason := "transcript_unavailable"
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		var entry claudeTranscriptEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		switch {
		case entry.Type == "system" && entry.Subtype == "compact_boundary":
			tokens, reason = entry.CompactMetadata.PostTokens, ""
			if tokens <= 0 {
				reason = "compacted_usage_unavailable"
			}
		case entry.Message != nil && entry.Message.Usage != nil:
			tokens, reason = entry.Message.Usage.total(), ""
		}
	}
	return tokens, reason
}

func claudeContextLeftPct(path string, window int) (*float64, string) {
	tokens, reason := lastClaudeContextTokens(path)
	if reason != "" {
		return nil, reason
	}
	pct := 100 * (1 - float64(tokens)/float64(window))
	pct = max(0, pct)
	return &pct, ""
}

// tmuxSocketArgs lets a test point every tmux invocation this file makes at a private,
// disposable server instead of the ambient one (SPEC §8.3, requirement 7); nil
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

// claudeContextProbe uses process registrations to identify the hosted session,
// including when its runtime command is a launcher.
func claudeContextProbe(spec HostL3Spec) hostL3ContextProbe {
	return func(ctx context.Context) (*float64, bool, string) {
		if spec.ContextWindow <= 0 {
			return nil, false, "context_window_undeclared"
		}
		pids := paneProcesses(ctx, spec.Member)
		if len(pids) == 0 {
			return nil, false, "pane_process_unavailable"
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, false, "session_registration_unavailable"
		}
		root := filepath.Join(home, ".claude")
		session, ok := claudeSession(root, pids)
		if !ok {
			return nil, false, "session_registration_unavailable"
		}
		escape := strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`)
		matches, err := filepath.Glob(filepath.Join(escape.Replace(root), "projects", "*", escape.Replace(session.SessionID)+".jsonl"))
		if err != nil || len(matches) != 1 {
			return nil, false, "transcript_unavailable"
		}
		pct, reason := claudeContextLeftPct(matches[0], spec.ContextWindow)
		return pct, session.Status == "idle" || slices.ContainsFunc(pids, runsL3Wait), reason
	}
}
