package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func paneContextProbe(spec HostL3Spec) hostL3ContextProbe {
	return (&hostL3Supervisor{spec: spec}).contextProbe()
}

func hostedContextFixture(t *testing.T, panePID int) string {
	t.Helper()
	skipOnWindows(t, "the hosted supervisor fixture uses a Unix shell")
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	writeContextFixture(t, filepath.Join(bin, "tmux"), []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %d\n", panePID)), 0o700)
	return filepath.Join(home, ".claude")
}

func writeContextFixture(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

func registerClaudeSession(t *testing.T, root, cwd, session string, pid int) {
	t.Helper()
	start, ok := processStartToken(t.Context(), pid)
	if !ok {
		t.Fatalf("cannot read process start time for PID %d", pid)
	}
	writeClaudeRegistration(t, root, cwd, session, pid, start)
}

func writeClaudeRegistration(t *testing.T, root, cwd, session string, pid int, procStart string) {
	t.Helper()
	registration := map[string]string{"sessionId": session}
	if procStart != "" {
		registration["procStart"] = procStart
	}
	if cwd != "" {
		registration["cwd"] = cwd
	}
	data, err := json.Marshal(registration)
	if err != nil {
		t.Fatal(err)
	}
	writeContextFixture(t, filepath.Join(root, "sessions", fmt.Sprintf("%d.json", pid)), data, 0o600)
}

func TestHostedContextReadsOwnSession(t *testing.T) {
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	registerClaudeSession(t, root, "/srv/.alice", "alice", pid)
	alice := filepath.Join(root, "projects", "-srv--alice", "alice.jsonl")
	bob := filepath.Join(root, "projects", "-srv--alice", "bob.jsonl")
	writeContextFixture(t, alice, []byte(`{"message":{"usage":{"input_tokens":100000}}}
{"message":{"usage":{"input_tokens":300000,"cache_read_input_tokens":100000}}}
`), 0o600)
	writeContextFixture(t, bob, []byte(`{"message":{"usage":{"input_tokens":950000}}}`), 0o600)
	// Give Bob's transcript the later mtime without depending on clock resolution.
	bobInfo, err := os.Stat(bob)
	if err != nil {
		t.Fatal(err)
	}
	newer := bobInfo.ModTime()
	older := newer.AddDate(0, 0, -1)
	if err := os.Chtimes(alice, older, older); err != nil {
		t.Fatal(err)
	}

	spec := HostL3Spec{Member: "alice", Runtime: "claude", Dir: "/bob", ContextWindow: 1_000_000}
	pct, _, reason := paneContextProbe(spec)(t.Context())
	if pct == nil || *pct != 60 || reason != "" {
		t.Fatalf("reading = %v (%q), want 60%% from Alice's latest usage", pct, reason)
	}
}

func TestHostedContextWorksThroughLauncher(t *testing.T) {
	_, probe := hostedContextLauncherFixture(t)
	checkHostedLauncherContext(t, probe)
}

func TestHostedContextIgnoresStaleRegistration(t *testing.T) {
	root, probe := hostedContextLauncherFixture(t)
	pid := os.Getpid()
	start, ok := processStartToken(t.Context(), pid)
	if !ok {
		t.Fatalf("cannot read process start time for PID %d", pid)
	}
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-bob", "bob.jsonl"), []byte(`{"message":{"usage":{"input_tokens":950000}}}`), 0o600)
	t.Run("mismatched", func(t *testing.T) {
		writeClaudeRegistration(t, root, "/srv/bob", "bob", pid, start+"-stale")
		checkHostedLauncherContext(t, probe)
	})
	t.Run("missing", func(t *testing.T) {
		writeClaudeRegistration(t, root, "/srv/bob", "bob", pid, "")
		checkHostedLauncherContext(t, probe)
	})
}

func hostedContextLauncherFixture(t *testing.T) (string, hostL3ContextProbe) {
	t.Helper()
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	// The pane PID is the launcher. Its child stays alive on an open pipe until cleanup.
	child := exec.Command("/bin/cat")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		_ = stdin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = child.Wait()
	})
	root := hostedContextFixture(t, os.Getpid())
	registerClaudeSession(t, root, "", "alice", child.Process.Pid)
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "alice.jsonl"), []byte(`{"message":{"usage":{"input_tokens":250000}}}`), 0o600)

	return root, paneContextProbe(HostL3Spec{Member: "alice", Runtime: "launcher", ContextWindow: 1_000_000})
}

func checkHostedLauncherContext(t *testing.T, probe hostL3ContextProbe) {
	t.Helper()
	pct, _, reason := probe(t.Context())
	if pct == nil {
		t.Fatalf("reading unavailable (%q), want 75%% from Alice", reason)
	}
	if *pct != 75 || reason != "" {
		t.Fatalf("reading = %g%% (%q), want 75%% from Alice", *pct, reason)
	}
}

func TestHostedClaudeContextFromStatusLine(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires process registration")
	}
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	registerClaudeSession(t, root, "/srv/alice", "alice", pid)
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "alice.jsonl"), []byte(`{"message":{"usage":{"input_tokens":50000}}}`), 0o600)
	h := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, nil, nil, "")
	t.Setenv("TEUET_L3_SESSION", h.sessionPath)
	check := func(session string, want float64) {
		t.Helper()
		input := fmt.Sprintf(`{"session_id":%q,"context_window":{"context_window_size":200000},"cwd":"example"}`, session)
		if err := RecordClaudeContext(strings.NewReader(input), io.Discard); err != nil {
			t.Fatal(err)
		}
		pct, _, reason := h.contextProbe()(t.Context())
		if want == 0 {
			if pct != nil || reason != "context_window_undeclared" {
				t.Fatalf("unrelated session: %v (%q)", pct, reason)
			}
		} else if pct == nil || *pct != want || reason != "" {
			t.Fatalf("reading = %v (%q), want %g%%", pct, reason, want)
		}
	}
	check("bob", 0)
	check("alice", 75)
	h.spec.ContextWindow = 100_000
	check("alice", 50)
}

func TestHostedContextNeedsDeclaredWindow(t *testing.T) {
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	registerClaudeSession(t, root, "/srv/alice", "alice", pid)
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "alice.jsonl"), []byte(`{"message":{"usage":{"input_tokens":950000}}}`), 0o600)

	for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
		t.Run(policy, func(t *testing.T) {
			sup := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, nil, nil, policy)
			sup.probe = paneContextProbe(sup.spec)
			sup.wakeOverride = func(_ context.Context, message string) error {
				t.Fatalf("unexpected context wake %q", message)
				return nil
			}
			_, _, rotated, err := sup.tick(t.Context())
			if err != nil || rotated {
				t.Fatalf("tick: rotated=%t, err=%v", rotated, err)
			}
			report := sup.report(false, false, rotated)
			if report.ContextLeftPct != nil || report.ContextUnavailableReason != "context_window_undeclared" {
				t.Fatalf("report = %+v, want unavailable with reason context_window_undeclared", report)
			}
		})
	}
}

func TestHostedContextReportsUnavailableReason(t *testing.T) {
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	usage := []byte(`{"message":{"usage":{"input_tokens":950000}}}`)
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "bob.jsonl"), usage, 0o600)
	sup := newTestHostL3Supervisor(t, paneContextProbe(HostL3Spec{Member: "alice", ContextWindow: 1_000_000}))
	check := func(want string) {
		t.Helper()
		_, _, rotated, err := sup.tick(t.Context())
		if err != nil || rotated {
			t.Fatalf("tick: rotated=%t, err=%v", rotated, err)
		}
		report := sup.report(false, false, rotated)
		if report.ContextLeftPct != nil || report.ContextUnavailableReason != want {
			t.Fatalf("report = %+v, want unavailable with reason %q", report, want)
		}
	}
	check("session_registration_unavailable")
	registerClaudeSession(t, root, "/srv/alice", "alice", pid)
	check("transcript_unavailable")
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "alice.jsonl"), usage, 0o600)
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-bob", "alice.jsonl"), usage, 0o600)
	check("transcript_unavailable")
}

func TestHostedUsageTracksUnavailableTranscriptBySession(t *testing.T) {
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	h := &hostL3Supervisor{hostingSince: baseTime}
	h.spec.Member = "alice"
	probe := h.contextProbe()
	registerClaudeSession(t, root, "", "alice", pid)
	probe(t.Context())
	checkMissing := func(got domain.HostedTokenUsage, session string) {
		t.Helper()
		if got.Session != session || got.Tokens != nil || got.Unavailable != "transcript_unavailable" || got.Final {
			t.Fatalf("usage = %+v, want unavailable reading for %s", got, session)
		}
	}
	checkMissing(h.report(false, false, false).Usage[0], "alice")
	writeContextFixture(t, filepath.Join(root, "projects", "example", "alice.jsonl"), []byte(`{"type":"user","timestamp":"2026-05-01T11:00:00Z"}
{"type":"assistant","timestamp":"2026-05-01T12:00:01Z","message":{"usage":{"input_tokens":9}}}`), 0o600)
	probe(t.Context())
	registerClaudeSession(t, root, "", "bob", pid)
	probe(t.Context())
	readings := h.report(false, false, false).Usage
	if len(readings) != 2 || readings[0].Session != "alice" || !readings[0].Final || readings[0].Tokens == nil || *readings[0].Tokens != 9 {
		t.Fatalf("usage = %+v, want final reading for alice and current reading for bob", readings)
	}
	if started := readings[0].StartedWhileHosted; started == nil || *started {
		t.Fatal("final reading must carry the Claude session's origin before hosting")
	}
	checkMissing(readings[1], "bob")
	writeContextFixture(t, filepath.Join(root, "projects", "example", "bob.jsonl"), []byte(`{"type":"assistant","timestamp":"2026-05-01T12:00:02Z","message":{"usage":{"input_tokens":5}}}`), 0o600)
	probe(t.Context())
	if started := h.report(false, false, false).Usage[1].StartedWhileHosted; started == nil || !*started {
		t.Fatal("new Claude session must be reported as started while hosted")
	}
}

func TestHostedHeartbeatNamesRuntimeSessionBeforeUsage(t *testing.T) {
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	h := newTestHostL3Supervisor(t, nil)
	h.probe = h.contextProbe()
	const session = "runtime-session"
	registerClaudeSession(t, root, h.spec.Dir, session, pid)
	if _, _, _, err := h.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	report := h.report(false, false, false)
	if report.SessionID != session {
		t.Fatalf("heartbeat session = %q, want runtime session %q", report.SessionID, session)
	}
	for _, usage := range report.Usage {
		if usage.Tokens != nil {
			t.Fatalf("unexpected usage reading: %+v", usage)
		}
	}
}

// The sanitized fixture retains the real CLI's usage records and a trailing user turn.
func TestContextLeftFromRealSessionTranscript(t *testing.T) {
	const window = 1_000_000
	const used = 2 + 2952 + 29638 + 105
	pct, reason := readClaudeTranscript("testdata/claude_transcript_sanitized.jsonl").contextLeft(window)
	tokens := float64(used)
	want := 100 * (1 - tokens/window)
	if pct == nil || *pct != want || reason != "" {
		t.Fatalf("reading = %v (%q), want %v%% from the fixture's last usage", pct, reason, want)
	}
}

const compactBoundaryFixture = `{"type":"system","subtype":"compact_boundary","uuid":"first","compactMetadata":{"trigger":"manual","preTokens":840687,"postTokens":17628}}` + "\n"

func TestCompactBoundaryReplacesStaleUsage(t *testing.T) {
	const stale = `{"message":{"usage":{"input_tokens":840687}}}` + "\n"
	const missing = `{"type":"system","subtype":"compact_boundary","compactMetadata":{"preTokens":840687}}` + "\n"
	const later = `{"message":{"usage":{"input_tokens":250000}}}` + "\n"
	for _, tc := range []struct {
		name, entries string
		tokens        int
		reason        string
	}{
		{name: "post tokens", entries: compactBoundaryFixture, tokens: 17628},
		{name: "missing post tokens", entries: missing, reason: "compacted_usage_unavailable"},
		{name: "later usage", entries: missing + later, tokens: 250000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "alice.jsonl")
			writeContextFixture(t, path, []byte(stale+tc.entries), 0o600)
			const window = 1_000_000
			pct, reason := readClaudeTranscript(path).contextLeft(window)
			if tc.reason != "" {
				if pct != nil || reason != tc.reason {
					t.Fatalf("reading = %v (%q), want unknown (%q)", pct, reason, tc.reason)
				}
				return
			}
			want := 100 * (1 - float64(tc.tokens)/window)
			if pct == nil || *pct != want || reason != "" {
				t.Fatalf("reading = %v (%q), want %g%%", pct, reason, want)
			}
		})
	}
}

func TestRegistrationStatusMarksSessionIdle(t *testing.T) {
	skipOnWindows(t, "the hosted supervisor runs on Linux or macOS")
	for _, tc := range []struct {
		name   string
		status string
		want   bool
	}{
		{name: "idle", status: "idle", want: true},
		{name: "busy", status: "busy", want: false},
		{name: "missing", status: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := exec.Command("/bin/cat")
			stdin, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				_ = stdin.Close()
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = stdin.Close()
				_ = child.Wait()
			})

			pid := child.Process.Pid
			root := hostedContextFixture(t, pid)
			start, ok := processStartToken(t.Context(), pid)
			if !ok {
				t.Fatalf("cannot read process start time for PID %d", pid)
			}
			reg := map[string]string{
				"sessionId": "alice",
				"procStart": start,
			}
			if tc.status != "" {
				reg["status"] = tc.status
			}
			data, err := json.Marshal(reg)
			if err != nil {
				t.Fatal(err)
			}
			writeContextFixture(t, filepath.Join(root, "sessions", fmt.Sprintf("%d.json", pid)), data, 0o600)
			writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "alice.jsonl"), []byte(`{"message":{"usage":{"input_tokens":250000}}}`), 0o600)

			spec := HostL3Spec{Member: "alice", Runtime: "claude", ContextWindow: 1_000_000}
			pct, idle, reason := paneContextProbe(spec)(t.Context())
			if pct == nil || *pct != 75 || reason != "" {
				t.Fatalf("reading = %v (%q), want 75%%", pct, reason)
			}
			if idle != tc.want {
				t.Fatalf("idle = %t, want %t", idle, tc.want)
			}
			if status := readHostedSession(inspectPaneProcesses(t.Context(), "alice")).status; status != tc.status {
				t.Fatalf("status = %q, want %q", status, tc.status)
			}
		})
	}
}

func TestClaudeTokenUsageAcrossCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	data := `{"type":"assistant","message":{"id":"first","model":"example-first","usage":{"input_tokens":2,"cache_creation_input_tokens":4,"cache_read_input_tokens":10,"output_tokens":3}}}
{"type":"assistant","message":{"id":"first","model":"example-first","usage":{"input_tokens":2,"cache_creation_input_tokens":4,"cache_read_input_tokens":10,"output_tokens":3}}}
{"type":"system","subtype":"compact_boundary","compactMetadata":{"postTokens":5}}
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	r := readClaudeTranscript(path)
	contextTokens, reason, usage, payback := r.tokens, r.reason, r.usage, r.payback
	if usage.Model != "example-first" || contextTokens != 5 || reason != "" || usage.Tokens == nil || *usage.Tokens != 19 ||
		*usage.Input != 2 || *usage.CacheWrite != 4 || *usage.CacheRead != 10 || *usage.Output != 3 {
		t.Fatalf("context %d (%s), usage %+v", contextTokens, reason, usage)
	}
	if !payback.known || payback.base != 5 || payback.rewritten != 5 || payback.excessRead != 0 || payback.calls != 1 {
		t.Fatalf("payback after compaction = %+v", payback)
	}
	data += `{"type":"assistant","message":{"id":"second","model":"example-second","usage":{"input_tokens":7,"cache_read_input_tokens":0,"output_tokens":2}}}
{"type":"assistant","message":{"id":"local-error","model":"<synthetic>","usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	usage = readClaudeTranscript(path).usage
	if usage.Model != "example-second" || usage.Tokens == nil || *usage.Tokens != 28 || *usage.Input != 13 || usage.CacheWrite != nil || *usage.CacheRead != 10 || *usage.Output != 5 {
		t.Fatalf("usage after resume %+v", usage)
	}
}

func TestClaudePaybackAccounting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	// Never compacted: baseline and rewrite come from the first call's cache_creation_input_tokens (20000).
	// Deduplicated by message.id: m1 appears twice, m2 reads 120000 (excess 100000), m3 reads 170000 (excess 150000).
	before := `{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":2,"cache_creation_input_tokens":20000,"cache_read_input_tokens":0,"output_tokens":10}}}
{"type":"assistant","message":{"id":"m1","usage":{"input_tokens":2,"cache_creation_input_tokens":20000,"cache_read_input_tokens":0,"output_tokens":20}}}
{"type":"assistant","message":{"id":"m2","usage":{"input_tokens":2,"cache_creation_input_tokens":5000,"cache_read_input_tokens":120000,"output_tokens":10}}}
{"type":"assistant","message":{"id":"m3","usage":{"input_tokens":2,"cache_creation_input_tokens":5000,"cache_read_input_tokens":170000,"output_tokens":10}}}
`
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	pb := readClaudeTranscript(path).payback
	if !pb.known || pb.base != 20000 || pb.rewritten != 20000 || pb.excessRead != 250000 || pb.calls != 3 {
		t.Fatalf("before compaction payback = %+v, want base=20000 rewritten=20000 excessRead=250000 calls=3", pb)
	}

	// After compaction: baseline is postTokens (15000), rewritten is first post-compaction call's write (18000).
	after := before + `{"type":"system","subtype":"compact_boundary","uuid":"b1","compactMetadata":{"postTokens":15000}}
{"type":"assistant","message":{"id":"m4","usage":{"input_tokens":2,"cache_creation_input_tokens":18000,"cache_read_input_tokens":10000,"output_tokens":10}}}
{"type":"assistant","message":{"id":"m5","usage":{"input_tokens":2,"cache_creation_input_tokens":3000,"cache_read_input_tokens":65000,"output_tokens":10}}}
`
	if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	pb = readClaudeTranscript(path).payback
	if !pb.known || pb.base != 15000 || pb.rewritten != 18000 || pb.excessRead != 50000 || pb.calls != 5 {
		t.Fatalf("after compaction payback = %+v, want base=15000 rewritten=18000 excessRead=50000 calls=5", pb)
	}

	// Streamed end_turn reply after a tool_use call must not advance lastWorkAt, while a later tool_use does.
	t1 := time.Date(2026, 4, 1, 10, 0, 1, 0, time.UTC)
	t2 := t1.Add(2 * time.Second)
	t3 := t1.Add(10 * time.Second)
	withTimes := `{"type":"assistant","timestamp":"2026-04-01T10:00:01Z","message":{"id":"w1","stop_reason":"tool_use","usage":{"input_tokens":2,"cache_creation_input_tokens":20000,"cache_read_input_tokens":0,"output_tokens":10}}}
{"type":"assistant","timestamp":"2026-04-01T10:00:02Z","message":{"id":"w2","stop_reason":null,"usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":150000,"output_tokens":5}}}
{"type":"assistant","timestamp":"2026-04-01T10:00:03Z","message":{"id":"w2","stop_reason":"end_turn","usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":150000,"output_tokens":10}}}
`
	if err := os.WriteFile(path, []byte(withTimes), 0o600); err != nil {
		t.Fatal(err)
	}
	pb = readClaudeTranscript(path).payback
	if !pb.lastWorkAt.Equal(t1) {
		t.Fatalf("lastWorkAt after end_turn = %v, want %v (t2=%v)", pb.lastWorkAt, t1, t2)
	}
	withExtraWork := withTimes + `{"type":"assistant","timestamp":"2026-04-01T10:00:11Z","message":{"id":"w3","stop_reason":"tool_use","usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":150000,"output_tokens":10}}}
{"type":"assistant","timestamp":"2026-04-01T10:00:12Z","message":{"id":"w4","stop_reason":"end_turn","usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":150000,"output_tokens":10}}}
`
	if err := os.WriteFile(path, []byte(withExtraWork), 0o600); err != nil {
		t.Fatal(err)
	}
	pb = readClaudeTranscript(path).payback
	if !pb.lastWorkAt.Equal(t3) {
		t.Fatalf("lastWorkAt after extra tool_use = %v, want %v", pb.lastWorkAt, t3)
	}

	// Explicit cache_creation split distinguishes 5m and 1h writes (both before and after compaction).
	oneHour := `{"type":"assistant","message":{"id":"h1","usage":{"input_tokens":2,"cache_creation_input_tokens":20000,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":20000},"cache_read_input_tokens":0,"output_tokens":10}}}
{"type":"assistant","message":{"id":"h2","usage":{"input_tokens":2,"cache_creation_input_tokens":0,"cache_read_input_tokens":270000,"output_tokens":10}}}
`
	if err := os.WriteFile(path, []byte(oneHour), 0o600); err != nil {
		t.Fatal(err)
	}
	pb = readClaudeTranscript(path).payback
	if !pb.known || pb.base != 20000 || pb.rewritten != 0 || pb.rewritten1h != 20000 || pb.excessRead != 250000 {
		t.Fatalf("1h payback = %+v, want base=20000 rewritten=0 rewritten1h=20000 excessRead=250000", pb)
	}

	mixedAfterCompact := oneHour + `{"type":"system","subtype":"compact_boundary","uuid":"b2","compactMetadata":{"postTokens":15000}}
{"type":"assistant","message":{"id":"h3","usage":{"input_tokens":2,"cache_creation_input_tokens":20000,"cache_creation":{"ephemeral_5m_input_tokens":5000,"ephemeral_1h_input_tokens":15000},"cache_read_input_tokens":10000,"output_tokens":10}}}
`
	if err := os.WriteFile(path, []byte(mixedAfterCompact), 0o600); err != nil {
		t.Fatal(err)
	}
	pb = readClaudeTranscript(path).payback
	if !pb.known || pb.base != 15000 || pb.rewritten != 5000 || pb.rewritten1h != 15000 || pb.excessRead != 0 {
		t.Fatalf("mixed post-compact payback = %+v, want base=15000 rewritten=5000 rewritten1h=15000 excessRead=0", pb)
	}
}

func TestHostedJournalExpiresAfterNewTurn(t *testing.T) {
	run := func(t *testing.T, policy, rows string) (rotated bool, wakes []string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "session.jsonl")
		if err := os.WriteFile(path, []byte(rows), 0o600); err != nil {
			t.Fatal(err)
		}
		payback := readClaudeTranscript(path).payback
		journal := domain.L3Journal{Version: 1, Ready: true}
		if err := journal.CreatedAt.UnmarshalText([]byte("2026-04-01T10:00:02Z")); err != nil {
			t.Fatal(err)
		}
		pct := 60.0
		sup := hostL3Supervisor{
			spec:               HostL3Spec{ContextPolicy: policy},
			cacheRatio:         new(12.5),
			readyBaselineKnown: true,
			payback:            payback,
			journal:            func(context.Context) (domain.L3Journal, error) { return journal, nil },
			probe:              func(context.Context) (*float64, bool, string) { return &pct, true, "" },
		}
		sup.wakeOverride = func(_ context.Context, msg string) error { wakes = append(wakes, msg); return nil }
		rotated, err := sup.shouldRotate(t.Context(), &pct, true)
		if err != nil {
			t.Fatal(err)
		}
		return rotated, wakes
	}

	t.Run("new user turn invalidates ready save", func(t *testing.T) {
		rows := `{"type":"assistant","timestamp":"2026-04-01T10:00:01Z","message":{"id":"m1","stop_reason":"tool_use","usage":{"cache_creation_input_tokens":20000,"cache_read_input_tokens":0}}}
{"type":"assistant","timestamp":"2026-04-01T10:00:03Z","message":{"id":"m2","stop_reason":"end_turn","usage":{"cache_read_input_tokens":150000}}}
{"type":"user","timestamp":"2026-04-01T10:00:04Z","message":{"role":"user","content":"Change the priority of today's plan."}}
{"type":"assistant","timestamp":"2026-04-01T10:00:05Z","message":{"id":"m3","stop_reason":"end_turn","usage":{"cache_read_input_tokens":150000}}}
`
		for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
			rotated, wakes := run(t, policy, rows)
			if rotated || len(wakes) != 0 {
				t.Fatalf("%s: rotated=%t wakes=%q, want neither with stale journal", policy, rotated, wakes)
			}
		}
	})

	t.Run("block user message invalidates ready save", func(t *testing.T) {
		rows := `{"type":"assistant","timestamp":"2026-04-01T10:00:01Z","message":{"id":"m1","stop_reason":"tool_use","usage":{"cache_creation_input_tokens":20000,"cache_read_input_tokens":0}}}
{"type":"assistant","timestamp":"2026-04-01T10:00:03Z","message":{"id":"m2","stop_reason":"end_turn","usage":{"cache_read_input_tokens":150000}}}
{"type":"user","timestamp":"2026-04-01T10:00:04Z","message":{"role":"user","content":[{"type":"text","text":"Wake: review item"}]}}
{"type":"assistant","timestamp":"2026-04-01T10:00:05Z","message":{"id":"m3","stop_reason":"end_turn","usage":{"cache_read_input_tokens":150000}}}
`
		rotated, wakes := run(t, HostL3ContextCompact, rows)
		if rotated || len(wakes) != 0 {
			t.Fatalf("rotated=%t wakes=%q, want neither with stale journal", rotated, wakes)
		}
	})

	t.Run("ordinary save with tool result and program records still compacts", func(t *testing.T) {
		rows := `{"type":"assistant","timestamp":"2026-04-01T10:00:01Z","message":{"id":"m1","stop_reason":"tool_use","usage":{"cache_creation_input_tokens":20000,"cache_read_input_tokens":0}}}
{"type":"user","timestamp":"2026-04-01T10:00:02.5Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"saved"}]}}
{"type":"assistant","timestamp":"2026-04-01T10:00:03Z","message":{"id":"m2","stop_reason":"end_turn","usage":{"cache_read_input_tokens":300000}}}
{"type":"user","timestamp":"2026-04-01T10:00:04Z","isMeta":true,"message":{"role":"user","content":"<local-command-caveat>Caveat</local-command-caveat>"}}
{"type":"user","timestamp":"2026-04-01T10:00:05Z","message":{"role":"user","content":"<local-command-stdout>Set model</local-command-stdout>"}}
{"type":"user","timestamp":"2026-04-01T10:00:06Z","message":{"role":"user","content":"<local-command-stderr>warning</local-command-stderr>"}}
`
		rotated, wakes := run(t, HostL3ContextCompact, rows)
		if rotated || !slices.Equal(wakes, []string{compactCommand}) {
			t.Fatalf("compact: rotated=%t wakes=%q, want [/compact]", rotated, wakes)
		}
		rotated, wakes = run(t, HostL3ContextRotate, rows)
		if !rotated || len(wakes) != 0 {
			t.Fatalf("rotate: rotated=%t wakes=%q, want rotated=true wakes=[]", rotated, wakes)
		}
	})
}

// The two usage records are the real CLI's, one with a 1-hour write and one with a 5-minute write.
func TestClaudeCacheWritesOfBothLifetimes(t *testing.T) {
	usage := readClaudeTranscript("testdata/claude_cache_lifetimes.jsonl").usage
	if usage.Tokens == nil || *usage.Tokens != 46648 || *usage.Input != 4 || usage.CacheWrite == nil || *usage.CacheWrite != 30719 ||
		*usage.CacheRead != 15144 || *usage.Output != 781 {
		t.Fatalf("usage = %+v", usage)
	}
}

// TestNearlyFullRequestComesBeforeTheRuntimeCompacts covers SPEC §7.8: runtimes compact at about
// 85 % of the window, Claude about 33,000 tokens below its auto-compact window if that is earlier.
func TestNearlyFullRequestComesBeforeTheRuntimeCompacts(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires process registration")
	}
	for _, tc := range []struct {
		name         string
		window, auto int
		quiet, asked int
	}{
		{"small", 100_000, 100_000, 45_000, 52_000},
		{"medium", 200_000, 200_000, 140_000, 155_000},
		{"large", 1_000_000, 1_000_000, 700_000, 810_000},
		{"large with a smaller auto-compact window", 1_000_000, 400_000, 300_000, 325_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if compaction := min(tc.auto*85/100, tc.auto-33_000); tc.asked >= compaction {
				t.Fatalf("asked at %d, after the compaction at %d", tc.asked, compaction)
			}
			pid := os.Getpid()
			root := hostedContextFixture(t, pid)
			registerClaudeSession(t, root, "/srv/alice", "alice", pid)
			h := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, nil,
				func(context.Context) (domain.L3Journal, error) { return domain.L3Journal{Version: 1}, nil }, HostL3ContextCompact)
			h.probe = h.contextProbe()
			t.Setenv("TEUET_L3_SESSION", h.sessionPath)
			var wakes []string
			h.wakeOverride = func(_ context.Context, m string) error { wakes = append(wakes, m); return nil }
			for _, step := range []struct {
				tokens int
				want   []string
			}{{tc.quiet, nil}, {tc.asked, []string{contextNearlyFullMessage}}} {
				writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "alice.jsonl"),
					fmt.Appendf(nil, `{"message":{"usage":{"input_tokens":%d}}}`, step.tokens), 0o600)
				status := fmt.Sprintf(`{"session_id":"alice","context_window":{"context_window_size":%d,"total_input_tokens":%d,"used_percentage":%d}}`,
					tc.window, step.tokens, (100*step.tokens+tc.auto/2)/tc.auto)
				if err := RecordClaudeContext(strings.NewReader(status), io.Discard); err != nil {
					t.Fatal(err)
				}
				if _, _, _, err := h.tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(wakes, step.want) {
					t.Fatalf("at %d of %d tokens: wakes = %q, want %q", step.tokens, tc.auto, wakes, step.want)
				}
			}
		})
	}
}
