package nodeagent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/teuet/teuet/internal/domain"
)

// claudeContextWindowTokens is the Claude CLI's context window, used to convert a session
// transcript's own reported token usage into a context-left percentage (SPEC §8.3, requirement
// 4). It is the one number this probe assumes rather than reads; everything
// else comes from the runtime's own transcript.
const claudeContextWindowTokens = 200_000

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
	Message *struct {
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
}

// errNoClaudeTranscript reports that no Claude CLI session transcript could be found for the
// current working directory (SPEC §8.3, requirement 4): a fresh session that
// has not yet written one, or a HOME/working directory this probe cannot map to a transcript
// path.
var errNoClaudeTranscript = errors.New("no claude session transcript found")

// claudeProjectsDir is the Claude CLI's own transcript root, overridable in tests so they
// never touch a real $HOME.
var claudeProjectsDir = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "projects"), nil
}

// claudeEncodedCwd mirrors the Claude CLI's own project-directory naming: the working
// directory's path with every path separator replaced by "-" (SPEC §8.3,
// requirement 4), the same convention visible in the CLI's own `~/.claude/projects/<encoded>`
// layout.
func claudeEncodedCwd(cwd string) string {
	return strings.ReplaceAll(cwd, string(filepath.Separator), "-")
}

// latestClaudeTranscript returns the most recently modified `*.jsonl` transcript file under
// this working directory's Claude CLI project directory — the current session's own
// transcript, the same file the CLI itself just appended to (SPEC §8.3,
// requirement 4).
func latestClaudeTranscript(cwd string) (string, error) {
	root, err := claudeProjectsDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, claudeEncodedCwd(cwd))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var latest string
	var latestMod int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if mod := info.ModTime().UnixNano(); latest == "" || mod > latestMod {
			latest, latestMod = filepath.Join(dir, e.Name()), mod
		}
	}
	if latest == "" {
		return "", errNoClaudeTranscript
	}
	return latest, nil
}

// lastClaudeUsage scans a Claude CLI transcript for the last recorded `message.usage`, the
// runtime's own freshest token-usage snapshot for the session (SPEC §8.3,
// requirement 4). Lines it cannot parse are skipped rather than failing the whole read: a
// transcript may be mid-write on its last line.
func lastClaudeUsage(path string) (claudeUsage, bool) {
	f, err := os.Open(path)
	if err != nil {
		return claudeUsage{}, false
	}
	defer f.Close()
	var last claudeUsage
	found := false
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		var entry claudeTranscriptEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			continue
		}
		if entry.Message != nil && entry.Message.Usage != nil {
			last, found = *entry.Message.Usage, true
		}
	}
	return last, found
}

// claudeContextLeftPct reports the current Claude CLI session's context-left percentage from
// its own transcript's last reported usage, or nil with a reason when none is available (SPEC
// §8.3, requirement 4; K7: unavailable with a reason, never a guess).
func claudeContextLeftPct(cwd string) (*float64, string) {
	path, err := latestClaudeTranscript(cwd)
	if err != nil {
		return nil, "transcript_unavailable"
	}
	usage, ok := lastClaudeUsage(path)
	if !ok {
		return nil, "transcript_unavailable"
	}
	used := usage.total()
	pct := 100 * (1 - float64(used)/float64(claudeContextWindowTokens))
	if pct < 0 {
		pct = 0
	}
	return &pct, ""
}

// isTeuetWaitRunning reports whether the hosted session's tmux pane is currently idle in
// `teuet l3 wait` (SPEC §8.3, requirement 1): the one moment a hosted session
// is reliably idle rather than mid-turn inside its runtime adapter. The pane's own foreground
// process is the runtime (the session starts with `bash -lc '<runtime> ...'`, and a CLI agent
// like `claude` stays the foreground process for the tty even while it shells out to run
// `teuet l3 wait` as a tool call), so pane_current_command alone can never show "teuet"; this
// instead walks the pane's process tree for a running `teuet l3 wait` descendant.
// tmuxSocketArgs lets a test point every tmux invocation this file makes at a private,
// disposable server instead of the ambient one (SPEC §8.3, requirement 7); nil
// in production, which always talks to the node's one ambient tmux server.
var tmuxSocketArgs = func() []string { return nil }

func tmuxCommand(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "tmux", append(tmuxSocketArgs(), args...)...)
}

func isTeuetWaitRunning(ctx context.Context, member domain.ID) bool {
	out, err := tmuxCommand(ctx, "display-message", "-p", "-t", tmuxWindowName(member), "#{pane_pid}").Output()
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return false
	}
	return anyDescendantRunsL3Wait(pid)
}

// anyDescendantRunsL3Wait reports whether pid or any of its descendants (read from /proc,
// Linux-only — the nodes this runs on all have /proc) is running `teuet l3 wait`: its argv
// contains "teuet", "l3", and "wait" as separate tokens, the same split a shell gives the
// literal command this ritual's fixed prompts instruct a session to run.
func anyDescendantRunsL3Wait(pid int) bool {
	tree := map[int][]int{}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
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
	queue := []int{pid}
	seen := map[int]bool{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		if runsL3Wait(cur) {
			return true
		}
		queue = append(queue, tree[cur]...)
	}
	return false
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

// claudeContextProbe builds the hostL3ContextProbe a node wires for a hosted Claude CLI
// session (SPEC §8.3, requirement 4): context-left from the session's own
// transcript usage, idle from its tmux pane's process tree. For any other runtime it returns
// nil — no transcript to read, so the session is never rotated on a guess (K7). dir is the
// hosted L3's own working directory (HostL3Spec.Dir): the probe must read that session's own
// transcript, never whichever session under the node process's current working directory
// happens to have the newest `*.jsonl` — a human's session, or an unrelated one, in the same
// repository would otherwise supply the percentage Fleet shows and rotation fires on.
func claudeContextProbe(runtime string, member domain.ID, dir string) hostL3ContextProbe {
	if runtime != "claude" {
		return nil
	}
	return func(ctx context.Context) (*float64, bool, string) {
		cwd := dir
		if cwd == "" {
			wd, err := os.Getwd()
			if err != nil {
				return nil, false, "transcript_unavailable"
			}
			cwd = wd
		}
		pct, reason := claudeContextLeftPct(cwd)
		return pct, isTeuetWaitRunning(ctx, member), reason
	}
}
