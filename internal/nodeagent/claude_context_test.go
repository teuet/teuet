package nodeagent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func hostedContextFixture(t *testing.T, panePID int) string {
	t.Helper()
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
	start, ok := processStartTime(pid)
	if !ok {
		t.Fatalf("cannot read process start time for PID %d", pid)
	}
	writeClaudeRegistration(t, root, cwd, session, pid, strconv.FormatUint(start, 10))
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
	pct, _, reason := claudeContextProbe(spec)(t.Context())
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
	start, ok := processStartTime(pid)
	if !ok {
		t.Fatalf("cannot read process start time for PID %d", pid)
	}
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-bob", "bob.jsonl"), []byte(`{"message":{"usage":{"input_tokens":950000}}}`), 0o600)
	t.Run("mismatched", func(t *testing.T) {
		writeClaudeRegistration(t, root, "/srv/bob", "bob", pid, strconv.FormatUint(start+1, 10))
		checkHostedLauncherContext(t, probe)
	})
	t.Run("missing", func(t *testing.T) {
		writeClaudeRegistration(t, root, "/srv/bob", "bob", pid, "")
		checkHostedLauncherContext(t, probe)
	})
}

func hostedContextLauncherFixture(t *testing.T) (string, hostL3ContextProbe) {
	t.Helper()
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

	return root, claudeContextProbe(HostL3Spec{Member: "alice", Runtime: "launcher", ContextWindow: 1_000_000})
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

func TestHostedContextNeedsDeclaredWindow(t *testing.T) {
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	registerClaudeSession(t, root, "/srv/alice", "alice", pid)
	writeContextFixture(t, filepath.Join(root, "projects", "-srv-alice", "alice.jsonl"), []byte(`{"message":{"usage":{"input_tokens":950000}}}`), 0o600)

	for _, policy := range []string{HostL3ContextCompact, HostL3ContextRotate} {
		t.Run(policy, func(t *testing.T) {
			sup := newTestHostL3SupervisorWithClock(t, &movingClock{at: baseTime}, nil, nil, policy)
			sup.probe = claudeContextProbe(sup.spec)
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
	sup := newTestHostL3Supervisor(t, claudeContextProbe(HostL3Spec{Member: "alice", ContextWindow: 1_000_000}))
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
	h := &hostL3Supervisor{}
	probe := claudeContextProbe(HostL3Spec{Member: "alice"}, h.observeUsage)
	registerClaudeSession(t, root, "", "alice", pid)
	probe(t.Context())
	checkMissing := func(got domain.HostedTokenUsage, session string) {
		t.Helper()
		if got.Session != session || got.Tokens != nil || got.Unavailable != "transcript_unavailable" || got.Final {
			t.Fatalf("usage = %+v, want unavailable reading for %s", got, session)
		}
	}
	checkMissing(h.report(false, false, false).Usage[0], "alice")
	writeContextFixture(t, filepath.Join(root, "projects", "example", "alice.jsonl"), []byte(`{"message":{"usage":{"input_tokens":9}}}`), 0o600)
	probe(t.Context())
	registerClaudeSession(t, root, "", "bob", pid)
	probe(t.Context())
	readings := h.report(false, false, false).Usage
	if len(readings) != 2 || readings[0].Session != "alice" || !readings[0].Final || readings[0].Tokens == nil || *readings[0].Tokens != 9 {
		t.Fatalf("usage = %+v, want final reading for alice and current reading for bob", readings)
	}
	checkMissing(readings[1], "bob")
}

func TestHostedHeartbeatNamesRuntimeSessionBeforeUsage(t *testing.T) {
	pid := os.Getpid()
	root := hostedContextFixture(t, pid)
	h := newTestHostL3Supervisor(t, nil)
	h.probe = claudeContextProbe(h.spec, h.observeUsage)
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
	pct, reason := claudeContextLeftPct("testdata/claude_transcript_sanitized.jsonl", window)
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
			pct, reason := claudeContextLeftPct(path, window)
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
			start, ok := processStartTime(pid)
			if !ok {
				t.Fatalf("cannot read process start time for PID %d", pid)
			}
			reg := map[string]string{
				"sessionId": "alice",
				"procStart": strconv.FormatUint(start, 10),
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
			pct, idle, reason := claudeContextProbe(spec)(t.Context())
			if pct == nil || *pct != 75 || reason != "" {
				t.Fatalf("reading = %v (%q), want 75%%", pct, reason)
			}
			if idle != tc.want {
				t.Fatalf("idle = %t, want %t", idle, tc.want)
			}
			if status := claudeSessionStatus(t.Context(), "alice"); status != tc.status {
				t.Fatalf("status = %q, want %q", status, tc.status)
			}
		})
	}
}

func TestClaudeTokenUsageAcrossCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	data := `{"type":"assistant","message":{"id":"first","usage":{"input_tokens":2,"cache_creation_input_tokens":4,"cache_read_input_tokens":10,"output_tokens":3}}}
{"type":"assistant","message":{"id":"first","usage":{"input_tokens":2,"cache_creation_input_tokens":4,"cache_read_input_tokens":10,"output_tokens":3}}}
{"type":"system","subtype":"compact_boundary","compactMetadata":{"postTokens":5}}
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	contextTokens, reason, _, usage := readClaudeTranscript(path)
	if contextTokens != 5 || reason != "" || usage.Tokens == nil || *usage.Tokens != 19 ||
		*usage.Input != 6 || *usage.CacheRead != 10 || *usage.Output != 3 {
		t.Fatalf("context %d (%s), usage %+v", contextTokens, reason, usage)
	}
	data += `{"type":"assistant","message":{"id":"second","usage":{"input_tokens":7,"cache_read_input_tokens":0,"output_tokens":2}}}
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, _, usage = readClaudeTranscript(path)
	if usage.Tokens == nil || *usage.Tokens != 28 || *usage.Input != 13 || *usage.CacheRead != 10 || *usage.Output != 5 {
		t.Fatalf("usage after resume %+v", usage)
	}
}
