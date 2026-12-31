package nodeagent

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/plugin"
)

func TestCodexHostedUsageFromRollout(t *testing.T) {
	// The sanitized capture has the actual CLI's cumulative token-count events.
	capture := filepath.Join("..", "..", "plugins", "runtime", "codex", "testdata", "session.jsonl")
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "rollout-example.jsonl")
	header := `{"type":"session_meta","payload":{"id":"example-session"}}
{"type":"turn_context","payload":{"model":"example-first"}}
`
	tail := `
{"type":"turn_context","payload":{"model":"example-second"}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":38215,"cached_input_tokens":36765,"output_tokens":276,"total_tokens":38491}}}}
`
	if err := os.WriteFile(path, []byte(header+string(data)+tail), 0o600); err != nil {
		t.Fatal(err)
	}
	got := readCodexRollout(path).usage
	if got.Session != "example-session" || got.Model != "example-first" || got.Unavailable != "" ||
		got.Tokens == nil || *got.Tokens != 38491 || *got.Input != 1450 || got.CacheWrite == nil || *got.CacheWrite != 0 || *got.CacheRead != 36765 || *got.Output != 276 {
		t.Fatalf("reading after duplicate snapshot = %+v", got)
	}

	tail = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":38225,"cached_input_tokens":36770,"output_tokens":277,"total_tokens":38502}}}}
`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		rollouts, _ := paneSessionFiles(inspectPIDs(t.Context(), []int{os.Getpid()}))
		if got := codexRolloutPath(rollouts); realPath(got) != realPath(path) {
			t.Errorf("rollout held open by the session process = %q, want %q", got, path)
		}
	}
	_, err = f.WriteString(tail)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("append rollout: %v, close: %v", err, closeErr)
	}
	got = readCodexRollout(path).usage
	if got.Model != "example-second" || got.Tokens == nil || *got.Tokens != 38502 || *got.Input != 1455 || got.CacheWrite != nil {
		t.Fatalf("reading after model change = %+v", got)
	}
}

func openHostedRollout(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "rollout-"+name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func appendHostedRows(t *testing.T, f *os.File, rows string) {
	t.Helper()
	if _, err := fmt.Fprintln(f, rows); err != nil {
		t.Fatal(err)
	}
}

// The installed CLI wrote these rows during a scratch hosted run against a local
// model stub. The capture drops conversation content and substitutes identifiers.
func hostedCodexCapture(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile("testdata/codex_hosted_rollout.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func TestCodexHostedContextFromRollout(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires process file descriptors")
	}
	rollout := openHostedRollout(t, "example")
	rows := hostedCodexCapture(t)
	h := &hostL3Supervisor{spec: HostL3Spec{Runtime: "codex"}}
	probe := func(ctx context.Context) (*float64, bool, string) {
		return h.readContext(inspectPIDs(ctx, []int{os.Getpid()}))
	}
	appendHostedRows(t, rollout, strings.Join(rows[:4], "\n"))

	pct, idle, reason := probe(t.Context())
	if pct == nil || math.Abs(*pct-100*(1-910.0/258400)) > 0.001 || idle || reason != "" {
		t.Fatalf("running turn: context %v, idle %v, reason %q", pct, idle, reason)
	}
	h.spec.ContextWindow = 1000
	if pct, _, _ := probe(t.Context()); pct == nil || math.Abs(*pct-9) > 0.001 {
		t.Fatalf("context with configured window = %v, want 9%%", pct)
	}

	appendHostedRows(t, rollout, rows[4])
	if _, idle, _ := probe(t.Context()); !idle {
		t.Fatal("completed turn is not idle")
	}
	appendHostedRows(t, rollout, rows[5])
	appendHostedRows(t, rollout, `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"example-turn-1"}}`)
	if _, idle, _ := probe(t.Context()); idle {
		t.Fatal("another turn's abort made the current turn idle")
	}
	appendHostedRows(t, rollout, `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"example-turn-2"}}`)
	if _, idle, _ := probe(t.Context()); !idle {
		t.Fatal("aborted turn is not idle")
	}
}

func TestCodexHostedOwnCompaction(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires process file descriptors")
	}
	rollout := openHostedRollout(t, "example")
	rows := hostedCodexCapture(t)
	h := newTestHostL3Supervisor(t, nil)
	h.spec.ContextPolicy = HostL3ContextCompact
	h.probe = func(ctx context.Context) (*float64, bool, string) {
		return h.readContext(inspectPIDs(ctx, []int{os.Getpid()}))
	}
	var wakes []string
	h.wakeOverride = func(_ context.Context, message string) error {
		wakes = append(wakes, message)
		return nil
	}
	tick := func() {
		t.Helper()
		if _, _, _, err := h.tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	appendHostedRows(t, rollout, strings.Join(rows[:10], "\n"))
	appendHostedRows(t, rollout, `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":2940},"last_token_usage":{"total_tokens":0},"model_context_window":258400}}}`)
	tick()
	r := h.report(false, false, false)
	if len(wakes) != 0 || r.ContextLeftPct != nil || r.ContextUnavailableReason != "compacted_usage_unavailable" ||
		h.boundary == "" || h.payback.known || h.usage.Tokens == nil || *h.usage.Tokens != 2940 {
		t.Fatalf("during compaction: report %+v, boundary %q, payback %+v, wakes %q", r, h.boundary, h.payback, wakes)
	}

	appendHostedRows(t, rollout, rows[10])
	tick()
	tick()
	want := fmt.Sprintf(compactRecoveryMessage, h.briefPath())
	if !slices.Equal(wakes, []string{want}) {
		t.Fatalf("recovery messages = %q, want one recovery", wakes)
	}

	appendHostedRows(t, rollout, strings.Join(rows[11:], "\n"))
	appendHostedRows(t, rollout, `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":4510},"last_token_usage":{"input_tokens":1300,"cached_input_tokens":1250,"output_tokens":60,"total_tokens":1360},"model_context_window":258400}}}`)
	tick()
	p := h.payback
	if !p.known || p.base != 210 || p.rewritten != 200 || p.excessRead != 1040 {
		t.Fatalf("post-compaction payback = %+v", p)
	}
}

func TestCodexHostedSelectsCLIRollout(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires process file descriptors")
	}
	parent := openHostedRollout(t, "parent")
	child := openHostedRollout(t, "child")
	appendHostedRows(t, parent, `{"type":"session_meta","payload":{"id":"example-parent","source":"cli"}}`)
	appendHostedRows(t, child, `{"type":"session_meta","payload":{"id":"example-child","source":{"subagent":{"thread_spawn":{"parent_thread_id":"example-parent","depth":1}}}}}`)
	pids := []int{os.Getpid()}
	if r := readHostedSession(inspectPIDs(t.Context(), pids)); r.usage.Session != "example-parent" {
		t.Fatalf("selected session = %q, want the CLI session", r.usage.Session)
	}
	unidentified := openHostedRollout(t, "unclear")
	appendHostedRows(t, unidentified, `{"type":"session_meta","payload":{"id":"example-unclear"}}`)
	if r := readHostedSession(inspectPIDs(t.Context(), pids)); r.reason != "rollout_unavailable" || r.usage.Session != "" || r.status != "" {
		t.Fatalf("ambiguous rollouts: %+v", r)
	}
}

func TestCodexHostedUsesSessionAdapter(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	bin := t.TempDir()
	host := &fakeHost{runtimes: map[string]*fakeRuntime{}}
	for vendor, ratio := range map[string]float64{"claude": 12.5, "codex": 10} {
		path := filepath.Join(bin, "teuet-runtime-"+vendor)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		host.runtimes[path] = &fakeRuntime{hs: plugin.Handshake{CacheWriteReadRatio: &ratio}}
	}
	t.Setenv("PATH", bin)
	cfg := Config{HostL3: &HostL3Spec{Member: "alice", Runtime: "launcher"}}
	h := New(cfg, &fakeKernelClient{}, host, nil, nil, nil, fixedClock{at: baseTime}).(*agent).hostL3
	path := "testdata/codex_hosted_rollout.jsonl"
	r := readCodexRollout(path)
	wantStart := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if !r.startedAt.Equal(wantStart) {
		t.Fatalf("rollout start = %v, want %v", r.startedAt, wantStart)
	}
	r.file = sessionFile{path, "codex", readCodexRollout}
	h.observeUsage(r)
	h.ensureCacheRatio(t.Context())
	if h.cacheRatio == nil || *h.cacheRatio != 10 {
		t.Fatalf("cache ratio = %v, want Codex adapter ratio 10", h.cacheRatio)
	}
}

func TestCodexHostedEffortOnLaunchAndResume(t *testing.T) {
	h := &hostL3Supervisor{
		cfg:  Config{StateDir: t.TempDir()},
		spec: HostL3Spec{Member: "alice", Runtime: "/example/bin/codex", Effort: "low", ResumeArgs: []string{"resume", "--last"}},
	}
	assertPrefix := func(args ...string) {
		t.Helper()
		want := "exec " + shellQuoteAll(append([]string{h.spec.Runtime}, args...)) + " "
		if got, _ := h.commandLine(h.briefPath(), false); !strings.Contains(got, want) {
			t.Fatalf("command = %s, want %s", got, want)
		}
	}
	assertPrefix("-c", `model_reasoning_effort="low"`)
	if err := os.WriteFile(h.launchRecord(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	assertPrefix("-c", `model_reasoning_effort="low"`, "resume", "--last")
	h.spec.Runtime = "claude"
	assertPrefix("--effort", "low", "resume", "--last")
}
