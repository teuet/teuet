package nodeagent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/plugin"
)

func TestL3AttentionReplacesFileWhileOpenForReading(t *testing.T) {
	dir := t.TempDir()
	const member = "alice"
	if err := WriteL3Attention(dir, member, domain.L3AttentionAwaitingInput); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(l3AttentionFile(dir, member))
	if err != nil {
		t.Fatal(err)
	}
	// On Windows this read handle blocks replacement until it closes.
	closed := make(chan error, 1)
	time.AfterFunc(50*time.Millisecond, func() { closed <- reader.Close() })
	t.Cleanup(func() {
		if err := <-closed; err != nil {
			t.Error(err)
		}
	})
	if err := WriteL3Attention(dir, member, domain.L3AttentionAwaitingApproval); err != nil {
		t.Fatal(err)
	}
	if got := ReadL3Attention(dir, member); got != domain.L3AttentionAwaitingApproval {
		t.Fatalf("attention = %q, want %q", got, domain.L3AttentionAwaitingApproval)
	}
}

// TestAttentionNeverAutoAnswers verifies that across the full hosted-L3 attention flow
// (hook signal -> repeated heartbeats past 5 min -> activity resumed), the hosting node
// forwards the attention signal to L0 and never injects or types any input into the
// adapter or session.
func TestAttentionNeverAutoAnswers(t *testing.T) {
	stateDir := t.TempDir()
	rt := &fakeRuntime{hs: plugin.Handshake{Capabilities: []string{"fake", plugin.CapabilityInject}}}
	host := &fakeHost{
		runtimes:   map[string]*fakeRuntime{"cmd": rt},
		qualifyRes: map[string]plugin.ProbeSuiteResult{"cmd": {Passed: true}},
	}
	client := &fakeKernelClient{}
	clock := &stepClock{at: baseTime}
	ag := New(Config{
		NodeID:   "node-1",
		StateDir: stateDir,
		Runtimes: []RuntimeSpec{{Name: "fake", Command: "cmd", PoolID: "pool-a"}},
		HostL3:   &HostL3Spec{Member: "alice", Runtime: "fake"},
	}, client, host, nil, nil, nil, clock)
	if err := ag.Qualify(t.Context()); err != nil {
		t.Fatalf("Qualify: %v", err)
	}
	a := ag.(*agent)

	launches := 0
	a.hostL3.brief = func(context.Context) (string, error) { return "BRIEF", nil }
	a.hostL3.launchOverride = func(context.Context, string) error { launches++; return nil }
	a.hostL3.aliveOverride = func() bool { return true }

	// The hosted heartbeat starts the session independently of worker renewal.
	if err := a.sendHostHeartbeat(t.Context()); err != nil {
		t.Fatalf("initial sendHostHeartbeat: %v", err)
	}
	if launches != 1 {
		t.Fatalf("launches = %d, want 1", launches)
	}

	// Hook writes awaiting_approval; node forwards it on the next two heartbeats (spanning 6 min).
	if err := WriteL3Attention(stateDir, "alice", domain.L3AttentionAwaitingApproval); err != nil {
		t.Fatalf("WriteL3Attention: %v", err)
	}
	clock.at = clock.at.Add(time.Minute)
	if err := a.sendHostHeartbeat(t.Context()); err != nil {
		t.Fatalf("attention sendHostHeartbeat 1: %v", err)
	}
	clock.at = clock.at.Add(6 * time.Minute)
	if err := a.sendHostHeartbeat(t.Context()); err != nil {
		t.Fatalf("attention sendHostHeartbeat 2: %v", err)
	}

	// Activity resumes (hook state cleared); node forwards empty AttentionKind.
	if err := ClearL3Attention(stateDir, "alice"); err != nil {
		t.Fatalf("ClearL3Attention: %v", err)
	}
	clock.at = clock.at.Add(time.Minute)
	if err := a.sendHostHeartbeat(t.Context()); err != nil {
		t.Fatalf("activity sendHostHeartbeat: %v", err)
	}

	if len(client.heartbeats) != 4 {
		t.Fatalf("heartbeats = %d, want 4", len(client.heartbeats))
	}
	if got := client.heartbeats[1].HostedL3.AttentionKind; got != domain.L3AttentionAwaitingApproval {
		t.Fatalf("heartbeat[1].AttentionKind = %q, want %q", got, domain.L3AttentionAwaitingApproval)
	}
	if got := client.heartbeats[2].HostedL3.AttentionKind; got != domain.L3AttentionAwaitingApproval {
		t.Fatalf("heartbeat[2].AttentionKind = %q, want %q", got, domain.L3AttentionAwaitingApproval)
	}
	if got := client.heartbeats[3].HostedL3.AttentionKind; got != "" {
		t.Fatalf("heartbeat[3].AttentionKind = %q, want empty on activity", got)
	}

	// The fake adapter must never receive any inject or input during the entire flow.
	if len(rt.injectReqs) != 0 {
		t.Fatalf("injectReqs = %+v, want none: node must never auto-answer prompts", rt.injectReqs)
	}
	if len(rt.startReqs) != 0 {
		t.Fatalf("startReqs = %+v, want none", rt.startReqs)
	}
	if launches != 1 {
		t.Fatalf("launches = %d, want 1 (no extra session restarts/input)", launches)
	}
}

func TestClassifyPaneTailAttentionRecentLinesOnly(t *testing.T) {
	// An approval prompt buried older than paneTailRecentLines must be ignored.
	oldPrompt := []string{"Do you want to proceed? [y/n]"}
	for range paneTailRecentLines {
		oldPrompt = append(oldPrompt, "normal output line")
	}
	if got := ClassifyPaneTailAttention(oldPrompt); got != "" {
		t.Fatalf("ClassifyPaneTailAttention(oldPrompt) = %q, want empty", got)
	}

	// A recent approval prompt in the tail is classified as awaiting_approval.
	recentApproval := []string{"running tests...", "Allow once? [y/n]"}
	if got := ClassifyPaneTailAttention(recentApproval); got != domain.L3AttentionAwaitingApproval {
		t.Fatalf("ClassifyPaneTailAttention(recentApproval) = %q, want %q", got, domain.L3AttentionAwaitingApproval)
	}

	// A recent input prompt in the tail is classified as awaiting_input.
	recentInput := []string{"step 2", "Waiting for input:"}
	if got := ClassifyPaneTailAttention(recentInput); got != domain.L3AttentionAwaitingInput {
		t.Fatalf("ClassifyPaneTailAttention(recentInput) = %q, want %q", got, domain.L3AttentionAwaitingInput)
	}
}

type stepClock struct{ at time.Time }

func (c *stepClock) Now() time.Time { return c.at }

// A signal holds the news back while its prompt is open, and ends when the transcript goes on,
// as it does when a supervisor wrote the signal by mistake inside a tool call (SPEC §7.8).
func TestAttentionEndsWhenTheTranscriptGoesOn(t *testing.T) {
	const (
		claudeResult = `{"type":"user","timestamp":"2026-01-02T00:00:01.100Z","message":{"role":"user","content":[{"type":"tool_result","content":"recorded"}]}}`
		claudeEnd    = `{"type":"assistant","timestamp":"2026-01-02T00:00:02Z","message":{"id":"b","role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Done"}]}}`
		codexResult  = `{"timestamp":"2026-01-02T00:00:01.100Z","type":"response_item","payload":{"type":"custom_tool_call_output"}}`
		codexEnd     = `{"timestamp":"2026-01-02T00:00:02Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"one"}}`
		agyResult    = `{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-01-02T00:00:00Z"}`
		agyEnd       = `{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-01-02T00:00:01Z"}`
		agyNotice    = `{"step_index":4,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-01-02T00:00:02Z"}`
	)
	claude := []string{
		`{"type":"user","timestamp":"2026-01-02T00:00:00Z","message":{"role":"user","content":[{"type":"tool_result","content":"earlier"}]}}`,
		`{"type":"assistant","timestamp":"2026-01-02T00:00:00.500Z","message":{"id":"a","role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use"}]}}`,
		`{"type":"queue-operation","timestamp":"2026-01-02T00:05:00Z"}`,
	}
	codex := []string{
		`{"timestamp":"2026-01-02T00:00:00Z","type":"event_msg","payload":{"type":"task_started","turn_id":"one"}}`,
		`{"timestamp":"2026-01-02T00:00:00.500Z","type":"response_item","payload":{"type":"custom_tool_call"}}`,
		`{"timestamp":"2026-01-02T00:05:00Z","type":"event_msg","payload":{"type":"token_count"}}`,
	}
	agy := []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-01-02T00:00:00Z"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-01-02T00:00:00Z","tool_calls":[{}]}`,
		`{"step_index":2,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","created_at":"2026-01-02T00:00:05Z"}`,
	}
	agyRunning := append(slices.Clone(agy[:2]),
		`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"RUNNING","created_at":"2026-01-02T00:00:00Z"}`)
	for _, tc := range []struct {
		name, file string
		read       func(string) sessionReading
		prompt     []string // the rows while the prompt is open
		next       string
	}{
		{"claude tool result", "session.jsonl", readClaudeTranscript, claude, claudeResult},
		{"claude end of turn", "session.jsonl", readClaudeTranscript, claude, claudeEnd},
		{"codex tool result", "rollout-example.jsonl", readCodexRollout, codex, codexResult},
		{"codex end of turn", "rollout-example.jsonl", readCodexRollout, codex, codexEnd},
		{"agy tool result", ".system_generated/logs/transcript_full.jsonl", readAgyTranscript, agy, agyResult},
		{"agy tool result before a system message", ".system_generated/logs/transcript_full.jsonl", readAgyTranscript, agyRunning, agyResult + "\n" + agyNotice},
		{"agy end of turn", ".system_generated/logs/transcript_full.jsonl", readAgyTranscript, agy, agyEnd},
		{"agy end of turn before a system message", ".system_generated/logs/transcript_full.jsonl", readAgyTranscript, agy, agyEnd + "\n" + agyNotice},
		{"agy running tool, then its result", ".system_generated/logs/transcript_full.jsonl", readAgyTranscript, agyRunning, agyResult},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marked := time.Date(2026, 1, 2, 0, 0, 1, 0, time.UTC)
			dir := t.TempDir()
			path := filepath.Join(dir, filepath.FromSlash(tc.file))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			write := func(at time.Time, rows ...string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, at, at); err != nil {
					t.Fatal(err)
				}
			}
			source := path
			if strings.HasPrefix(tc.name, "agy") {
				source = dir
			}
			h := newNewsHost(t)
			probe := h.probe
			h.probe = func(ctx context.Context) (*float64, bool, string) {
				h.observeUsage(tc.read(source))
				return probe(ctx)
			}
			write(marked.Add(time.Minute), tc.prompt...)
			if err := WriteL3Attention(h.cfg.StateDir, h.spec.Member, domain.L3AttentionAwaitingApproval); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(l3AttentionFile(h.cfg.StateDir, h.spec.Member), marked, marked); err != nil {
				t.Fatal(err)
			}
			h.say("say-1", "Hold the release")
			h.ticks(time.Hour)
			h.woken() // the text would answer the prompt
			if got := h.report(false, false, false).AttentionKind; got != domain.L3AttentionAwaitingApproval {
				t.Fatalf("attention at the open prompt = %q", got)
			}

			write(marked.Add(2*time.Minute), append(slices.Clone(tc.prompt), tc.next)...)
			h.ticks(time.Minute)
			h.woken([]string{"Hold the release"})
			if got := ReadL3Attention(h.cfg.StateDir, h.spec.Member); got != "" {
				t.Fatalf("attention after the session went on = %q", got)
			}
		})
	}
}

// A signal written while an outdated one is being removed stays.
func TestStaleAttentionRemovalKeepsANewSignal(t *testing.T) {
	h := newNewsHost(t)
	dir, member := h.cfg.StateDir, h.spec.Member
	old := time.Now().Add(-2 * time.Hour)
	h.movedAt = old.Add(time.Hour)
	for range 2000 {
		if err := WriteL3Attention(dir, member, domain.L3AttentionAwaitingInput); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(l3AttentionFile(dir, member), old, old); err != nil {
			t.Fatal(err)
		}
		written := make(chan error, 1)
		go func() { written <- WriteL3Attention(dir, member, domain.L3AttentionAwaitingApproval) }()
		dropErr := h.dropStaleAttention()
		if err := <-written; err != nil || dropErr != nil {
			t.Fatal(err, dropErr)
		}
		if got := ReadL3Attention(dir, member); got != domain.L3AttentionAwaitingApproval {
			t.Fatalf("attention written during the removal = %q", got)
		}
	}
}
