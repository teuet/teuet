package nodeagent

import (
	"context"
	"os"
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
